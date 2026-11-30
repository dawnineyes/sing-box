# OpenFIR × sing-box 原生集成方案（草案 v0.2）

> **文档用途**：设计评审基线 + 后续迭代记录。评审确认 §14 的待决项后再进入 P0 编码。
> **sing-box 侧**：`C:\Users\Administrator\Workspace\Go\sing-box`（fork `dawnineyes/sing-box`，branch `testing`，HEAD `d542d013`）
> **OpenFIR 侧**：`C:\Users\Administrator\Workspace\Go\openfir`（v2.0.0，commit `30fe981`，Apache-2.0）
> **本文档索引**：§1 问题定义 · §2 范围选项 · §3 sing-box 架构 · §4 OpenFIR 协议事实 · §5 差距分析 · §6 关键决策 · §7 目标架构 · §8 线协议 v2 · §9 配置 · §10 文件级改动清单 · §11 阶段计划 · §12 测试 · §13 风险 · §14 待确认项

---

## 0. 结论先行（TL;DR）

1. **OpenFIR 不是代理协议，而是"高 BDP 文件传输引擎"**。它真正有价值、可复用的是**传输层**：TLS 1.3 共享密钥互认证（RFC 5705 Channel Binding）、每会话 X25519 PFS + AES-256-GCM、17 字节明文 AAD、16384 包抗重放、Cauchy RS(256) FEC、延迟梯度拥塞控制 + 微突发 pacing、Linux UDP GSO/GRO、以及"UDP 被 QoS/黑洞时自动切到多路 TLS 1.3 TCP 数据道"的抗审查设计。
2. 它的**应用层**（`TransferReq/Meta`、CAS 查询、Merkle 校验、ZeroBlock、单 session 单文件、无流复用、无目标地址语义）与代理/隧道语义不兼容，**不能原样搬进 sing-box 当协议用**。
3. 推荐路线（范围选项 B）：把它拆成 **(a) 通用会话传输层 `transport/openfir`（对外表现就是一个 `net.Conn`：可靠有序全双工字节流）+ (b) 标准 sing-box 代理协议 `protocol/openfir`（inbound/outbound，带目标地址头）**。这样 sing-box 的 router / route 规则 / DNS / sniffing / generic multiplex(sing-mux) / UoT / TLS / listener / dialer 全部原样复用。
4. 真正需要新写的只有三块：**会话握手与认证 v2**（在 OpenFIR 密码学构造上做版本化扩展）、**块级 ARQ/重传**（把 `transfer.go` 中 sender/receiver 的单文件块泵提炼成双向字节流）、**`openfir` 协议头与配置**。FEC / CC / AEAD / 抗重放代码可整体移植（Apache-2.0 → GPLv3 单向兼容，需在 NOTICE 中署名）。
5. 交付分五阶段：**P0 规格+骨架 → P1 纯 TCP 会话跑通代理 → P2 UDP 数据道（FEC/CC/failover）→ P3 UDP 代理 + mux + 配置完善 → P4 硬化/文档/多平台**。每阶段都有可验收的"最小可用"，不做大爆炸式重写。

---

## 1. 问题定义：为什么不能"把 openfir 直接塞进 sing-box"

### 1.1 OpenFIR 现有的两类东西

| 层 | OpenFIR 现状 | 性质 |
| :--- | :--- | :--- |
| 应用层 | `MsgTransferReq / TransferMeta / CASQuery / CASReply / ZeroBlock / Fin / FinAck` + Rabin CDC、BLAKE2b Merkle、目录树、断点续传 | **文件传输专用**，与代理无关 |
| 会话层 | TLS 1.3 控制连接（ALPN `openfir/1`）、共享密钥 + RFC 5705 EKM 互认证、4 字节 sessionID、X25519 PFS | **可复用**，但只有单传输语义 |
| 可靠传输 | 块索引 + Slice、`MsgBlockAck/Nack`、缺失 slice 重传、FEC 组、限流窗口 | **可复用/需泛化**（当前按"文件块"驱动） |
| 加速传输 | 17B AAD + AES-256-GCM UDP 道、16384 抗重放、Cauchy RS FEC、Kalman OWDG + pacing CC、GSO/GRO、UDP→TCP 自动 failover | **可复用**（本项目核心资产） |

### 1.2 关键事实（源码核对，详见 §4）

- 一个 OpenFIR session **只做一次文件传输**：`connectSession` 后立刻 `MsgTransferReq`，随后 `RunSender` 或 `RunReceiver` 独占该 session。
- 数据道**没有 stream ID、没有连接多路复用、没有目标地址**；UDP 切片头只有 `blockIdx/sliceIdx/totalSlices/sendNano`。
- 控制消息类型 `0x10–0x1A` 中，只有 `MsgBlockAck/Nack/UDPFeedback` 是传输层通用的，其余全部绑定文件传输。
- 数据面是**块粒度 ARQ**（block = 最大 2 MiB 的 CDC 块，slice = 1200 字节载荷），而不是字节流；但块级 ARQ + 字节偏移完全足以构造一个 `net.Conn`（这正是 TCP/KCP 的做法）。

**因此结论是：OpenFIR 的数据面 ≈ 一个自带 FEC 与抗 QoS 双载体的可靠字节流传输，只是它现在被"文件传输"私有化了。把它泛化成 `net.Conn` 后，就是一个天然的 sing-box 协议。**

---

## 2. 范围选项与推荐

| 选项 | 内容 | 优点 | 缺点 | 结论 |
| :--- | :--- | :--- | :--- | :--- |
| **A** | 原样移植 OpenFIR：sing-box 变成"文件传输服务端/客户端"（新增 inbound 收文件、outbound 发文件） | 改动最小，wire 与 openfir CLI 兼容 | 对 sing-box 用户价值极低；与代理平台定位不符；无 route/DNS/规则价值 | 不推荐（可留作 P5 可选能力） |
| **B（推荐）** | 把 OpenFIR 传输层适配成 **sing-box 隧道协议 `openfir` inbound/outbound**，承载任意 TCP/UDP 代理流量 | 复用全部 sing-box 设施；保留 FEC/CC/抗 QoS 卖点；实现路径清晰 | 需要做会话层泛化 + 新握手 + 目标地址语义；需新写协议文档 | **采用** |
| **C** | 只把 OpenFIR 做成 `net.Conn` 包装，再套在现有协议（如 VLESS+WS）之下 | 理论复用最多 | OpenFIR 的魅力是"单端口 TLS+UDP 双载体"，套在别的协议下会丢失全部加速能力；层次混乱 | 不推荐 |
| **D** | 独立模块 `sing-openfir` + sing-box 薄封装（sagernet 生态惯例） | 与 anytls/hysteria2 的生态形态一致，便于独立版本化 | 用户明确要求"加入 sing-box 项目"；跨仓调试成本高 | 备选（若后续考虑上游化再拆分） |

**本方案的显式非目标（v1）**：文件/目录传输、CDC 去重、Merkle 校验、断点续传、压缩（熵门控 DEFLATE）、ZeroBlock。这些在 §8 的线协议中**保留扩展位**，但 P0–P4 不实现；若将来需要，作为独立的 `openfir-file` 服务/端点另立需求。

---

## 3. sing-box 架构要点（与本次集成相关的部分）

> 完整调研见 [singbox-architecture.md](research/singbox-architecture.md) 与 [singbox-connection-layer.md](research/singbox-connection-layer.md)。

### 3.1 模块分层与依赖方向

| 目录 | 职责 | 与本次集成的关系 |
| :--- | :--- | :--- |
| `option/` | 全部 JSON 配置结构体（含 `InboundTLSOptions` / `OutboundTLSOptions` / `ListenOptions` / `DialerOptions` / `MultiplexOptions`） | 新增 `option/openfir.go` |
| `constant/` | 协议类型字符串（`TypeAnyTLS` 等）与展示名 | 新增 `TypeOpenFIR` + 展示名 |
| `adapter/` | 接口层：`Inbound`/`Outbound`/`ConnectionHandler`/`PacketHandler`/`Router`/`Lifecycle` | 新协议实现这些接口 |
| `protocol/<name>` | 协议语义：listener、握手、目标地址、路由分发 | 新增 `protocol/openfir` |
| `transport/<name>` | 可被多个协议共享的传输/封装实现（如 `transport/trojan`、`transport/v2ray`） | 新增 `transport/openfir`（会话层） |
| `common/` | 横切能力：`common/tls`、`common/listener`、`common/dialer`、`common/mux`、`common/uot` | **主要复用来源** |
| `include/` | 注册表（inbound/outbound/endpoint/dns/service） | 新增 2 行注册 |
| `route/` `dns/` | 路由与 DNS | 无需改动 |
| `schema/` | JSON Schema 由注册表**反射生成**（`schema.Generate` 遍历 `include.Context` 的 OptionTypes） | 无需手写 schema |
| `docs/` `mkdocs.yml` | 配置文档（英文 + `.zh.md`），mkdocs 导航 | 新增 4 个 md + 导航 |

### 3.2 注册机制（新协议的唯一入口）

~~~go
// protocol/openfir/inbound.go
func RegisterInbound(registry *inbound.Registry) {
    inbound.Register[option.OpenFIRInboundOptions](registry, C.TypeOpenFIR, NewInbound)
}

// include/registry.go
openfir.RegisterInbound(registry)   // InboundRegistry()
openfir.RegisterOutbound(registry)  // OutboundRegistry()
~~~

`inbound.Register[T]` / `outbound.Register[T]` 同时把 `T` 注册进 "OptionTypes"，`cmd_schema`、`libbox` 的 JSON Schema 随之自动包含新协议——**不需要手改 schema 文件**。

### 3.3 连接模型（决定本方案的形态）

- `adapter.Inbound` = `Lifecycle + Type() + Tag()`。TCP 连接经 `ConnectionHandler.NewConnection(ctx, conn, metadata, onClose)` 进来；UDP 连接（若有）经 `PacketConnectionHandler` 或 `PacketHandler.NewPacket(buffer, source)` 进来。
- `adapter.Outbound` 内嵌 `N.Dialer`：`DialContext(ctx, network, destination) (net.Conn, error)` 与 `ListenPacket(ctx, destination) (net.PacketConn, error)`。
- 入站把连接交给路由：`router.RouteConnectionEx(ctx, conn, metadata, onClose)`；出站自行拨号并在流首部写入目标地址（trojan/vless/anytls 模式）。
- **判据**：OpenFIR 会话对上层就是一个 `net.Conn`，因此 `protocol/openfir` 可以完全照抄 `protocol/trojan` 的骨架（含 `multiplexDialer` / `MultiplexEnabled()` / `IdleConnectionKeeper` 等标准接口）。

### 3.4 可直接复用的关键设施（"sing-box 有的优先用"）

| 需求 | sing-box 提供者 | 复用方式 |
| :--- | :--- | :--- |
| TLS 1.3 / 证书 / ALPN / ECH / 握手超时 | `common/tls`（`NewServer`/`NewClientWithOptions`/`ServerHandshake`/`DialTLSContext`） | 直接用；`Conn.ConnectionState()` 提供 crypto/tls 状态，可调用 `ExportKeyingMaterial` 做 channel binding |
| 双栈监听（同一端口 TCP+UDP） | `common/listener`：`Network: []string{N.NetworkTCP, N.NetworkUDP}`，`Start()` 分别启动 TCP/UDP；`UDPConn()` 暴露原始 socket；`PacketHandler` 可接管原始数据报 | 直接复用监听选项（`bind_interface`、`routing_mark`、`netns`、`reuse_addr`、`udp_fragment`）；注意 `ListenUDP()` 不设置 socket buffer，需自行 `SetReadBuffer/WriteBuffer` |
| TLS exporter（channel binding） | `common/tls` 的 `Conn.ConnectionState()` 返回标准 `crypto/tls.ConnectionState`，可直接调用 `ExportKeyingMaterial` | 标准 crypto/tls 路径可用；**REALITY/uTLS 包装会重建 ConnectionState 并丢掉 EKM 闭包**（`common/tls/reality_*.go`、`utls_client.go`）→ 配置期禁止 |
| UDP 批量收发/缓冲 | `bufio.CreatePacketBatchReadWaiter`、`bufio.NewPacketBatchWriter`（recvmmsg/sendmmsg）、`control.UDPSocketBuffer`（8 MiB） | 可复用；**GSO/GRO 无公开 helper**（在 quic-go 私有 sys_conn 层），需移植 openfir `internal/netio` |
| ALPN 强制校验 | sing-box 默认不拒绝错误 ALPN | 握手后自行校验 `NegotiatedProtocol == "openfir/2"`，否则拒绝（参考 trojan 用 NegotiatedProtocol 做 fallback 的写法） |
| 出站拨号（detour/bind_interface/routing_mark/递归 DNS） | `common/dialer` + `option.DialerOptions` | 直接复用 |
| 目标地址序列化（域名/IPv4/IPv6/端口） | `M.SocksaddrSerializer`（sing/common/metadata） | 直接复用，与 trojan 头一致 |
| 多路复用/连接池 | `common/mux` + `sing-mux`（已作为依赖，支持 TCP stream 与 UDP packet stream、brutal） | 出站/入站各一行接线，即可支持标准 `multiplex` 配置 |
| UDP over TCP 兜底 | `common/uot`（`NewRouter` 等） | UDP 代理可先用 UoT 语义落地 |
| 连接生命周期/作用域 | `adapter.Lifecycle`、`adapter.Scope`、`inbound.Adapter`/`outbound.Adapter` | 直接嵌入 |

---

## 4. OpenFIR 协议事实（源码核对）

> 逐字段细节见 [openfir-wire-protocol.md](research/openfir-wire-protocol.md)。本节只列与本方案决策相关的事实。

### 4.1 握手（TCP + TLS 1.3，ALPN `openfir/1`）

| 方向 | 长度 | 布局 |
| :--- | :--- | :--- |
| Client → Server | 81 B | `[0]=0x01 ConnKindControl` + `[1:17] 16B clientNonce` + `[17:49] 32B X25519 pub` + `[49:81] 32B authProof(role="client")` |
| Server → Client | 87 B | `[0]=0x01 ok` + `[1:5] 4B sessionID` + `[5:21] 16B serverNonce` + `[21:53] 32B X25519 pub` + `[53:85] 32B authProof(role="server")` + `[85:87] 2B UDP 端口` |
| TCP 数据道握手（每条新 TLS 连接） | 53 B | `[0]=0x02 ConnKindTCPData` + `[1:5] sessionID` + `[5:21] nonce` + `[21:53] authProof(role="data-lane")`；服务端回 1 字节 `0x01` |

- authProof = `HMAC-SHA256(MasterKey, "OpenFIR-v1-Auth-" + role + EKM + nonce)`，其中 `EKM = ExportKeyingMaterial("EXPORTER-OpenFIR-v1-ChannelBind", nil, 32)`。**这就是"自签证书也能防 MITM"的机制**。
- 认证在 TLS 之上再做一次，因此服务端通常用自签/临时证书 + `InsecureSkipVerify`，靠 EKM+MasterKey 保证对端身份。
- MasterKey 来源：64 位 hex（做过一次 HKDF）或 `pass:<passphrase>`（Argon2id 32 MiB, t=2, p=2）。
- UDP 密钥：`HKDF-SHA256(MasterKey ‖ X25519_shared, salt=sessionID, info="OpenFIR-v1-UDP-{C2S,S2C}-{Key,Salt}")`，每方向独立 AES-256-GCM key + 4B nonce salt。

### 4.2 UDP 数据道

~~~text
wire = [4B Magic "OF1\x01"][1B Flags][4B SessionID][8B MonotonicSeq]  = 17B AAD
       ‖ AES-256-GCM( payload, nonce = 4B dirSalt ‖ 8B seq ) ‖ 16B tag     （总开销 33B）
payload = [4B BlockIdx][1B Encoding][2B SliceIdx][2B TotalSlices][8B SendNano][data ≤1200B] = 17B slice 头
~~~

- Flags：`0x01 Probe` / `0x02 ProbeAck` / `0x03 Data` / `0x04 Parity`。
- 抗重放：16384 包滑动位图（`ReplayWindowWords=256 × 64bit`），`Allow` 预检 + AEAD 成功后 `Record`。
- FEC：`DefaultDataShards=16`，`MaxParityShards=16`（CLI 默认 `max-parity=8`），GF(256) `0x11D`，Cauchy 矩阵；`AdaptiveController` 按观测丢包率自动增减 parity（无损链路 parity=0，**严格 0% 开销**）。
- 拥塞控制：`NormalizedOWDTracker`（Kalman 化单向时延梯度）+ `Controller`（4 MiB/s 起步、0.5–1000 MiB/s、15 ms 队列预算、32 KiB–256 KiB 微突发、25 ms 重传冷却）。
- 动态 failover：反馈中 `LossRatio > 0.35 && MissingSlices > 8` 时置 `udpDegraded`，把流量切到 TLS TCP 数据道（health 时按权重混合发送，保持 TCP 热备）。

### 4.3 控制通道

帧格式 `[1B type][4B BE length][body]`，上限 4 MiB（`MaxCtrlMsgBytes`）。消息类型：`0x10 TransferReq`、`0x11 TransferMeta`、`0x12 CASQuery`、`0x13 CASReply`、`0x14 ZeroBlock`、`0x15 BlockAck`、`0x16 BlockNack`、`0x17 UDPFeedback`、`0x18 Fin`、`0x19 FinAck`、`0x1A Abort`。

### 4.4 TCP 数据道

块帧 `[4B BlockIdx][1B Encoding][4B WireLen][payload]`（9B 头，上限 2 MiB/块）。多个并行 TLS 连接各跑块帧；块可乱序到达。

### 4.5 平台与依赖

- 纯 Go，`CGO_ENABLED=0`，仅依赖 stdlib + `golang.org/x/{crypto,sys}`。
- Linux 专有快路径：`UDP_SEGMENT`(103) GSO 批量写、`UDP_GRO`(104) 批量读、16 MiB socket buffer、`SO_RCVBUFFORCE`、`SO_REUSEPORT`；非 Linux 有独立实现（`udp_other.go`/`udp_windows.go`，退化为普通 `ReadFrom/WriteTo`）。
- 会话单端口：控制 + TCP 数据道 + UDP 数据道共用服务端监听端口；UDP 端口由服务端在 87B 响应里下发（当前实现等价于同端口）。


## 5. 差距分析：OpenFIR 现状 vs 代理隧道所需

| 维度 | OpenFIR 现状 | 代理隧道需求 | 处理方式 | 阶段 |
| :--- | :--- | :--- | :--- | :--- |
| 目标地址 | 无；只有文件名 | 每条连接/每个 UDP 会话必须有目标 `Socksaddr` | 会话流首部写 `[1B ver][1B network][Socksaddr]`（trojan 模式） | P1 |
| 多路复用 | 无；1 session = 1 传输 | 大量并发连接共享会话/池化 | P1 用 sing-box 通用 `multiplex`（sing-mux，`mux.Destination` 哨兵地址）；原生 session mux 不在 v1 范围 | P1/P3 |
| 版本/能力协商 | 无（仅 ALPN `openfir/1`，代码不校验） | 必须可演进、可降级拒绝 | 新 ALPN `openfir/2` + hello 内 version/flags；连接后强制校验 | P1 |
| 认证 | 单 PSK；data lane 未绑定 session（W4） | 多用户、data lane 绑定 session、可审计 | hello 带 `name`；lane 证明绑定 `sid + control EKM`；每用户独立 secret | P1 |
| 流语义 | 无可靠序字节流（块偏移由 CAS 记录告知） | `net.Conn`：有序、可靠、全双工、可半关闭 | 块头携带 `streamOffset`，接收端按偏移重排；新增 FIN/HalfClose 控制消息 | P1 |
| 重传/丢包 | 块 ACK/NACK + 12 ms NACK 宽限 + 30 ms 反馈 | 交互流量需要更快的 RTO/快速重传 | 保留 FEC；P2 调优 ACK 节奏（2–5 ms）、块级快速重传、可选 slice 级 NACK | P2 |
| 流控 | 无接收端窗口（只有 cwnd/inflight） | 对端不读时必须背压，不能无限缓冲 | 新增 `WindowUpdate`（字节信用，初始 4 MiB） | P2 |
| keepalive/半开 | 无 | 需要心跳与会话空闲回收 | `Ping/Pong` 控制消息 + `idle_timeout` | P1 |
| 拥塞控制 | 延迟梯度 + pacing，按文件块驱动 | 按字节流驱动，多流公平 | 移植 `cc.go`，反馈改为按 session 统计；P3 再考虑多会话公平 | P2/P3 |
| UDP peer 绑定 | 采用"最后见到的地址"（W5） | 防重定向/重绑定 | 首次探测即绑定；可选只接受与 control 同 IP 的 UDP 源；显式 `MsgRebind` 预留 | P2 |
| 压缩 | 每块熵门控 DEFLATE | 代理流量多为已加密，收益≈0 | **不移植**（保留 encoding 位） | — |
| 文件语义 | CDC/CAS/Merkle/续传/目录树 | 不需要 | **不移植**（v1 非目标；将来可做独立 service） | — |
| 多用户限速/公平 | 无 | 可选 | P3 视需求（session 调度 + 令牌桶） | P3 |
| 可观测性 | ProgressSnapshot（GUI 遥测） | 日志 + Clash API 流量统计 | 用 sing-box logger；连接统计走内核既有机制 | P1–P3 |

---

## 6. 关键设计决策（含选项与推荐）

> 每条决策标注：推荐方案、理由、影响面、需你确认与否。§14 汇总需确认项。

### D1 范围：隧道协议，而非文件传输
- **推荐**：范围选项 B（§2）。v1 只做"代理隧道"；文件传输能力不进 sing-box 核心。
- 理由：sing-box 是代理平台；文件传输层会引入磁盘 IO/续传/目录安全等大量非核心逻辑，且无法复用 router/route。
- 影响：`transport/openfir` 只保留会话/可靠传输/加密/FEC/CC。

### D2 命名与类型字符串
- **推荐**：JSON `"type": "openfir"`；`constant.TypeOpenFIR = "openfir"`；展示名 `"OpenFIR"`；包路径 `protocol/openfir`、`transport/openfir`。
- 理由：与目录名/类型字符串一致是 sing-box 惯例；`ProxyDisplayName` 需要新增 case，否则日志/Clash API 显示 Unknown。

### D3 线协议版本：新增 `openfir/2`，不复用 `openfir/1`
- **推荐**：新 ALPN `openfir/2`、新明文 magic `OF2`；密码学构造与参数尽量沿用，但所有 HKDF/HMAC label 升级为 `OpenFIR-v2-*`。
- 理由：v1 无版本协商、认证消息不绑定 session（W4）、帧语义是文件块；若在 `openfir/1` 上偷偷改语义会造成"同名不同协议"的灾难。新 ALPN 让两类实现可以共存、可明确报错。
- 代价：**不与 openfir CLI 互通**。若必须互通，只能保留文件传输模式（选项 A）。
- 需确认（§14-Q2）。

### D4 分层落点：`transport/openfir` 会话层 + `protocol/openfir` 协议层
- **推荐**：仿 `protocol/trojan` + `transport/trojan` 的现有切分：
  - `transport/openfir`：提供 `Dial(ctx, server, sessionOptions) (net.Conn, error)` 与 `Listen(...)/Accept()`；内部做握手、控制通道、块 ARQ、FEC、CC、载体管理。**只依赖 `common/*` + sing 库，不依赖 `protocol/`**（符合依赖方向）。
  - `protocol/openfir`：inbound 用 `common/listener` 接收 TCP/UDP；outbound 用 `common/dialer` + `common/tls` 建会话；负责目标地址头、路由、multiplex、UoT 接线。
- 理由：会话层是"可复用传输"，未来若有第二个协议想跑在 OpenFIR 上可直接用；也便于单测（会话层可独立做 loopback 测试）。

### D5 会话模型：一个 session = 一条可靠有序全双工字节流
- **推荐**：P1 v1 近似"一次会话一条流"；多路复用交给 sing-box 标准 `multiplex` 配置（sing-mux 在会话字节流之上跑）。
- 理由：
  - 对上层暴露 `net.Conn` 后，sing-box 的 `common/mux`、`common/uot`、`bufio`、sniffing、route 全部零改动可用；
  - 不需要自研流表/窗口/公平调度（单流由 TCP 式 ARQ + 窗口解决）；
  - sing-box 的 `multiplex` 已实现连接池（`MaxConnections/MinStreams/MaxStreams/brutal`），正好覆盖"每次连接都重建会话太贵"的问题。
- 代价：不开启 multiplex 时，每个代理连接 = 一次 OpenFIR 握手（TLS + X25519 + UDP 探测 ≈ 2–3 RTT）。P3 可加"会话池/预连接"缓解。
- 备选（P3 以后）：会话内原生 frame mux（streamID + 每流窗口 + datagram frame）。**v1 不做**，避免重写 QUIC 级流层；如果将来做，作为 `openfir/3` 或能力位扩展。

### D6 载体策略：TCP lanes + UDP lane，auto 探测 + 运行期降级
- **推荐**：直接对齐 openfir 设计：
  - `mode: auto`（默认）：握手后探测 UDP；可达则 UDP 承载 + TCP lanes 热备；不可达/劣化则全走 TCP。
  - `mode: udp`：仅 UDP（UDP 被墙即失败）。
  - `mode: tcp`：仅多路 TLS TCP lanes（100% 抗 UDP 封锁）。
  - 降级条件沿用：`loss > 35% && missing > threshold` 或块停滞 `max(4·SRTT, 350ms)`。
- P1 先实现 `mode: tcp` 子集（单 lane 起步），P2 加 UDP 与 auto。

### D7 可靠传输：块级 ARQ + 字节偏移重排
- **推荐**：块 = 传输单位（默认 64 KiB，可配 16–256 KiB），块头携带 `[8B streamOffset][4B payloadLen][1B flags]`；接收端按 `streamOffset` 重排写入 `net.Conn` 读缓冲。
  - UDP 载体：块 → slices（1200B 载荷）→ FEC 组（沿用 openfir 编码器）→ AEAD 数据报；接收端 FEC 恢复 + 缺口 NACK + 超时重传。
  - TCP 载体：块直接以 `[4B blockSeq][1B enc][4B wireLen][payload]` 帧发送（沿用 openfir TCP 帧），内核保证可靠性，仅需重排。
  - 统一 `BlockAck/Nack` 只对 UDP 载体生效；TCP 载体无需 ACK。
- 理由：最大化复用 openfir 的 FEC/CC/切片逻辑；块粒度比包粒度更容易做 FEC 与批量。
- 需确认（§14-Q3）：块大小/是否保留 slice 级 NACK。

### D8 加密与认证：沿用 openfir 构造 + 修复已知弱点
- **保留**：TLS 1.3 控制面；RFC 8446 exported keying material 做 channel binding；PSK HMAC 互认证；X25519 每会话 PFS；AES-256-GCM；17B AAD + 8B seq；16384 抗重放。
- **修改**：
  1. HMAC 输入加入 `name` 与 `sid`，data-lane 证明绑定 control 会话（修 W4）；
  2. 每用户独立 secret（多用户），不再全局单 PSK；
  3. 明确禁止 `verify-ca=false + passphrase` 的默认组合（沿用 sing-box TLS 语义：`insecure` 显式开启）；
  4. v1 不做 in-session rekey（文档声明），预留 `MsgRekey` 能力位与消息号；
  5. 预留 `Argon2id 随机 salt` 字段（新 secret 格式），避免 W1 的固定盐。
- 影响：`transport/openfir/crypto.go` 需从 openfir `security.go` 改编而非复制。

### D9 TLS 复用 sing-box `common/tls`（"sing-box 有的优先用"）
- **推荐**：
  - inbound：`option.InboundTLSOptionsContainer` + `tls.NewServer(ctx, logger, options.TLS)`；`Start` 里启动、`ConnectionHandler` 里 `tls.ServerHandshake`。
  - outbound：`option.OutboundTLSOptionsContainer` + `tls.NewClientWithOptions` + `tls.NewDialer`（或 manually `tls.ClientHandshake` 以拿到 `ConnectionState`）。
  - 强制 `min_version = "1.3"`、`alpn = ["openfir/2"]`（用户可改但校验失败即报错）；证书/ACME/证书提供者全部继承 sing-box 配置。
  - **限制**：若启用了 uTLS 指纹伪装/REALITY，则无法保证 `ExportKeyingMaterial` 可用且 REALITY 会改变握手语义 → 配置校验阶段直接报错（"openfir requires standard TLS, utls/reality is not supported"）。本 fork 默认构建已关闭 `with_utls`，默认路径就是标准 crypto/tls。
  - 服务端证书：推荐真证书（与 openfir 的 verify-ca 对齐）；也可自签 + `insecure: true`，安全性由 EKM+PSK 保证（需在文档中讲清楚）。
- 需验证（§13-R2）：`common/tls` 的 `Conn.ConnectionState()` 在标准路径下返回的 state 可正常调用 `ExportKeyingMaterial`（默认实现就是 *tls.Conn，因此成立；若配置了 ECH 也成立）。

### D10 认证模型：多用户（users）
- **推荐**：
  - inbound：`users: [{name, secret}]`；`secret` 支持 64-hex 或 `pass:<passphrase>`（Argon2id，参数对齐 openfir）。
  - outbound：`secret` + 可选 `name`（默认 "default"）。
  - 服务端按 hello 中的 `name` 查用户；未知用户/错误 secret → 统一返回 `auth_failed`（不区分，防用户枚举）。
  - 每用户 `MasterKey` 独立；审计日志记录 `metadata.User`（与 sing-box 其它多用户协议一致）。
- 备选：单 `secret` 字段（简化，P1 可先做单用户，P3 再扩展 users）。**建议一开始就按 users 设计**，避免 wire 再改。

### D11 配置命名（字段级见 §9）
- **推荐**：`transport` 子对象承载 OpenFIR 特有参数（`mode/lanes/udp_port/fec/pacing/mtu/...`），其余全部复用 sing-box 标准字段（`listen`、`server`、`tls`、`multiplex`、`detour`…）。

### D12 平台与性能
- **推荐**：纯 Go、无 CGO；Linux 走 GSO/GRO + 16 MiB socket buffer 快路径（基于 `*net.UDPConn`），其它平台走逐包收发但保持相同 wire；Windows 保留 `timeBeginPeriod(1)` 高精度计时。
- 注意：GSO/GRO 需要拿到真实 `*net.UDPConn`；sing-box `common/listener` 返回的正是 `*net.UDPConn`（`Listener.UDPConn()`），因此可复用；但 **P1 不建议**先接 GSO，先把功能跑通。
- 注意 2：`common/listener.ListenUDP()` **不会**设置 socket buffer（只有 `ListenPacket`/dialer 路径加 8 MiB）。高带宽 UDP 道需自行 `UDPConn().SetReadBuffer/SetWriteBuffer(16 MiB)`，或走 `ListenUDPWithConfig` 传自定义 `net.ListenConfig.Control`（可用 `control.UDPSocketBuffer`）。

### D13 上游化 vs fork 内落地
- **推荐**：先在本 fork 内 `protocol/openfir` + `transport/openfir` 落地；代码按上游规范写（docs EN+ZH、schema 自动、无 build tag），以便未来抽成 `sing-openfir` 模块或提 PR。
- 需确认（§14-Q4）。

---

## 7. 目标架构

### 7.1 分层与数据流

~~~text
sing-box router / route / DNS / sniffing / inbound detour
                    ▲                          │
        net.Conn / N.PacketConn        DialContext / ListenPacket
                    │                          ▼
        ┌──────────────────────────────────────────────────┐
        │ protocol/openfir                                 │
        │  inbound : listener(TCP+UDP) → TLS → session     │
        │            → target header → RouteConnectionEx   │
        │            optional: common/mux.Router           │
        │            optional: uot.NewRouter (UDP)         │
        │  outbound: common/dialer + common/tls            │
        │            → session → write target header       │
        │            optional: common/mux.Client           │
        └──────────────────────────────────────────────────┘
                    │ net.Conn（可靠有序全双工字节流）
        ┌──────────────────────────────────────────────────┐
        │ transport/openfir (session)                      │
        │  handshake.go   TLS1.3 + EKM HMAC + hello/caps   │
        │  control.go     [type][len][body] 帧 + 消息分发   │
        │  stream.go      块→字节流 重组、窗口、半关闭      │
        │  arq.go         块 ACK/NACK、重传、stall 检测     │
        │  carrier_udp.go AEAD + 抗重放 + FEC + CC + probe  │
        │  carrier_tcp.go 多 lane + 块帧 + 热备             │
        │  fec/  cc/  crypto/  netio/  （自 openfir 移植）  │
        └──────────────────────────────────────────────────┘
                    │
        kernel sockets（TCP / UDP，Linux GSO/GRO 可选）
~~~

### 7.2 会话生命周期

**客户端（outbound）**
1. `dialer.DialContext(tcp, server)` → `tls.ClientHandshake`（sing-box TLS 配置，ALPN `openfir/2`）。
2. 发送 ClientHello（87+name 字节）→ 收 ServerHello（校验 status/version/HMAC）。
3. 由 `EKM + X25519 + PSK` 派生 sessionSecret 与 c2s/s2c 密钥。
4. 按 `mode` 打开 N 条 TLS data lane（各自 attach 证明）与/或 UDP probe（3 次 × 60 ms）。
5. 写入目标地址头（TCP）或开始 UoT/mux 帧；进入运行时。
6. 关闭：半关闭 → 等对端 FIN → 关闭所有 socket；异常则 `MsgError/GoAway`。

**服务端（inbound）**
1. `listener` 接受 TCP conn → `tls.ServerHandshake` → 读 ClientHello → 查用户 → 回 ServerHello（分配 sid）。
2. 注册 session；接受 data lane attach（校验绑定）与 UDP probe（绑定 peer）。
3. 会话流首部解析目标地址 → 构造 `InboundContext{Inbound, InboundType, Source, Destination, User}` → `router.RouteConnectionEx`。
4. 空闲超时/错误回收 session，`scope.Add(close)` 保证关停。

### 7.3 并发模型（每 session）

| goroutine | 数量 | 职责 |
| :--- | :--- | :--- |
| control reader | 1 | 读控制帧；分发 ACK/NACK/Feedback/Ping/Window/FIN/Error |
| control writer | 1（或互斥锁） | 序列化控制帧（有界队列，满则丢弃 Ping/合并 ACK） |
| UDP rx | 1 | 读数据报 → 头解析 → AEAD/抗重放 → FEC → 块重组 |
| UDP tx | 1 | 出块队列 → 切片 → FEC → `WaitPace` → 批量写 |
| per TCP lane rx | N | 读块帧 → 块重组 |
| per TCP lane tx | N | 共享块队列消费 → 写帧 |
| ack/timer | 1 | 周期性发送 ACK/Feedback/WindowUpdate；stall 检测；ping |
| reader/writer 上层 | 由使用方决定 | `net.Conn.Read/Write` 阻塞语义 |

内存预算（每 session，默认值）：tx 块队列 256 KiB + 重传环 1 MiB + rx 重排窗口 4 MiB（可由配置收缩）。需在 P2 做压测校准。

### 7.4 包布局（预计 ~3.5–5 kLOC）

~~~text
option/openfir.go
constant/proxy.go                       (修改：TypeOpenFIR + 展示名)
protocol/openfir/inbound.go             ~250 行
protocol/openfir/outbound.go            ~300 行
protocol/openfir/conn.go                目标地址头、ClientConn/ServerConn 包装
protocol/openfir/auth.go                用户表、secret 解析（hex/pass:）
transport/openfir/session.go            会话对象、生命周期、Dial/Listen
transport/openfir/handshake.go          hello/ServerHello/caps/lane attach
transport/openfir/control.go            控制帧编解码与消息分发
transport/openfir/stream.go             字节流重组、窗口、半关闭
transport/openfir/arq.go                块 ACK/NACK/重传/stall
transport/openfir/carrier_udp.go        UDP 载体（AEAD/抗重放/FEC/CC/probe）
transport/openfir/carrier_tcp.go        TCP 多 lane 载体
transport/openfir/crypto.go             userKey/KDF/EKM 证明/AES-GCM/抗重放（改编自 security.go）
transport/openfir/fec/fec.go            （移植 internal/fec）
transport/openfir/cc/cc.go              （移植 internal/cc）
transport/openfir/netio/{udp_linux.go,udp_windows.go,udp_other.go}（移植 internal/netio）
include/registry.go                     (修改：2 行注册)
docs/configuration/{inbound,outbound}/openfir.md(+zh)
docs/configuration/{inbound,outbound}/index.md(+zh) 表格行
mkdocs.yml                              导航
docs/schema.json                        make schema 生成
test/openfir_test.go                    e2e
~~~

### 7.5 与 sing-box 组件交互（关键序列）

**出站 TCP 代理由 `DialContext` 触发**：
~~~text
route → outbound.DialContext(network=tcp, dest)
  → (multiplex 开启?) mux.Client.DialContext → 用哨兵地址调用 openfirDialer
  → session = openfir.Dial(ctx, server, opts)
  → 写 [ver][network][dest.Socksaddr] 到 session
  → 返回 session 作为 net.Conn
route → 双向 io.Copy / bufio 转发
~~~

**入站**：
~~~text
listener(TCP) → NewConnection(conn)
  → tls.ServerHandshake → hello 校验 → session.AcceptStream(conn)
  → 读 [ver][network][Socksaddr] → metadata
  → router.RouteConnectionEx(ctx, conn, metadata, onClose)
（若启用了 multiplex，router 已被 common/mux.NewRouterWithOptions 包装，sentinel 地址会交给 sing-mux service）
~~~

---

## 8. 线协议 `openfir/2` 规格（隧道 profile）

> 目标：可实现的、版本化的、能表达"一条可靠字节流 + 控制面 + 双载体"的最小协议。所有多字节整数 **大端**；变长整数不用 varint（保持与 openfir 一致的定长风格，便于审计）。

### 8.1 版本与能力协商

| 项 | 值 |
| :--- | :--- |
| ALPN | `openfir/2`（服务端强制校验 `NegotiatedProtocol`，否则拒绝） |
| 明文 magic（UDP） | `"OF2\x02"`（4B） |
| 协议版本 | `0x02`（hello 中 1 字节；服务端不接受其它值） |
| 能力位 flags | bit0 `udp`、bit1 `tcp_lanes`、bit2 `datagram`(预留)、bit3 `rekey`(预留)、bit4 `fec`、bit5 `compression`(预留) |
| 协商规则 | 双方取 AND；服务端在 ServerHello 回最终 flags；客户端不得使用未协商位 |

### 8.2 控制连接握手（TLS 1.3 建立后立即发送）

**ClientHello（`87 + len(name)` 字节）**

| 偏移 | 长度 | 字段 |
| ---: | ---: | :--- |
| 0 | 4 | magic `"OF2\x02"` |
| 4 | 1 | version `0x02` |
| 5 | 1 | flags（客户端能力） |
| 6 | 1 | nameLen |
| 7 | nameLen | name（UTF-8，服务端用户标识；客户端默认 "default"） |
| 7+n | 16 | clientNonce（CSPRNG） |
| 23+n | 32 | clientX25519Pub |
| 55+n | 32 | authProof = HMAC-SHA256(userKey, `"OpenFIR-v2-Auth-client"` ‖ EKM32 ‖ nonce ‖ name) |

> EKM32 = `tls.ConnectionState.ExportKeyingMaterial("EXPORTER-OpenFIR-v2-ChannelBind", nil, 32)`。

**ServerHello（成功 93 字节 / 失败 `6 + len(reason)` 字节）**

| 偏移 | 长度 | 字段 |
| ---: | ---: | :--- |
| 0 | 4 | magic `"OF2\x02"` |
| 4 | 1 | status：`0x00` ok，`0x01` auth_failed（**未知用户与错误 secret 统一返回，防用户枚举；具体原因只记服务端日志**），`0x03` version_unsupported，`0x04` busy，`0x05` alpn_mismatch，`0x02` 保留 |
| 5 | 1 | version（ok 时） |
| 6 | 1 | flags（协商结果） |
| 7 | 4 | sessionID（服务端随机生成，非 0，避免与活跃会话冲突） |
| 11 | 2 | udpPort（0 = 无 UDP；否则 UDP 数据道端口。服务端应填 `listener.UDPAddr().Port` 的实际绑定端口，`listen_port: 0` 时尤其重要） |
| 13 | 16 | serverNonce |
| 29 | 32 | serverX25519Pub |
| 61 | 32 | authProof = HMAC-SHA256(userKey, `"OpenFIR-v2-Auth-server"` ‖ EKM32 ‖ nonce ‖ sessionID) |

失败时：`[magic 4B][status 1B][reasonLen 1B][reason]` 后关闭；客户端必须给出可读错误（修 openfir W9）。

**会话密钥派生**

~~~text
shared   = X25519(clientPriv, serverPub)
sessionSecret = HKDF-SHA256(ikm = userKey ‖ shared, salt = BE32(sessionID),
                            info = "OpenFIR-v2-Session-Secret")        // 32B
authKeyLane    = HKDF-SHA256(sessionSecret, salt="", info="OpenFIR-v2-DataLane-Auth")
c2sKey = HKDF-SHA256(sessionSecret, salt=BE32(sessionID), info="OpenFIR-v2-UDP-C2S-Key")
s2cKey = HKDF-SHA256(sessionSecret, salt=BE32(sessionID), info="OpenFIR-v2-UDP-S2C-Key")
c2sSalt = HKDF-SHA256(sessionSecret, salt=BE32(sessionID), info="OpenFIR-v2-UDP-C2S-Salt")[0:4]
s2cSalt = HKDF-SHA256(sessionSecret, salt=BE32(sessionID), info="OpenFIR-v2-UDP-S2C-Salt")[0:4]
~~~

> 与 openfir/1 相比：IKM 从 `MasterKey‖shared` 改为 `userKey‖shared`（多用户），并新增 `sessionSecret` 作为中间层，便于将来加 `MsgRekey`（只轮换 sessionSecret 派生的密钥）。

### 8.3 TCP 数据道附着（每条 lane 一条新 TCP+TLS）

| 偏移 | 长度 | 字段 |
| ---: | ---: | :--- |
| 0 | 1 | kind `0x02` |
| 1 | 4 | sessionID |
| 5 | 16 | laneNonce |
| 21 | 32 | laneProof = HMAC-SHA256(authKeyLane, `"OpenFIR-v2-DataLane"` ‖ BE32(sid) ‖ EKM32 ‖ laneNonce) |

服务端回 1 字节 status（0x00 ok / 0x01 reject）。**修复 W4**：证明绑定 sid + 会话密钥，不再只绑 lane 自己的 TLS。

### 8.4 控制消息（控制连接上，`[1B type][4B len][body]`）

| type | 名称 | 方向 | body |
| ---: | :--- | :--- | :--- |
| `0x01` | Ping | 双向 | 8B opaque |
| `0x02` | Pong | 双向 | 8B opaque（回显） |
| `0x20` | BlockAck | 接收方→发送方 | 若干 (u32 startBlock, u16 count) 区间，表示已完整收到并写入重排缓冲 |
| `0x21` | BlockNack | 接收方→发送方 | 若干 (u32 startBlock, u16 count) 缺口区间（FEC 宽限期后） |
| `0x22` | Feedback | 接收方→发送方 | `[8B wireBytesDelivered][8B normGradient f64][8B standingQueueUs i64][8B lossRatio f64][4B fecRecovered]`（沿用 openfir 布局，去掉块/slice 列表） |
| `0x23` | WindowUpdate | 接收方→发送方 | `[4B creditDelta]`（rx 已消费字节信用） |
| `0x24` | HalfClose | 双向 | `[1B dir]`：0 = 本端不再发送数据（FIN） |
| `0x25` | GoAway | 双向 | `[1B reason][2B len][msg]` 优雅关闭，等待在对途完成 |
| `0x26` | Error | 双向 | `[1B code][2B len][msg]` 致命错误，立即关闭 |
| `0x27` | Rebind | 客户端→服务端 | `[4B sid][16B nonce][32B hmac]`（预留，用于 UDP 地址变更；v1 可不实现，收到即忽略） |
| `0x28` | Rekey | 双向 | 预留（能力位 bit3）；v1 不发送 |
| `0x10–0x1F` | 保留 | — | 留给文件传输扩展（Transfer/CAS/Fin），v1 收到即 `Error(unsupported)` |

限制：`len ≤ 64 KiB`（控制消息都很小；比 openfir 的 4 MiB 更严）。

### 8.5 数据块与切片

**块载荷（TCP 与 UDP 共用逻辑结构）**

| 偏移 | 长度 | 字段 |
| ---: | ---: | :--- |
| 0 | 8 | streamOffset（该块首字节在字节流中的偏移，单调递增） |
| 8 | 4 | payloadLen（1..blockSize） |
| 12 | 1 | flags（bit0=retransmit，bit1=reserved compression） |
| 13 | payloadLen | data |

- blockSeq：发送端按发送顺序 0,1,2,… 编号（u32，回绕前重建会话），接收端用 `blockSeq⇒streamOffset` 映射来回报 ACK/NACK。
- UDP：块被切成 `ceil((13+payloadLen)/1200)` 个 slice，slice 头沿用 openfir 17B `[4B blockSeq][1B enc][2B sliceIdx][2B totalSlices][8B sendNano]`；FEC 组沿用 openfir（16 data shards / 自适应 parity，4 ms 或 16 片触发）。
- TCP：帧沿用 `[4B blockSeq][1B enc][4B wireLen][payload]`（9B 头）；多 lane 可并行发送不同 blockSeq，接收端按 streamOffset 重排。
- 流结束：`HalfClose` 消息；对端收到后关闭读侧（`io.EOF`）。
- 块大小默认 64 KiB；UDP 下每块独立 FEC 组（≤16 片/组），交互流量建议 8–16 KiB（P2 自适应）。

### 8.6 UDP 数据报

~~~text
[4B magic "OF2\x02" ][1B flags][4B sessionID][8B seq]   = 17B AAD
‖ AES-256-GCM(payload, nonce = 4B dirSalt ‖ 8B seq) ‖ 16B tag
payload = [7B FEC 头 groupID4|D1|P1|shardIdx1] + slice(17B 头 + ≤1200B data)
flags: 0x01 Probe, 0x02 ProbeAck, 0x03 Data, 0x04 Parity
~~~

- 抗重放：每方向 16384 包滑动窗口（沿用 openfir 算法）。
- peer 绑定：服务端在收到首个合法 `Probe` 时把 `(sid, srcIP:port)` 绑定；之后只接受该地址（可选 `udp_peer_binding: control_ip` 更严：IP 必须与 control 连接一致）。
- Probe：客户端发 `Probe`（8B token）→ 服务端回 `ProbeAck`（同名 token）→ 客户端得到 initialRTT；3 次 × 60 ms 尝试，失败则 `udpDegraded`。
- MTU：slice 数据 ≤1200B（可在 1100–1400 配置）；整包 ≤1257/1259B，低于 IPv6 最小 MTU。

### 8.7 auto 模式状态机

~~~text
CONNECTING ─(握手成功)→ PROBING
PROBING ─(probe ack)→ HYBRID      // UDP 主 + TCP 热备
PROBING ─(3 次超时)→ TCP_ONLY     // UDP 不可用
HYBRID  ─(loss>35% 且 missing>8 或 stall)→ TCP_DEGRADED  // 全量切 TCP，保留探测
TCP_DEGRADED ─(可选：周期复探，N 次健康后回 HYBRID)
任一状态 ─(control 断开/致命错误)→ CLOSED
~~~

### 8.8 流控与重传时序

- **流控**：接收端 `rxWindow = 4 MiB`（配置）；剩余可接收 < 50% 时发 `WindowUpdate`；发送端 `inflightBytes ≤ rxWindow` 才可发新块（重传不受窗口限制）。
- **ACK**：UDP 载体下，接收端每收到 1 个块即更新位图，按 2 ms 定时器批量发 `BlockAck`（减少小包）；TCP 载体不发 ACK。
- **快速重传**：NACK 宽限期默认 6 ms（openfir 12 ms → 交互收紧）；重传冷却 25 ms；块停滞 `max(4·SRTT,350ms)` 触发切 TCP。
- **FEC**：无损时 parity=0；丢包率自适应；FEC 恢复的块直接计入 ACK。
- **RTT/CC**：沿用 `cc.go`；反馈周期 20 ms（openfir 30 ms 偏保守，P2 压测后定）。

### 8.9 与 openfir/1 的差异汇总

| 项 | openfir/1 | openfir/2（本方案） | 原因 |
| :--- | :--- | :--- | :--- |
| ALPN / magic | `openfir/1` / `OF1\x01` | `openfir/2` / `OF2\x02` | 语义不兼容，必须隔离 |
| hello | 固定 81/87B，无 name/version/flags | +version/flags/name，+status 错误码 | 多用户/演进/可诊断 |
| 认证 | 单 PSK；lane 不绑 session | users；lane 绑 sid+session key | 修 W4；多用户 |
| 会话语义 | 单次文件传输 | 全双工字节流（`net.Conn`） | 代理语义 |
| 流复用 | 无 | sing-box `multiplex`（外部 mux） | 复用既有设施 |
| 块寻址 | CDC 块索引（由 CAS 告知偏移） | `streamOffset` 内联在块头 | 无需 CAS 协商 |
| 控制消息 | 文件传输 0x10–0x1A | 传输层 0x01/0x02/0x20–0x28 | 语义替换 |
| 流控 | 无 | WindowUpdate 信用 | 背压 |
| keepalive | 无 | Ping/Pong + idle_timeout | 半开检测 |
| 压缩/CDC/Merkle/CAS | 有 | 无（保留扩展位） | 非代理需求 |
| 密钥 | MasterKey 单层 | userKey → sessionSecret → 方向密钥 | 多用户 + 为 rekey 预留 |
| UDP peer | 最后见到者 | 首次 probe 绑定 | 修 W5 |
| 控制消息上限 | 4 MiB | 64 KiB | 收紧 DoS 面 |


---

## 9. 配置 Schema（对齐 sing-box 风格）

### 9.1 入站示例

~~~json
{
  "type": "openfir",
  "tag": "openfir-in",
  "listen": "::",
  "listen_port": 443,

  "users": [
    { "name": "alice", "secret": "c0ffee...（64 hex）" },
    { "name": "bob",   "secret": "pass:correct horse battery staple" }
  ],

  "transport": {
    "mode": "auto",
    "tcp_lanes": 4,
    "udp_port": 0,
    "block_size": 65536,
    "udp_mtu": 1200,
    "fec": { "enabled": true, "data_shards": 16, "max_parity": 8 },
    "pacing": { "initial_mbps": 4, "max_mbps": 1000 },
    "udp_peer_binding": "probe"
  },

  "max_sessions": 256,
  "idle_timeout": "5m",

  "tls": {
    "enabled": true,
    "certificate_path": "/etc/ssl/fullchain.pem",
    "key_path": "/etc/ssl/privkey.pem",
    "alpn": ["openfir/2"],
    "min_version": "1.3"
  },

  "multiplex": { "enabled": true }
}
~~~

### 9.2 出站示例

~~~json
{
  "type": "openfir",
  "tag": "openfir-out",
  "server": "example.com",
  "server_port": 443,

  "name": "alice",
  "secret": "c0ffee...",

  "transport": {
    "mode": "auto",
    "tcp_lanes": 4,
    "block_size": 65536,
    "fec": { "enabled": true, "max_parity": 8 },
    "pacing": { "initial_mbps": 4, "max_mbps": 1000 }
  },

  "tls": {
    "enabled": true,
    "server_name": "example.com",
    "alpn": ["openfir/2"],
    "min_version": "1.3"
  },

  "multiplex": {
    "enabled": true,
    "protocol": "smux",
    "max_connections": 4,
    "min_streams": 4,
    "padding": false
  }
}
~~~

### 9.3 字段说明

**`transport`（入站/出站共用，命名 `OpenFIRTransportOptions`）**

| 字段 | 类型 | 默认 | 说明 |
| :--- | :--- | :--- | :--- |
| `mode` | string enum `auto,udp,tcp` | `auto` | 数据道策略 |
| `tcp_lanes` | int | 4 | 并行 TLS 数据道数量（0 = 仅控制连接；建议 1–8） |
| `udp_port` | uint16 | 0 | 0 = 与 `listen_port` 相同；服务端在 ServerHello 中下发 |
| `block_size` | int | 65536 | 传输块大小，16 KiB–256 KiB |
| `udp_mtu` | int | 1200 | UDP slice 载荷上限，1100–1400 |
| `fec.enabled` | bool | true | 关闭则 parity 恒 0（纯 ARQ） |
| `fec.data_shards` | int | 16 | 4–16（openfir 上限 32） |
| `fec.max_parity` | int | 8 | 0–16（openfir CLI 默认 8） |
| `pacing.initial_mbps` | float | 4.0 | 慢启动入口速率 |
| `pacing.max_mbps` | float | 1000.0 | 速率上限 |
| `udp_peer_binding` | string enum `probe,control_ip` | `probe` | UDP 源地址绑定策略（修 W5） |

**入站额外字段**

| 字段 | 说明 |
| :--- | :--- |
| `users[].name` / `users[].secret` | 多用户；至少一个。`secret` 支持 64-hex 或 `pass:<≥8 字符>`（Argon2id） |
| `max_sessions` | 并发会话上限（默认 256；认证通过后计入） |
| `idle_timeout` | 会话空闲回收（默认 5m，0 = 不回收） |
| `multiplex` | 标准 `InboundMultiplexOptions`（`enabled/padding/brutal`） |

**出站额外字段**

| 字段 | 说明 |
| :--- | :--- |
| `name` | 用户标识，默认 `"default"` |
| `secret` | 与入站 `users[].secret` 对应 |
| `multiplex` | 标准 `OutboundMultiplexOptions`（`protocol/max_connections/min_streams/max_streams/padding/brutal`） |

### 9.4 构造期校验（在 `NewInbound`/`NewOutbound` 中，不做 `option/*/validate`）

| 校验 | 失败信息（建议） |
| :--- | :--- |
| 入站必须有 `tls` 且 enabled | `openfir: tls is required` |
| alpn 必须包含 `openfir/2`（自动补齐，显式冲突则报错） | `openfir: alpn must contain "openfir/2"` |
| `tls.min_version` 必须 ≥ 1.3 | `openfir: tls 1.3 is required` |
| 配置了 `tls.utls.enabled` / `tls.reality` | `openfir: utls/reality is not supported (exporter channel binding required)` |
| 入站 `users` 非空且 secret 合法 | `openfir: invalid secret for user "x"` |
| `mode` 合法；`tcp_lanes` 0–16；`block_size`/`udp_mtu`/`fec` 范围 | 明确范围提示 |
| 出站 `server` 非空 | 由 `ServerOptions` 通用校验 |
| 入站 `udp_port` 非 0 且与 `listen_port` 不同 → 需额外绑定 | P2 支持，P1 先要求 0 |

### 9.5 与 OpenFIR CLI 参数的映射（迁移参考）

| OpenFIR CLI | sing-box 配置 |
| :--- | :--- |
| `-mode server/push/pull` | 由 `type: openfir` 的 inbound/outbound 位置决定（不再需要 mode） |
| `-listen :443` | `listen` + `listen_port` |
| `-server host:9900` | `server` + `server_port` |
| `-sni` / `-verify-ca` | `tls.server_name` / `tls.insecure`（取反） |
| `-tls-cert/-tls-key` | `tls.certificate_path` / `tls.key_path` |
| `-secret` | 入站 `users[].secret`；出站 `secret` |
| `-transport auto/udp/tcp` | `transport.mode` |
| `-tcp-streams` | `transport.tcp_lanes` |
| `-init-mbps / -max-mbps` | `transport.pacing.initial_mbps / max_mbps` |
| `-max-parity` | `transport.fec.max_parity` |
| `-max-sessions` | `max_sessions` |
| `-dir/-file/-name/-overwrite/-max-file-gb` | **无**（文件传输非目标） |

---

## 10. 文件级改动清单

> 依据 sing-box 上游"新增 snell 协议"提交（`14fd94e9`，恰好 16 个文件）的既定模式；本项目在其基础上增加 `transport/openfir` 子包。

### 10.1 修改（仅 3 处，全部是注册/名字表）

| 文件 | 改动 |
| :--- | :--- |
| `constant/proxy.go` | `TypeOpenFIR = "openfir"` + `ProxyDisplayName` 新增 `case TypeOpenFIR: return "OpenFIR"` |
| `include/registry.go` | `import .../protocol/openfir`；`InboundRegistry()` 中 `openfir.RegisterInbound(registry)`；`OutboundRegistry()` 中 `openfir.RegisterOutbound(registry)` |
| `mkdocs.yml` | `Configuration → Inbound/Outbound` 各加一行 `- OpenFIR: configuration/inbound/openfir.md` |

> **明确不改**：`box.go`、`adapter/`、`route/`、`dns/`、`common/`、`service/`、`daemon/`、`cmd/`。若实现中发现必须改这些，说明设计走偏，需要回到方案评审。**已验证无需修改公共代码**：`common/listener` 的 `ListenTCP()`/`ListenUDP()`/`UDPConn()` 已足够支撑"单端口 TCP+UDP 自管循环"，naive/masque/vless(QUIC) 均有同款先例（见 §13-R4）。

### 10.2 新增：配置与协议层

| 文件 | 内容 | 预计行数 |
| :--- | :--- | ---: |
| `option/openfir.go` | `OpenFIRInboundOptions` / `OpenFIROutboundOptions` / `OpenFIRUser` / `OpenFIRTransportOptions` / `OpenFIRFECOptions` / `OpenFIRPacingOptions` | ~150 |
| `protocol/openfir/inbound.go` | 注册、`inbound.Adapter`、TLS 服务端、listener(TCP)、`ListenUDP` 手动绑定、会话管理器、`NewConnection`、`Start/Close`、`uot.NewRouter` 与 `mux.NewRouterWithOptions` 接线（先 uot 后 mux） | ~350 |
| `protocol/openfir/outbound.go` | 注册、`outbound.AdapterWithDialerOptions`、TLS 客户端、session dial、目标地址头、`DialContext/ListenPacket`、`MultiplexEnabled/InterfaceUpdated/IdleConnectionKeeper` | ~350 |
| `protocol/openfir/conn.go` | `ClientConn`（写目标头）/`ServerConn`（读目标头）、UoT 连接包装 | ~150 |
| `protocol/openfir/auth.go` | 用户表、`secret` 解析（hex / `pass:` Argon2id）、constant-time 比较 | ~120 |

### 10.3 新增：传输/会话层（核心）

| 文件 | 内容 | 预计行数 |
| :--- | :--- | ---: |
| `transport/openfir/session.go` | `Session` 对象、状态机、`Dial`/`Accept`、生命周期、错误传播 | ~400 |
| `transport/openfir/handshake.go` | ClientHello/ServerHello/lane attach 编解码与校验、能力协商 | ~250 |
| `transport/openfir/control.go` | 控制帧编解码、消息分发、写队列 | ~250 |
| `transport/openfir/stream.go` | 字节流 `net.Conn`：块→有序字节、重排缓冲、窗口、`CloseWrite` | ~400 |
| `transport/openfir/arq.go` | 块 ACK/NACK 位图、重传环、stall 检测、快速重传 | ~350 |
| `transport/openfir/carrier_udp.go` | UDP 载体：probe、AEAD、抗重放、FEC 组、批量收发、降级 | ~500 |
| `transport/openfir/carrier_tcp.go` | TCP 多 lane：attach、块帧、lane 调度 | ~250 |
| `transport/openfir/crypto.go` | userKey/KDF、EKM proof、AES-GCM nonce、`ReplayWindow`（改编自 `security.go`） | ~300 |
| `transport/openfir/fec/fec.go` | 从 `internal/fec` 移植（GF(256)、Cauchy、Decoder、AdaptiveController） | ~520（复制） |
| `transport/openfir/cc/cc.go` | 从 `internal/cc` 移植（OWD Kalman、Controller、pacing） | ~380（复制） |
| `transport/openfir/netio/udp_linux.go` | GSO/GRO/缓冲/REUSEPORT（P2 可选） | ~160（复制） |
| `transport/openfir/netio/udp_windows.go` | Windows 计时器与缓冲（P2） | ~60（复制） |
| `transport/openfir/netio/udp_other.go` | 通用回退（P2） | ~50（复制） |

### 10.4 新增：文档与测试

| 文件 | 内容 |
| :--- | :--- |
| `docs/configuration/inbound/openfir.md` + `.zh.md` | 入站文档（结构/字段/示例/安全说明） |
| `docs/configuration/outbound/openfir.md` + `.zh.md` | 出站文档 |
| `docs/configuration/inbound/index.md` + `.zh.md` | 表格新增一行（type=openfir，Injectable=TCP） |
| `docs/configuration/outbound/index.md` + `.zh.md` | 表格新增一行 |
| `docs/schema.json` | 由 `make schema` 生成（不手写） |
| `test/openfir_test.go` | e2e：in-process box，TCP/UDP echo、大流量、并发、半关闭 |
| `transport/openfir/*_test.go` | 单测：握手向量、KDF/AEAD KAT、抗重放、FEC 编解码、块重排、窗口、ARQ 计时（fake clock） |
| `protocol/openfir/*_test.go` | 目标地址头、配置校验、用户表 |

> 许可与署名：移植文件保留 `// SPDX-License-Identifier: Apache-2.0` 与 `Copyright (c) 2026 The OpenFIR Authors`，并在文件头注明 "Ported to sing-box (GPLv3) from OpenFIR"；在文档页加 "Credits" 段落。**不新增仓库级 NOTICE 文件**，避免与上游结构冲突（如需，另议）。

---

## 11. 分阶段实施计划

> 估时为 1 名熟悉 Go 的开发者净投入（不含评审等待）。P1 之前必须解决 Go 工具链问题（§14-Q9）。

### P0 —— 规格冻结与骨架（1–2 天）✅ 已完成 2026-11-30

| 任务 | 产出 |
| :--- | :--- |
| 评审本方案，收敛 §14 待决项 | PLAN v1.0（决策冻结） |
| 安装/定位 Go 1.26.11；`go mod download` 成功 | 可构建环境 |
| `option/openfir.go` + `constant` + `include` 注册 + 空构造函数返回 "not implemented" | `sing-box check` 能解析新配置 |
| `make schema` + 文档占位页 | schema/文档骨架 |

**DoD**：新增配置可被 `sing-box check` 识别（构造期返回 not-implemented 属正常）；`go build ./...` 通过。

### P1 —— TCP 会话 + 代理跑通（5–8 天）✅ 已完成 2026-11-30

| 任务 | 说明 |
| :--- | :--- |
| 握手/认证 | TLS 服务端/客户端复用 `common/tls`；EKM proof；hello/ServerHello；用户表 |
| 控制通道 | 帧编解码；Ping/Pong/GoAway/Error/HalfClose |
| TCP 载体 | N 条 lane attach；块帧；块重排 |
| 字节流 | `net.Conn` 读/写/`CloseWrite`/deadline；窗口（初版固定 4 MiB） |
| ARQ | 块 ACK/NACK/重传（TCP 载体仅重排，不重传） |
| 协议层 | 目标地址头；inbound `RouteConnectionEx`；outbound `DialContext`；`multiplex` 接线 |
| 测试 | in-process TCP echo；curl/socks e2e；100 并发；半关闭 |

**DoD**：`curl` 经 sing-box（socks-in → openfir-out → openfir-in → direct）访问成功；`go test -race` 通过；无 goroutine 泄漏。

### P2 —— UDP 数据道 + FEC/CC/failover（8–12 天）✅ 已完成 2026-11-30

| 任务 | 说明 |
| :--- | :--- |
| UDP 载体 | AEAD/抗重放/probe/peer 绑定；批量收（可选 GRO） |
| FEC | slice 切片 + 组编码 + 解码恢复（移植） |
| ARQ over UDP | ACK 位图/NACK/重传冷却/快速重传/stall |
| CC/pacing | 移植 `cc.go`；反馈接线；token bucket |
| 降级 | auto 状态机；UDP→TCP 切换 |
| GSO | Linux 批量写（可选，失败自动回退） |
| 测试 | 丢包/延迟/乱序混沌；吞吐对比；长时间稳定性 |

**DoD**：5%/20% 丢包 + 100 ms RTT 下吞吐显著优于纯 TCP 模式；UDP 黑洞时 1 s 内切到 TCP 且连接不断；无数据损坏/重复投递。

### P3 —— UDP 代理 + mux + 多用户 + 文档（5–8 天）✅ 已完成 2026-11-30

| 任务 | 说明 |
| :--- | :--- |
| UDP 代理 | `common/uot` 接线（outbound `uot.Client`；inbound `uot.NewRouter`） |
| multiplex | 标准 `multiplex` 全量支持（连接池/brutal 可选） |
| 多用户 | `users` 完整实现 + `metadata.User` + 日志 |
| 资源上限 | `max_sessions`、`idle_timeout`、缓冲上限、pre-auth 拒绝 |
| 文档 | EN + ZH 页面、index 表格、mkdocs nav、示例配置 |
| 测试 | UDP echo/DNS over proxy；1000 并发短连接；多用户隔离 |

**DoD**：UDP 域名解析/QUIC 流量经代理可用；开启 multiplex 后 N 条连接共享少量会话；文档可照抄配置跑通。

### P4 —— 硬化、性能与发布（5–7 天）✅ 已完成 2026-11-30

| 任务 | 说明 |
| :--- | :--- |
| 模糊测试 | 握手/帧/切片解析 fuzz；畸形输入不 panic |
| 混沌/长稳 | 24h 稳定性；内存曲线；会话泄漏 |
| 性能 | loopback 1 Gbps、200 ms RTT 跨地域；与 hysteria2/tuic 基线对比；pprof |
| 跨平台 | linux/windows/darwin 编译 + 基本运行；android/ios libbox 编译 |
| 安全评审 | 认证/重放/DoS/日志泄露；对照 §4.5 的 W1–W13 |
| 发布 | fork 的 release 构建、变更日志、示例配置 |

**DoD**：CI（lint 6 GOOS + test）绿；release 产物可运行；性能与安全结论落文档。

**总计约 24–37 人天**。若只交付 P1+P2（TCP/UDP 数据道 + 代理，不含 UDP 代理/mux），约 14–22 人天。

---

## 12. 测试与验证策略

| 层次 | 内容 | 工具/位置 |
| :--- | :--- | :--- |
| 单元/KAT | HKDF/HMAC/AEAD 固定向量；hello 编解码 golden bytes；抗重放窗口边界；FEC 编解码随机 1000 例；块重排；窗口；ARQ 计时（fake clock） | `transport/openfir/*_test.go` |
| Fuzz | 握手/控制帧/slice/FEC 头解析；断言不 panic、不越界 | `go test -fuzz` |
| 集成 | in-process box：inbound+outbound+direct，TCP echo、UDP echo、大文件式吞吐、半关闭、连接风暴 | `test/openfir_test.go`（复用 test 模块 `startInstance`/`testSuit` 模式） |
| 混沌 | 进程内 UDP 丢包/重复/乱序/延迟注入（仿 openfir `UDPChaos`）；Linux `tc netem` | 测试辅助包 |
| 兼容/回归 | `go test ./...`、`golangci-lint run`（6 GOOS）、`go vet`、race | CI |
| 性能 | loopback 1 Gbps；100 ms/200 ms RTT；0/1/5/20% 丢包；对比 hysteria2/tuic/纯 TCP；CPU/内存/GC | benchmarks + pprof |
| 安全 | 认证失败/用户枚举/重放/端口扫描/pre-auth 资源耗尽；secret 日志泄露检查 | 手工 + 脚本 |
| 跨平台 | linux amd64/arm64、windows amd64、darwin arm64/amd64、android/ios（`libbox` 编译） | CI/本地 |
| 文档 | EN/ZH 配置示例可跑；`make schema` 生成结果入库 | — |

---

## 13. 风险与缓解

| # | 风险 | 影响 | 缓解 |
| ---: | :--- | :--- | :--- |
| R1 | **范围理解偏差**：其实想要的是"文件传输进 sing-box"（选项 A） | 方案需整体重写 | §2 已列 A/B/C/D；§14-Q1 必须先确认 |
| R2 | 本机无 Go 工具链；模块缓存版本落后于 go.mod（需联网下载） | P0 无法构建/测试 | 先安装 Go 1.26.11 并 `go mod download`；离线则用 vendor（体积大） |
| R3 | sing-box TLS 变体（uTLS/REALITY/ECH/kTLS）下 EKM 不可用或不一致 | 认证失败/无法建立会话 | 强制标准 crypto/tls；配置期拒绝 utls/reality；本 fork 默认已关闭 with_utls |
| R4 | UDP socket 归属：`common/listener` 的通用 UDP 循环面向 NAT 数据报，不适合承载层 | 需改公共代码或绕开 | **已排除（源码验证）**：`listener.New(Network:[TCP])` + `Start()` 负责 TCP accept；`Start` 中再手动 `listener.ListenUDP()`（需要 8 MiB 缓冲则用 `ListenUDPWithConfig`）并自行驱动 `UDPConn()`；`UDPAddr()` 可拿到实际端口用于 ServerHello。naive/masque/vless(QUIC)/hysteria2/tuic 均为同款做法，**不改公共代码** |
| R5 | 单字节流上的 smux 存在队头阻塞（HOL），高并发小请求体验差 | 性能/延迟不达预期 | P1 先用小块（16–32 KiB）+ 低 flush 间隔；P3 评估会话内原生 mux（独立流）；文档说明适用场景 |
| R6 | GSO/GRO 混合尺寸批量失败/驱动差异 | 性能回退或错误 | 仅作可选加速；任何错误永久回退逐包（openfir 同款策略） |
| R7 | 新协议 DoS 面（握手成本、伪造 UDP、控制帧） | 资源耗尽 | 控制帧 ≤64 KiB；pre-auth 会话上限与超时；UDP 仅接受已绑定 peer；`max_sessions` |
| R8 | 许可/上游化 | 合规或后续合并困难 | Apache-2.0 → GPLv3 合规保留署名；代码按上游规范组织；避免改公共包 |
| R9 | 与 openfir 现有用户预期不符（不互通） | 用户困惑 | 文档明确 `openfir/2` 是 sing-box 专用 profile；CLI 互通需要选项 A |
| R10 | 交互延迟：块级 ARQ + 反馈周期 | 网页浏览体感 | P2 调优 ACK/反馈节奏；小流量走高优先级队列；必要时引入 datagram 直通（能力位 bit2 已预留） |

---

## 14. 待确认项（评审请逐条回复）

> **2026-11-30 已确认**：Q1 = B（隧道协议；client↔server 双向隧道数据通信）；Q2 = 不需要与原版 openfir 互通，只需本方案双端互通；Q9 = Go 已安装（go1.27.4，`C:\Program Files\Go\bin\go.exe`，DSH 进程需绝对路径调用）。据此 D1、D3 冻结。

| # | 问题 | 选项/建议 | 影响 |
| ---: | :--- | :--- | :--- |
| Q1 | **范围**：你要的是"把 OpenFIR 传输层做成 sing-box 代理协议（B）"，还是"在 sing-box 里收发 OpenFIR 文件（A）"？ | ✅ **已确认 B**：做成协议，client↔server 双向隧道 | 决定整个方案 |
| Q2 | **是否必须与 openfir v2 CLI wire 互通**？ | ✅ **已确认不互通**，仅本方案双端互通；采用新 `openfir/2` | 决定线协议能否改 |
| Q3 | **多路复用**：接受"P1 用 sing-box 通用 `multiplex`，v1 不做会话内原生 mux"？ | 建议接受；原生 mux 留 P3 以后 | 工作量/性能 |
| Q4 | **落地形态**：fork 内 `protocol/openfir`，还是抽独立 `sing-openfir` 模块准备上游化？ | 建议 fork 内、按上游规范写 | 目录结构 |
| Q5 | **多用户**是否必须？ | 建议 v1 就做 `users`（否则 wire 以后要改） | 认证设计 |
| Q6 | **平台优先级**：仅 linux 服务端 + windows 客户端？还是要 android/ios？ | 影响 GSO/计时器/移动端构建投入 | P4 范围 |
| Q7 | **UDP 代理**（UoT）是否必须在 v1？ | 建议 P3 做；P1 先 TCP | 阶段划分 |
| Q8 | **文件传输**能力将来是否需要（作为独立 service/endpoint）？ | 建议 v1 明确不做 | 架构预留 |
| Q9 | Go 工具链在哪里/是否允许安装？当前 PATH 中没有 `go` | ✅ **已解决**：go1.27.4 已装于 `C:\Program Files\Go\bin` | 能否开始编码 |
| Q10 | 类型字符串用 `openfir` / 展示名 `OpenFIR` 是否可接受？ | 与仓库名一致 | 命名/文档 |

---

## 15. 迭代约定与变更日志

- **文档版本**：本文件遵循 `v0.x` 草案 → `v1.0` 冻结（Q1–Q10 收敛后）。每次评审/决策变更在此追加一行。
- **决策记录**：D1–D13 若变更，在表格中标注"superseded by vX"而不是直接删除，保留历史。
- **研究笔记**（只读调研，不随方案变更）：
  - [singbox-architecture.md](research/singbox-architecture.md) — sing-box 架构、注册机制、16 文件清单、schema/docs 管线、build tags（933 行）
  - [singbox-connection-layer.md](research/singbox-connection-layer.md) — 连接/传输层、listener 双栈、TLS/EKM、mux、UoT、GSO 现实（约 63 KB）
  - [openfir-wire-protocol.md](research/openfir-wire-protocol.md) — OpenFIR 逐字节协议、FEC/CC、安全评审 W1–W13、可移植清单（1068 行）

| 日期 | 版本 | 变更 |
| :--- | :--- | :--- |
| 2026-11-30 | v0.1 | 初稿：范围选项、架构、线协议 v2、文件清单、阶段计划、风险与待确认项 |
| 2026-11-30 | v0.2 | Q1=B、Q2=不互通、Q9=Go 已装 → D1/D3 冻结，进入 P0 实施 |
| 2026-11-30 | v0.3 | P0/P1 完成：协议已注册、TCP 隧道 + multiplex 实测通过；记录半关闭乱序修复与当前限制（新增 §16/§17） |
| 2026-11-30 | v0.4 | P2 完成：UDP 数据道（AEAD/probe/FEC/ARQ/CC/降级）实现并实测；记录 socket 所有权等 4 个修复（§16.6/§16.7） |
| 2026-11-30 | v0.5 | P3 完成：UoT UDP 代理 + multiplex(TCP/UDP) + 多用户实测通过（§16.8）；文档同步中 |
| 2026-11-30 | v0.6 | P4 进行中：跨平台编译验证、合并回归 e2e 通过；idle_timeout 与 udp_peer_binding=control_ip 落地；文档完成（§16.9） |
| 2026-11-30 | v0.7 | P4 完成：test 模块自动化 e2e（3 变体 + goleak）、fuzz（5 目标）、性能基线（61 MiB/s）、跨平台编译；修复 server.Close 泄漏；P0–P4 全部完成（§16.9） |

---

## 16. 实现进度（持续更新）

### 16.1 总览

| 阶段 | 状态 | 完成日期 | 备注 |
| :--- | :--- | :--- | :--- |
| P0 规格+骨架 | ✅ 完成 | 2026-11-30 | `option/openfir.go`、`constant`、`include` 注册、`docs/schema.json` 已含 openfir、`sing-box check` 通过 |
| P1 TCP 会话+代理 | ✅ 完成 | 2026-11-30 | TLS 1.3 + EKM 互认证、多 lane 块字节流、目标地址头、路由、sing-box 原生 multiplex 全部跑通 |
| P2 UDP 数据道 | ✅ 完成 | 2026-11-30 | AEAD/抗重放/probe/FEC/块级 ACK-NACK/CC-pacing/黑洞降级全部实现，单测+真实 e2e 通过 |
| P3 UDP 代理+多用户+文档 | ✅ 完成 | 2026-11-30 | UoT UDP 代理、multiplex（TCP+UDP）、多用户均已验证；文档同步更新 |
| P4 硬化/性能/发布 | ✅ 完成 | 2026-11-30 | 自动化 e2e（test 模块，含 goleak）、fuzz、跨平台编译、性能基线均完成；GSO/会话池等列为后续可选优化 |

### 16.2 已落地文件

| 文件 | 行数（约） | 说明 |
| :--- | ---: | :--- |
| `option/openfir.go` | ~80 | 全部配置结构体（users/transport/fec/pacing/multiplex） |
| `constant/proxy.go` | +2 | `TypeOpenFIR` + 展示名 |
| `include/registry.go` | +3 | inbound/outbound 注册 |
| `transport/openfir/crypto.go` | ~420 | KDF、EKM 证明、X25519、AES-GCM、抗重放、secret 解析 |
| `transport/openfir/handshake.go` | ~290 | ClientHello/ServerHello/lane attach 编解码与校验 |
| `transport/openfir/control.go` | ~240 | 控制帧、消息编解码 |
| `transport/openfir/session.go` | ~730 | 会话状态机、多 lane 块帧、可靠有序字节流、半关闭、deadline、会话管理器 |
| `transport/openfir/session_test.go` | ~330 | 大流量/双向/错误密钥等 9 个测试 |
| `transport/openfir/{fec,cc,netio}/` | ~1300 | 从 OpenFIR 移植（含 FEC/CC 原测试，全部通过） |
| `protocol/openfir/{inbound,outbound,conn,transport}.go` | ~700 | TLS 接线、目标地址头、路由、multiplex、配置校验 |
| `protocol/openfir/transport_test.go` | ~120 | 配置默认值/校验、地址头编解码 |
| `docs/schema.json` | 生成 | `openfir` 已出现在 schema |
| `docs/configuration/{inbound,outbound}/openfir.md` + `.zh.md` | ~250 行/页 | EN+ZH 完整字段文档、示例、Credits（已审核） |
| `docs/configuration/{inbound,outbound}/index.md` + `.zh.md`、`mkdocs.yml` | +6 行 | 索引表格行与导航（inbound Injectable=TCP，已补编译期断言） |

### 16.3 验证证据（本机实测）

| 测试 | 结果 |
| :--- | :--- |
| `go build ./...` | ✅ 通过 |
| `go test ./transport/openfir/... ./protocol/openfir/` | ✅ 全部通过（含 FEC/CC 移植测试） |
| `sing-box check -c dist/e2e/config.json` | ✅ 通过 |
| HTTP GET 小响应经 socks → openfir-out → openfir-in → direct | ✅ `openfir-ok` |
| HTTP GET 1 MiB 下载 | ✅ SHA256 与源文件一致 |
| HTTP POST 1 MiB 上传（回显 hash） | ✅ SHA256 一致 |
| 8 个并发 1 MiB 下载（plain 模式） | ✅ 全部一致 |
| sing-box 原生 `multiplex`（smux, 2 连接/4 lane）下 8 并发 | ✅ 共用会话，全部一致 |
| 错误 secret 握手 | ✅ 双端拒绝（单测） |
| 抗重放 / AEAD 篡改 / hello 编解码 / 重放窗口 | ✅ 单测 |

### 16.4 实现过程中发现并修复的问题

| # | 问题 | 修复 |
| :--- | :--- | :--- |
| 1 | **半关闭与数据跨连接乱序**：`HalfClose` 走控制连接、数据块走 lane，控制消息可能先到 → 接收端提前 EOF 丢最后一块（1 MiB 少 16 KiB，测试复现） | `MsgHalfClose` 携带**最终 streamOffset**；接收端在收齐 `rxNext >= rxEOFAt` 前继续接收块，到齐后才 EOF |
| 2 | data lane 可能在 ServerHello 之前挂接 | 服务端在发送 ServerHello **之前**注册 session |
| 3 | 写方向关闭时 HalfClose 早于最后一个块发出 | 改为由 writer goroutine 在 TX 队列排空后发送 |

### 16.5 当前限制 / P2 待办

1. **UDP 数据道已实现**（P2）：`mode=auto` UDP 优先、TCP 热备；`mode=udp` 仅 UDP 数据（TCP 仍承载控制/降级）；`mode=tcp` 纯 TCP。
2. **UDP 代理已实现**（P3）：outbound `ListenPacket` / `DialContext(UDP)` 走 UoT，multiplex 模式下走 mux packet stream。
3. **无会话池**：每个代理连接 = 新建 1 个 session + `tcp_lanes` 条 TLS 连接；**强烈建议开启 `multiplex`**。P3 计划加入 session 池/预连接（参考 anytls）。
4. **idle timeout 已生效**：Server 侧每 `idle_timeout/4`（≥10s）扫描并关闭空闲会话。
5. **无 flow-control 窗口生效**：`WindowUpdate` 编解码已就绪，接收端暂未限速（当前由 `MaxTxBuffer` 与 TCP 背压间接限流）。
6. **GSO/GRO 未接线**（P2，随 UDP 数据道一起）。
7. **race detector**：本机无 CGO 工具链，`-race` 未跑；CI 需补。

### 16.6 P2 落地记录（2026-11-30）

| 项 | 内容 |
| :--- | :--- |
| 新增文件 | `transport/openfir/udp.go`（UDP 载体：AEAD 数据报、probe、切片/FEC 组、块级 ACK/NACK、pacing/CC 接线、feedback、黑洞降级）；`udp_test.go`、`udp_loss_test.go` |
| 会话改造 | 块载荷按载体路由（`sendBlock` → UDP 或 TCP）；控制消息接入 Ack/Nack/Feedback；UDP socket 所有权（服务端共享、客户端独占）；`SessionConfig` 增加 pacing/FEC/MTU/Logger |
| 协议改造 | inbound `Start` 先绑 UDP（`listener.ListenUDP`）再启 TCP，向 ServerHello 下发实际 UDP 端口；outbound 通过 sing-box dialer 建 UDP 连接并在握手后 probe |
| 降级策略 | 反馈丢包 >35% 或块停滞 `max(4·SRTT,350ms)⟧ → 永久切 TCP，未确认块全部经 TCP 重发（不会卡死） |
| 单测 | UDP 载体建立/768 KiB 单向/双向/7 写 9 读丢包传输/黑洞 failover 全部通过 |
| 真实 e2e | `mode: auto` 下 UDP 端口正常绑定；9 个会话全部 probe 成功（established=9/bound=9/probe_failed=0/degraded=0）；1 MiB 上传/下载/6 并发全部 SHA256 一致 |

### 16.7 P2 期间发现并修复的问题

| # | 问题 | 修复 |
| :--- | :--- | :--- |
| 1 | 服务端所有会话共享一个 UDP socket，但每个会话关闭时把它 Close 了 → 第二个会话起 probe 全部超时 | `udpState.ownsConn`：仅客户端关闭自己的 socket，服务端 socket 由 Server 统一关闭 |
| 2 | sing-box dialer 的 `ListenPacket` 语义与 "connected UDP" 不符，probe 写包无效 | 改为 `DialContext(N.NetworkUDP, remote)` 拿 connected socket，抽象 `carrierConn` 统一客户端/服务端读写 |
| 3 | `logger.Debug("openfir: ", args)` 把 `[]any⟧ 当成单个参数导致格式化 panic；`*net.UDPAddr` 直接传日志同样会 panic | 改为 `append([]any{"openfir: "}, args...)⟧ 展开；地址参数统一 `.String()` |
| 4 | UDP 停滞时仅重传、无降级 → 黑洞场景永久卡住 | `sweepStalled` 触发 `markDegraded`，未确认块改走 TCP |

### 16.8 P3 落地记录（2026-11-30）

| 项 | 内容 |
| :--- | :--- |
| UDP 代理 | outbound 引入 `sing/common/uot.Client`：`ListenPacket` 走 UoT（目标 = `uot.MagicAddress` 哨兵，服务端 uot router 转 `RoutePacketConnectionEx`）；`DialContext(N.NetworkUDP)` 同样支持 |
| 网络能力声明 | outbound `Network()` 改为 `[tcp, udp]`（否则 router 报 "UDP is not supported by outbound"） |
| multiplex 覆盖 UDP | mux 模式下 UDP 走 `mux.ListenPacket`（服务端日志 "inbound multiplex packet connection"） |
| 多用户 | 入站 `users[]` + 每用户 HKDF；未知用户/错误 secret 统一 auth_failed；`metadata.User` 可审计 |
| e2e | SOCKS5 UDP ASSOCIATE（Python 客户端）→ openfir → UoT → UDP echo：32B/1200B/3000B 全对；mux 模式下 64B/1400B 全对；TCP 1 MiB 同步回归通过 |

### 16.9 P4 落地记录（2026-11-30）

| 项 | 结果 |
| :--- | :--- |
| 自动化 e2e | ✅ 新增 `test/openfir_test.go`：`TestOpenFIRSelf`（auto）、`TestOpenFIRSelfMultiplex`（auto + mux）、`TestOpenFIRTCPOnly`（tcp），复用 test 模块 `testSuit/testSuitLargeUDP`（TCP/UDP ping-pong、大流量、4 KiB 大 UDP 报文）；goleak 校验无 goroutine 泄漏 |
| 单测补充 | ✅ 控制消息编解码（BlockRange/Feedback/HalfClose/seq→range）、UDP 头解析、idle timeout 回收（2 s 内关闭空闲会话） |
| Fuzz | ✅ 5 个 fuzz 目标（ClientHello/ServerHello/UDP slice/BlockRanges/Feedback），运行约 250 万次执行无 panic、无崩溃 |
| 性能基线 | ✅ 64 MiB 经 mux+UDP 载体的端到端下载：**61 MiB/s**（本机直连 271 MiB/s，SHA256 一致）；为 P4 基线，后续可用 GSO/批量写优化 |
| 跨平台编译 | ✅ `GOOS=linux`（默认 tags + `-ldflags -checklinkname=0`）、`GOOS=windows`、`GOOS=darwin/arm64` 全部 `go build ./...` 通过 |
| 资源释放 | ✅ goleak 发现并修复：inbound 的 `Start` 未把 `server.Close` 加入 scope → idleLoop goroutine 泄漏；现已在 scope 注册 |
| test 模块 | ✅ `test/go.mod`/`go.sum` 执行 `go mod tidy`（sing/sing-quic/sing-tun 与主模块版本对齐；否则 test 模块无法构建） |
| 后续可选优化 | GSO/GRO 接线（Linux）、会话池/预连接、flow-control 窗口限速、`-race`/CI 矩阵、24 h 长稳、文档中文润色 |

---

## 17. 线协议实现备注（与 §8 的偏差）

| 项 | §8 计划 | 实际实现 | 原因 |
| :--- | :--- | :--- | :--- |
| 数据块头 | 13B streamOffset/payloadLen/flags | 一致 | — |
| TCP 块帧 | 9B blockSeq/enc/wireLen | 一致 | — |
| 半关闭 | 1B dir | **9B：dir + 8B finalStreamOffset** | 修复跨连接乱序（§16.4#1） |
| 用户 secret | hex ≥32 字符 / `pass:` | 一致（Argon2id salt 暂固定，已标 TODO） | — |
| 数据道能力位 | udp/tcp_lanes/fec… | 协商 `tcp_lanes` + `udp`；FEC 参数经配置生效 | — |
| FEC/CC 参数 | 已进配置 | 已在 UDP 载体生效（D/P 自适应、pacing/CC、feedback 20 ms） | — |

---

## 附录 A：术语表

| 术语 | 含义 |
| :--- | :--- |
| 会话 / session | 一次 OpenFIR 握手建立的加密上下文（sid + 密钥 + 载体） |
| 载体 / carrier | 承载块的传输通道：TLS TCP lane 或 UDP AEAD 数据道 |
| 块 / block | 传输层可靠单位，携带 `streamOffset` 与 ≤blockSize 字节 |
| 切片 / slice | 块在 UDP 上的分片（≤1200B 载荷），FEC 组的成员 |
| FEC 组 | 16 个数据分片 + 自适应 parity 分片，Cauchy RS(256) |
| ARQ | 自动重传请求：块 ACK/NACK + 超时/停滞重传 |
| EKM | TLS 1.3 导出的密钥材料（`ExportKeyingMaterial`），用于 channel binding |
| HOL | Head-of-line blocking，队头阻塞 |
| UoT | UDP over TCP，sing-box 的 UDP 代理兜底机制 |

## 附录 B：参考资料

- OpenFIR 仓库：`C:\Users\Administrator\Workspace\Go\openfir`（v2.0.0，Apache-2.0）
- OpenFIR 关键源码：`internal/engine/{wire,client,server,transfer}.go`、`internal/security/security.go`、`internal/fec/fec.go`、`internal/cc/cc.go`、`internal/netio/*`
- sing-box 关键源码：`box.go`、`include/registry.go`、`adapter/{inbound,outbound,handler,lifecycle}.go`、`common/{tls,listener,dialer,mux,uot}/`、`protocol/trojan/*`、`protocol/anytls/*`、`protocol/hysteria2/inbound.go`
- sing-box 上游文档：<https://sing-box.sagernet.org/>

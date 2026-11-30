---
icon: material/new-box
---

!!! question "自 sing-box 1.15.0 起"

OpenFIR 是一种源自 OpenFIR 的隧道协议。用户使用预共享密钥进行认证，密钥通过 TLS 导出密钥
（exporter）绑定到 TLS 1.3 会话，多路复用的字节流会话通过 UDP 载体和/或多条并行的 TLS/TCP 通道传输。

!!! note ""

    同时支持代理 TCP 和 UDP 流量。UDP 会以 UoT（UDP over TCP）的形式在 OpenFIR 会话中传输，
    在启用 `multiplex` 时同样可用。

### 结构

```json
{
  "type": "openfir",
  "tag": "openfir-out",

  "server": "example.com",
  "server_port": 443,
  "name": "default",
  "secret": "8f7e6d5c4b3a29180716253443526170a1b2c3d4e5f60718293a4b5c6d7e8f90",
  "transport": {
    "mode": "auto",
    "tcp_lanes": 4,
    "udp_port": 0,
    "block_size": 65536,
    "udp_mtu": 1200,
    "fec": {
      "enabled": true,
      "data_shards": 16,
      "max_parity": 8
    },
    "pacing": {
      "initial_mbps": 4,
      "max_mbps": 1000
    },
    "udp_peer_binding": "probe"
  },
  "multiplex": {},
  "tls": {},

  ... // 拨号字段
}
```

### 字段

#### server

==必填==

服务器地址。

#### server_port

==必填==

服务器端口。

#### name

握手时发送的用户名。

默认使用 `default`。

必须与入站 `users[].name` 中的某一项匹配，且不能超过 255 字节。

#### secret

==必填==

用户密钥，用于派生用户密钥。支持以下格式：

* 至少 32 个十六进制字符（推荐使用随机生成的 64 字符、256 位密钥）。
* `pass:<passphrase>`：至少 8 个字符的密码短语，使用 Argon2id 拉伸。

必须与对应入站用户的密钥相同。

!!! warning ""

    为兼容 OpenFIR，`pass:` 密钥使用固定的公开盐进行拉伸，因此其强度仅取决于
    密码短语本身。生产环境请使用随机生成的 64 字符密钥。

#### transport

传输配置。

#### transport.mode

传输载体模式，可选值：`auto`、`udp`、`tcp`。

默认使用 `auto`。

* `auto`：以 UDP 载体为主，同时保持 TCP 通道处于热备状态。当丢包率超过 35% 且存在
  待确认块，或某个块超过 4 个 RTT（至少 350 毫秒）未被确认时，会话会自动切换到
  TCP 通道，并通过 TCP 重发所有未确认块。如果服务端未下发 UDP 端口，或 UDP
  可达性探测失败，会话会静默地仅使用 TCP 通道。
* `udp`：优先使用 UDP 载体。客户端行为与 `auto` 相同；服务端使用此模式时，
  如果无法打开 UDP 套接字将启动失败。
* `tcp`：仅使用 TCP 通道。不会执行 UDP 探测。

TCP 通道始终会被建立，因此 UDP 探测失败或 UDP 路径劣化都不会中断会话。

#### transport.tcp_lanes

每个会话并行使用的 TCP 数据通道数量，可选值：`0`–`16`。

默认使用 `4`；`0` 也表示默认值。

这些通道始终会被建立，包括 UDP 载体处于活动状态时，并作为热备使用。

#### transport.udp_port

服务器的 UDP 端口，可选值：`0`–`65535`。

`0` 表示与 `server_port` 相同。

目前不支持独立的 UDP 端口：客户端始终使用服务端在握手中下发的 UDP 端口，
因此请保持为 `0`。

#### transport.block_size

可靠字节流的最大块大小，单位为字节，可选值：`4096`–`262144`。

默认使用 `65536`。

较大的块可减少分帧开销；较小的块可降低延迟。

#### transport.udp_mtu

UDP 载体的 UDP 载荷 MTU，可选值：`1100`–`1400`。

默认使用 `1200`。

大于此值的块会被拆分为多个 UDP 数据报。

仅作用于 UDP 载体。

#### transport.fec

UDP 载体的前向纠错。

会根据测得的丢包率自适应地添加冗余校验分片。

仅作用于 UDP 载体。

#### transport.fec.enabled

启用前向纠错。

默认使用 `true`。

#### transport.fec.data_shards

每个 FEC 组的数据分片数，可选值：`4`–`16`。

默认使用 `16`。

较大的分组可降低校验开销，但会增加恢复延迟。

#### transport.fec.max_parity

每个 FEC 组的最大校验分片数，可选值：`0`–`16`。

默认使用 `8`。

实际校验分片数会根据测得的丢包率自适应调整。

#### transport.pacing

UDP 载体的速率整形与拥塞控制。

发送速率会根据 RTT、排队延迟和丢包反馈自适应调整。

仅作用于 UDP 载体。

#### transport.pacing.initial_mbps

初始速率，单位为 Mbps。

默认使用 `4`。

#### transport.pacing.max_mbps

最大速率，单位为 Mbps。

默认使用 `1000`。

不能小于 `initial_mbps`。

#### transport.udp_peer_binding

UDP 载体绑定客户端地址的方式，可选值：`probe`、`control_ip`。

默认使用 `probe`：从第一个通过认证的数据报中学习对端地址。

`control_ip` 仅接受来自控制连接同一 IP 地址的数据报。

仅作用于 UDP 载体。

#### multiplex

参阅 [多路复用](/zh/configuration/shared/multiplex#出站)。

#### tls

==必填==

TLS 配置，参阅 [TLS](/zh/configuration/shared/tls/#出站)。

必须使用 TLS 1.3：`min_version` 默认为且只能是 `1.3`，`max_version` 只能为空或 `1.3`。

`alpn` 默认使用 `openfir/2`；如果设置了 `alpn`，必须包含 `openfir/2`。

!!! note ""

    不支持 uTLS 和 REALITY，因为认证绑定在真实 TLS 栈的导出密钥上。

### 示例

```json
{
  "type": "openfir",
  "tag": "openfir-out",
  "server": "example.com",
  "server_port": 443,
  "name": "sekai",
  "secret": "8f7e6d5c4b3a29180716253443526170a1b2c3d4e5f60718293a4b5c6d7e8f90",
  "tls": {
    "enabled": true,
    "server_name": "example.com",
    "alpn": ["openfir/2"]
  }
}
```

### 拨号字段

参阅 [拨号字段](/zh/configuration/shared/dial/)。

### 致谢

OpenFIR 线协议设计源自 OpenFIR v2.0.0（Apache-2.0）。

sing-box 使用 `openfir/2` 配置，其线格式与 OpenFIR CLI 并不兼容。

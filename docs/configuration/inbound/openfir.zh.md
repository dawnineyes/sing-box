---
icon: material/new-box
---

!!! question "自 sing-box 1.15.0 起"

OpenFIR 是一种源自 OpenFIR 的隧道协议。用户使用预共享密钥进行认证，密钥通过 TLS 导出密钥
（exporter）绑定到 TLS 1.3 会话，多路复用的字节流会话通过 UDP 载体和/或多条并行的 TLS/TCP 通道传输。

!!! note ""

    同时支持 TCP 和 UDP 目标地址。UDP 目标地址会以 UoT（UDP over TCP）的形式在 OpenFIR 会话中代理。

### 结构

```json
{
  "type": "openfir",
  "tag": "openfir-in",

  ... // 监听字段

  "users": [
    {
      "name": "sekai",
      "secret": "8f7e6d5c4b3a29180716253443526170a1b2c3d4e5f60718293a4b5c6d7e8f90"
    }
  ],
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
  "max_sessions": 256,
  "idle_timeout": "5m",
  "multiplex": {},
  "tls": {}
}
```

### 监听字段

参阅 [监听字段](/zh/configuration/shared/listen/)。

### 字段

#### users

==必填==

OpenFIR 用户。至少需要一个用户，且用户名不能重复。

#### users[].name

==必填==

握手时客户端发送的用户名。

不能为空，不能超过 255 字节，且不能重复。

#### users[].secret

==必填==

用户密钥，用于派生用户密钥。支持以下格式：

* 至少 32 个十六进制字符（推荐使用随机生成的 64 字符、256 位密钥）。
* `pass:<passphrase>`：至少 8 个字符的密码短语，使用 Argon2id 拉伸。

客户端必须使用相同的密钥。

!!! warning ""

    为兼容 OpenFIR，`pass:` 密钥使用固定的公开盐进行拉伸，因此其强度仅取决于
    密码短语本身。生产环境请使用随机生成的 64 字符密钥。

#### max_sessions

并发会话上限。

默认使用 `256`。超过上限的连接会在认证前被拒绝。

#### idle_timeout

会话空闲超时。

默认使用 `5m`。

#### transport

传输配置。

#### transport.mode

传输载体模式，可选值：`auto`、`udp`、`tcp`。

默认使用 `auto`。

* `auto`：以 UDP 载体为主，同时保持 TCP 通道处于热备状态。当丢包率超过 35% 且存在
  待确认块，或某个块超过 4 个 RTT（至少 350 毫秒）未被确认时，会话会自动切换到
  TCP 通道，并通过 TCP 重发所有未确认块。
* `udp`：优先使用 UDP 载体。TCP 通道仍用于控制连接并作为回退；在此模式下，
  服务端无法打开 UDP 套接字时将启动失败。
* `tcp`：仅使用 TCP 通道。不会打开 UDP 套接字，也不会执行 UDP 探测。

客户端始终会保持 TCP 通道已建立，因此 UDP 探测失败或 UDP 路径劣化都不会中断会话。

#### transport.tcp_lanes

每个会话并行使用的 TCP 数据通道数量，可选值：`0`–`16`。

默认使用 `4`；`0` 也表示默认值。

这些通道始终会被建立，包括 UDP 载体处于活动状态时，并作为热备使用。

#### transport.udp_port

载体的 UDP 端口，可选值：`0`–`65535`。

`0` 表示使用入站的 `listen_port`。

目前不支持独立的 UDP 端口：其他值会导致配置错误。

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

参阅 [多路复用](/zh/configuration/shared/multiplex#入站)。

#### tls

==必填==

TLS 配置，参阅 [TLS](/zh/configuration/shared/tls/#入站)。

必须使用 TLS 1.3：`min_version` 默认为且只能是 `1.3`，`max_version` 只能为空或 `1.3`。

`alpn` 默认使用 `openfir/2`；如果设置了 `alpn`，必须包含 `openfir/2`。

!!! note ""

    不支持 REALITY，因为认证绑定在真实 TLS 栈的导出密钥上。

### 示例

```json
{
  "type": "openfir",
  "tag": "openfir-in",
  "listen": "::",
  "listen_port": 443,
  "users": [
    {
      "name": "sekai",
      "secret": "8f7e6d5c4b3a29180716253443526170a1b2c3d4e5f60718293a4b5c6d7e8f90"
    }
  ],
  "tls": {
    "enabled": true,
    "alpn": ["openfir/2"],
    "certificate_path": "/path/to/certificate.crt",
    "key_path": "/path/to/private.key"
  }
}
```

### 致谢

OpenFIR 线协议设计源自 OpenFIR v2.0.0（Apache-2.0）。

sing-box 使用 `openfir/2` 配置，其线格式与 OpenFIR CLI 并不兼容。

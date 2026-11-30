---
icon: material/new-box
---

!!! question "Since sing-box 1.15.0"

OpenFIR is an OpenFIR-derived tunnel protocol. Users are authenticated with a pre-shared
secret bound to the TLS 1.3 session through the TLS exporter, and multiplexed byte-stream
sessions are carried over the UDP carrier and/or multiple parallel TLS/TCP lanes.

!!! note ""

    Both TCP and UDP destinations are supported. UDP destinations are proxied as UoT
    (UDP over TCP) inside the OpenFIR session.

### Structure

```json
{
  "type": "openfir",
  "tag": "openfir-in",

  ... // Listen Fields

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

### Listen Fields

See [Listen Fields](/configuration/shared/listen/) for details.

### Fields

#### users

==Required==

OpenFIR users. At least one user is required, and user names must be unique.

#### users[].name

==Required==

The user name, sent by the client in the handshake.

Must not be empty, must not exceed 255 bytes, and must be unique.

#### users[].secret

==Required==

The user secret, used to derive the user key. Accepted formats:

* At least 32 hexadecimal characters (a random 64-character, 256-bit secret is recommended).
* `pass:<passphrase>`: a passphrase of at least 8 characters, stretched with Argon2id.

The client must use the same secret.

!!! warning ""

    `pass:` secrets are stretched with a fixed, public salt for OpenFIR compatibility,
    so their strength is limited to the passphrase itself.
    Use a randomly generated 64-character secret in production.

#### max_sessions

Maximum number of concurrent sessions.

`256` is used by default. Connections above the limit are rejected before authentication.

#### idle_timeout

Idle session timeout.

`5m` is used by default.

#### transport

Transport configuration.

#### transport.mode

Transport carrier mode, one of `auto` `udp` `tcp`.

`auto` is used by default.

* `auto`: the UDP carrier is the primary carrier, while the TCP lanes are kept
  established as a hot standby. When the measured loss exceeds 35% while blocks are
  pending, or a block stays unacknowledged for more than 4 RTTs (at least 350 ms),
  the session automatically fails over to the TCP lanes and re-sends every
  unacknowledged block over TCP.
* `udp`: prefer the UDP carrier. TCP lanes are still used for the control connection
  and as a fallback; the server fails to start when its UDP socket cannot be opened.
* `tcp`: use the TCP lanes only. No UDP socket is opened and no UDP probe is performed.

The client always keeps the TCP lanes established, so a failed UDP probe or a degraded
UDP path cannot break a session.

#### transport.tcp_lanes

Number of parallel TCP data lanes opened per session, `0`–`16`.

`4` is used by default; `0` also selects the default.

The lanes are always established, including while the UDP carrier is active, and serve
as a hot standby.

#### transport.udp_port

UDP port of the carrier, `0`–`65535`.

`0` uses the inbound `listen_port`.

A separate UDP port is not supported yet: any other value is rejected with a
configuration error.

#### transport.block_size

Maximum block size of the reliable byte stream, in bytes, `4096`–`262144`.

`65536` is used by default.

Larger blocks reduce framing overhead; smaller blocks reduce latency.

#### transport.udp_mtu

UDP payload MTU of the UDP carrier, `1100`–`1400`.

`1200` is used by default.

Blocks larger than this value are split into multiple UDP datagrams.

Only applies to the UDP carrier.

#### transport.fec

Forward error correction of the UDP carrier.

Redundant parity shards are added adaptively based on the measured loss.

Only applies to the UDP carrier.

#### transport.fec.enabled

Enable forward error correction.

`true` is used by default.

#### transport.fec.data_shards

Number of data shards per FEC group, `4`–`16`.

`16` is used by default.

Larger groups reduce the parity overhead at the cost of recovery latency.

#### transport.fec.max_parity

Maximum number of parity shards per FEC group, `0`–`16`.

`8` is used by default.

The actual parity count adapts to the measured loss.

#### transport.pacing

Pacing and congestion control of the UDP carrier.

The sending rate adapts to RTT, queueing delay and loss feedback.

Only applies to the UDP carrier.

#### transport.pacing.initial_mbps

Initial pacing rate, in Mbps.

`4` is used by default.

#### transport.pacing.max_mbps

Maximum pacing rate, in Mbps.

`1000` is used by default.

Must not be less than `initial_mbps`.

#### transport.udp_peer_binding

How the UDP carrier binds the client address, one of `probe` `control_ip`.

`probe` is used by default: the peer address is learned from the first authenticated
datagram.

`control_ip` accepts datagrams only from the IP address of the control connection.

Only applies to the UDP carrier.

#### multiplex

See [Multiplex](/configuration/shared/multiplex#inbound) for details.

#### tls

==Required==

TLS configuration, see [TLS](/configuration/shared/tls/#inbound).

TLS 1.3 is required: `min_version` defaults to and is forced to `1.3`, and `max_version`
must be empty or `1.3`.

`openfir/2` is used by default for `alpn` and must be included when `alpn` is set.

!!! note ""

    REALITY is not supported, because authentication is bound to the TLS exporter of the
    real TLS stack.

### Example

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

### Credits

The OpenFIR wire protocol design is derived from OpenFIR v2.0.0 (Apache-2.0).

sing-box uses the `openfir/2` profile and is not wire-compatible with the OpenFIR CLI.

# OpenFIR wire protocol (openfir/1) - reverse-engineering report

Status: research deliverable for the sing-box OpenFIR integration effort (parallel research task 3 of 3).

- Upstream snapshot studied read-only: C:\Users\Administrator\Workspace\Go\openfir (module github.com/openfir/openfir, go 1.26.0, Apache-2.0, core engine ~5.9k LOC, deps only golang.org/x/crypto v0.59.0 and golang.org/x/sys v0.50.0).
- Method: full read of internal/engine/{wire,client,server,transfer,progress}.go, internal/security/security.go, internal/fec/fec.go, internal/cc/cc.go, internal/compress/compress.go, internal/cdc/cdc.go, internal/storage/storage.go, internal/netio/udp_{linux,windows,other}.go, cmd/openfir/main.go, include/openfir.h, plus README.md, RELEASE_NOTES_v2.0.0.md, tests and CI.
- All paths below are relative to the openfir repo root unless stated otherwise. Line numbers are from the checked-out files as read.
- Confidence notation: [V] verified directly in code; [V?] verified in code but behaviour depends on Go standard library / kernel semantics not exercised here; [?] inference or not verifiable without running the code.

---

## 0. TL;DR for the sing-box integration

1. **OpenFIR is a file/directory transfer application protocol, not a proxy/VPN protocol.** There is no destination address, no stream ID, no connection multiplexing. One session == one transfer (one file, or one whole directory tree flattened into one virtual byte stream). See section 7. [V]
2. **There is no protocol version negotiation and no feature/capability exchange.** The only version marker is TLS ALPN openfir/1; every handshake and frame is a fixed-size, fixed-order big-endian struct. The only capability on the wire is the 2-byte UDP port (0 = UDP unavailable) in the server hello. See section 2. [V]
3. **Reusable transport primitives** (all pure Go, no CGO): TLS 1.3 exporter-bound PSK authentication (HMAC-SHA256 over RFC 5705 / RFC 8446 exported keying material), X25519 + HKDF per-session directional AES-256-GCM UDP with a 17-byte AAD header and a 16,384-packet replay window, Cauchy GF(2^8) Reed-Solomon FEC, a delay-gradient + delivery-rate pacer, Linux GSO/GRO batching, and entropy-gated DEFLATE. See section 8. [V]
4. **Application-specific logic** that must NOT be lifted unchanged into a proxy transport: Rabin CDC chunking, CAS/dedup and crash-resume journal, the Merkle-Fin final verification, TransferReq/TransferMeta, the directory extent encoding, per-block ACK/NACK, zero-block optimisation, staging files. See sections 6-8. [V]
5. **The UDP data plane is a block-oriented loss-recovery lane, not a stream lane.** Its header addresses a compressed CDC block and a slice inside that block, not a stream. A sing-box adaptation needs a new framing layer (stream IDs, open/close, flow control, keepalive) on top of the crypto/replay/FEC/CC primitives. See 4.11 and 8.3. [V]
6. **Two protocol-level throughput limits make it unsuitable as-is for interactive proxy traffic**: (a) one stop-and-wait TLS round trip per 32-block batch for CAS negotiation (MsgCASQuery then wait MsgCASReply, 32 blocks ~1.5 MB at default 48 KB chunks), so throughput is roughly capped at 1.5 MB / RTT; (b) reliability is whole-block/slice level with a 12 ms NACK grace and a 30 ms feedback cadence, so per-packet latency and head-of-line cost are high. See 4.10, 8.3, 10.4. [V] + arithmetic
7. **No client certificates.** Server presents either an operator CA cert or an auto-generated ephemeral ECDSA P-256 self-signed cert; client auth is a PSK proof bound to the TLS session, not mTLS. See 3.1/3.3. [V]

### 0.1 Protocol at a glance

| Layer | Mechanism | Where |
| :--- | :--- | :--- |
| Control transport | TLS 1.3 over TCP, ALPN openfir/1, one control connection per session | internal/security/security.go:34,116-148; internal/engine/server.go:145 |
| Control framing | [1B type][4B BE length][body], max body 4 MiB | internal/engine/wire.go:74-108 |
| Data transport A | K parallel TLS 1.3 TCP connections (data lanes), each [1B kind=0x02] attach then [4B blockIdx][1B encoding][4B BE len][payload] blocks | internal/engine/wire.go:116-151; internal/engine/client.go:180-215 |
| Data transport B | UDP datagrams [17B cleartext AAD header][AES-256-GCM ciphertext][16B tag], payload = 7B FEC header + 17B slice header + <=1200B data | internal/security/security.go:36-44,380-426; internal/engine/wire.go:367-394; internal/fec/fec.go:353-362 |
| Bulk reliability | Per-block commit ACK, per-block NACK, per-slice NACK list; final BLAKE2b-256 binary Merkle root check | internal/engine/transfer.go:1045-1106,1230-1306,1392-1519 |
| FEC | Systematic Cauchy Reed-Solomon over GF(2^8) poly 0x11D, default D=16, adaptive P in [0,16] | internal/fec/fec.go |
| Congestion control | Delivery-rate + normalised Kalman one-way-delay-gradient + token-bucket pacing, 30 ms feedback | internal/cc/cc.go; internal/engine/transfer.go:387-611,1230-1306 |
| Application | Rabin CDC chunking, CAS/dedup, crash resume, zero/deflate encoding, directory extent, Merkle, staging | sections 6-7 |
| Auth | PSK (raw hex or pass: Argon2id) + HMAC over TLS exported keying material + ephemeral X25519 for UDP keys | internal/security/security.go |
| Version | openfir/1 only, no negotiation | internal/security/security.go:34 |

---

## 1. Source map and layer boundaries

### 1.1 Core packages (line counts from the checked-out files)

| Package / file | Lines | Role | Transport-generic? |
| :--- | ---: | :--- | :--- |
| internal/security/security.go | 426 | TLS configs, secret parsing, HKDF, channel-binding proof, UDP AEAD cipher + replay window, X25519 | mostly generic |
| internal/engine/wire.go | 467 | transport modes, connection kinds, message type bytes, control/TCP/UDP codecs, chaos simulator | mixed |
| internal/engine/client.go | 418 | client session establishment (TLS, X25519, TCP lanes, UDP probe), Push/Pull entry points | app + session glue |
| internal/engine/server.go | 508 | single-port TLS+UDP listener, accept, auth, session registry, Push/Pull dispatch | app + session glue |
| internal/engine/transfer.go | 1520 | symmetric sender and receiver engines, hybrid scheduler, retransmission, ACK/feedback, Merkle fin | app |
| internal/engine/progress.go | 77 | UI telemetry snapshot struct | app |
| internal/fec/fec.go | 568 | GF(2^8), Cauchy RS encoder/decoder, adaptive parity controller | generic |
| internal/cc/cc.go | 419 | OWD-gradient Kalman tracker, congestion controller, token-bucket pacer | generic |
| internal/compress/compress.go | 108 | zero/deflate/raw per-block encoding | generic-ish |
| internal/cdc/cdc.go | 531 | Rabin CDC chunker, BLAKE2b, Merkle tree, FD LRU, CAS store | app (Merkle/hash generic) |
| internal/storage/storage.go | 580 | directory extent, safe extraction, resumable staging, .openfir-state | app |
| internal/netio/udp_linux.go | 169 | GSO batch writer, GRO reader, socket tuning, SO_REUSEPORT | generic (Linux) |
| internal/netio/udp_windows.go | 73 | Windows fallbacks + timer resolution | generic (Windows) |
| internal/netio/udp_other.go | 57 | fallbacks for all other OSes | generic (other) |
| cmd/openfir/main.go | 294 | CLI flags, server/push/pull/keygen/selftest | app |
| cmd/openfir-cabi/main.go | 458 | C ABI (libopenfir_core), JSON config, event JSON; the only CGO file | app |
| include/openfir.h | 86 | C ABI header + JSON config schema | app |

### 1.2 Topology

~~~
                   TCP :9900 (or :443)                    UDP :9900 (same port if bindable)
  client                                                    server
  +-- TLS 1.3 conn, kind=0x01 (control) ---------------->  handleControlSession
  |     hello 81B  /  srvHello 87B                          + session registry sid -> serverSession
  |     CtrlChannel(1B type + 4B len)                       + UDP cipher (X25519/HKDF)
  |        MsgTransferReq / MsgCASQuery / MsgZeroBlock /     + TCP lane list
  |        MsgFin   (sender side)                            + udpRxCh(4096)
  |        MsgTransferMeta / MsgCASReply / MsgBlockAck /
  |        MsgBlockNack / MsgUDPFeedback / MsgFinAck
  |
  +-- TLS 1.3 conn #2..K+1, kind=0x02 (data lane) ------>  attach to sid, 1B ACK
  |     [4B blockIdx][1B encoding][4B len][block payload]
  |
  +-- UDP datagrams (probe/data/parity) ---------------->  single read loop -> per-session AEAD -> FEC -> commit
~~~

Note: the UDP port is advertised inside the TLS server hello; it is normally the same numeric port as TCP (server binds with SO_REUSEPORT on Linux), but falls back to an ephemeral UDP port (or 0 = disabled) when binding the same port fails (internal/engine/server.go:151-165).

---

## 2. Versioning, ALPN, negotiation, capability exchange

**Answers up front:**

| Question | Answer | Evidence |
| :--- | :--- | :--- |
| Is there a protocol version field in any handshake or frame? | **No.** None of the handshake structs or control messages contain a version. | internal/engine/client.go:141-165, internal/engine/server.go:309-369, internal/engine/wire.go:157-394 [V] |
| How is a version selected? | Not selected. The only marker is the TLS ALPN protocol string openfir/1. A peer offering a different ALPN is rejected by TLS (Go sends no_application_protocol when both sides offer protocols and none match); the application code itself never inspects NegotiatedProtocol. | internal/security/security.go:34,130-134,141-148; server does not read cs.NegotiatedProtocol anywhere [V] |
| Is ALPN enforced by the application? | **Not explicitly.** If a client omits ALPN, Go TLS completes the handshake with empty negotiated protocol, and the OpenFIR handshake still proceeds. Enforcement is only whatever crypto/tls does when both sides advertise ALPN. | internal/engine/server.go:252-302 has no ALPN check [V?] (Go TLS behaviour, not executed here) |
| Is there feature/capability negotiation? | **No.** Client unilaterally chooses transport mode, TCP lane count, FEC max parity and pacing. The only server-to-client capability is the 2-byte UDP port (0 means no UDP lane). No FEC parameter exchange is needed because each FEC frame carries D and P. | internal/engine/server.go:359-366; internal/engine/client.go:165,218; internal/fec/fec.go:353-362 [V] |
| Extension mechanism / TLV / varint? | **None.** Every field is fixed width and big-endian; all variable parts are 1-byte/2-byte length-prefixed. There are zero varints on the wire. | grep of wire.go / security.go: only binary.BigEndian [V] |
| Wire compatibility claim | README/release notes claim openfir/1 is 100% wire-compatible between v1.0.0 and v2.0.0, consistent with "the protocol never changed". Version string v1 appears only in crypto domain-separation labels. | README.md:181, RELEASE_NOTES_v2.0.0.md:15; labels at security.go:183,188,324-327 [V] |

The practical consequence for sing-box: any new capability (mux, stream open, keepalive, rekey, address types) is a **breaking wire change**, and there is no in-band way to signal it. A sing-box implementation would either keep the file-transfer protocol byte-compatible or introduce a new ALPN (for example openfir/2) and a version field of its own in the new framing layer.

---

## 3. TLS 1.3 control channel

### 3.1 TLS configuration (server and client)

| Item | Server | Client | Evidence |
| :--- | :--- | :--- | :--- |
| Min version | TLS 1.3 (tls.VersionTLS13) | TLS 1.3 | security.go:131, security.go:143 [V] |
| Max version | unset (Go default = 1.3) | unset | security.go:130-134,142-147 [V] |
| ALPN | openfir/1 | openfir/1 | security.go:132,144 [V] |
| Transport | TCP (tls.Listen) | TCP (net.Dialer timeout 8 s) | server.go:145,116; client.go:116-125 [V] |
| Certificate (server) | operator PEM pair via -tls-cert/-tls-key, else ephemeral self-signed ECDSA P-256 generated at process start: CN openfir-node, DNS localhost,openfir-node, NotBefore now-5min, NotAfter now+365d, KeyUsage digitalSignature, EKU serverAuth | n/a | security.go:116-135,150-177 [V] |
| Client certificate | **none requested** (ClientAuth unset) | **none presented** | security.go:130-134,141-147 [V] |
| Server verification (client) | n/a | InsecureSkipVerify: !verifyCA. Default verify-ca=false means **no PKI validation at all**; security then rests on the PSK channel-binding proof | security.go:146; cmd/openfir/main.go:31 [V] |
| SNI | n/a | -sni, default = host part of -server | client.go:109-112; cmd/openfir/main.go:30 [V] |
| Session tickets / 0-RTT | Go defaults (tickets enabled, ephemeral in-process keys); 0-RTT not used by Go server by default | no client session cache configured, so no resumption | security.go:130-134, client.go:113 [V?] |
| Curves / cipher suites | Go defaults (X25519, P-256, P-384; TLS 1.3 suites) | same | [V?] |
| Deadline | 10 s on TLS handshake + OpenFIR hello only (cleared after srvHello write) | dial 8 s, handshake bounded by dial ctx | server.go:258,370; client.go:116-125 [V] |

### 3.2 Handshake byte layouts (control connection)

No length prefixes, no version, no padding. All multi-byte integers big-endian (binary.BigEndian).

**Client to server hello (81 bytes total):**

| Offset | Size | Field | Notes |
| ---: | ---: | :--- | :--- |
| 0 | 1 | connection kind = 0x01 | consumed by server handleTLSConn |
| 1 | 16 | client nonce | CSPRNG, used only for the client proof |
| 17 | 32 | client X25519 public key | ephemeral, per session |
| 49 | 32 | client HMAC proof | HMAC-SHA256(MasterKey, "OpenFIR-v1-Auth-client" + EKM + clientNonce) |

Code: internal/engine/client.go:128-149:

~~~
cliPriv, cliPub, err := security.GenerateX25519()
var cliNonce [16]byte
io.ReadFull(rand.Reader, cliNonce[:])
cliProof, err := security.ComputeChannelAuthProof(cs, c.cfg.MasterKey, "client", cliNonce[:])
var hello [81]byte
hello[0] = ConnKindControl
copy(hello[1:17], cliNonce[:])
copy(hello[17:49], cliPub)
copy(hello[49:81], cliProof[:])
tc.Write(hello[:])
~~~

**Server to client hello (87 bytes total):**

| Offset | Size | Field | Notes |
| ---: | ---: | :--- | :--- |
| 0 | 1 | status byte: 0x01 = OK; any other value / EOF = auth failure | server.go:314,321,327,334 writes 0x00 on failure then closes |
| 1 | 4 | session ID (uint32, big-endian) | random non-zero, unique among live sessions |
| 5 | 16 | server nonce | CSPRNG |
| 21 | 32 | server X25519 public key | ephemeral, per session |
| 53 | 32 | server HMAC proof | HMAC-SHA256(MasterKey, "OpenFIR-v1-Auth-server" + EKM + serverNonce) |
| 85 | 2 | UDP port (uint16, big-endian) | 0 = no UDP lane; else advertised UDP port |

Code: internal/engine/server.go:359-369; parsing: internal/engine/client.go:151-171.

Note a small client-side bug: on failure the server writes a single 0x00 byte and closes, while the client tries to io.ReadFull 87 bytes, so the client usually reports "read server auth response: ...EOF" rather than security.ErrAuthFailed. The wrong-key test only asserts a non-nil error (engine_test.go:453-481). [V]

**TCP data-lane attach (53 bytes total on a fresh TLS connection):**

| Offset | Size | Field |
| ---: | ---: | :--- |
| 0 | 1 | connection kind = 0x02 (consumed by server) |
| 1 | 4 | session ID (must be a live session) |
| 5 | 16 | lane nonce |
| 21 | 32 | lane HMAC proof, role "data-lane" |

Server reads the 1-byte kind in handleTLSConn and then a 52-byte tail: [4B sid][16B nonce][32B proof] (server.go:272-294). On success the server writes a single byte 0x01 (lane ready ACK), which the client requires (client.go:199-213). The proof binds only the TLS connection + PSK + nonce, **not the session ID** (see 10.4).

### 3.3 Channel-bound authentication proof

internal/security/security.go:182-206:

~~~
ekm, err := cs.ExportKeyingMaterial("EXPORTER-OpenFIR-v1-ChannelBind", nil, 32)
mac := hmac.New(sha256.New, masterKey[:])
mac.Write([]byte("OpenFIR-v1-Auth-"))
mac.Write([]byte(role))
mac.Write(ekm)
mac.Write(nonce)
~~~

- Exporter label: EXPORTER-OpenFIR-v1-ChannelBind, no context (nil), 32 bytes. [V]
- Roles are the strings client, server, data-lane. [V]
- Comparison uses crypto/subtle.ConstantTimeCompare. [V]
- The proof is computed against the live tls.ConnectionState (TLS 1.3 exported keying material, RFC 8446 section 7.5; the code comments call it RFC 5705, which is the TLS 1.2 API name). This binds the shared secret to the specific TLS 1.3 handshake, so a MITM that terminates TLS cannot replay a proof from another session. [V]
- The nonce adds freshness within the same TLS connection (relevant mainly for the data-lane roles, but each lane has its own TLS connection anyway). [V]
- Not covered by the HMAC: session ID, peer public keys, transport mode, lane count, transfer parameters. Confidentiality/integrity of those relies on the surrounding TLS channel. [V]

### 3.4 Session ID

- Type uint32; generated by the **server** with crypto/rand, rejected if 0 or already present in the live session map (server.go:224-233). [V]
- Sent in cleartext in the server hello (inside TLS) and in every UDP header (cleartext, but covered by the AEAD AAD). [V]
- Used for: UDP demux on the server (server.go:465-474), data-lane attach (server.go:280-291), and as HKDF salt for the UDP keys (security.go:321-323). [V]
- The client never chooses or proposes a session ID. [V]

### 3.5 UDP key schedule (X25519 + HKDF-SHA256)

From internal/security/security.go:307-361:

~~~
ikm  = MasterKey[32] || X25519_shared_secret[32]
salt = uint32_big_endian(sessionID)[4]
c2sKey  = HKDF-SHA256(ikm, salt, "OpenFIR-v1-UDP-C2S-Key")   // 32 bytes
s2cKey  = HKDF-SHA256(ikm, salt, "OpenFIR-v1-UDP-S2C-Key")
c2sSalt = HKDF-SHA256(ikm, salt, "OpenFIR-v1-UDP-C2S-Salt")  // only first 4 bytes used
s2cSalt = HKDF-SHA256(ikm, salt, "OpenFIR-v1-UDP-S2C-Salt")
client: tx=c2s, rx=s2c ; server: tx=s2c, rx=c2s
~~~

HKDFSHA256 is a hand-written RFC 5869 extract-then-expand with L=32 (single expand block): security.go:92-106. [V]

- Cipher: AES-256-GCM via crypto/aes + cipher.NewGCM (12-byte nonce, 16-byte tag). [V]
- The ephemeral X25519 key pair is generated per session on both sides (security.go:298-304), so UDP keys have per-session forward secrecy with respect to the long-term MasterKey. [V]
- X25519 shared secret comes from crypto/ecdh, which rejects the all-zero shared secret (low-order point protection). [V?] (Go stdlib behaviour)

Nonce construction (security.go:395-397,414-416):

~~~
nonce[0:4]  = direction salt (first 4 bytes of the HKDF output above)
nonce[4:12] = uint64_big_endian(seq)
~~~

Because the key itself is unique per session (X25519 is fresh), the 32-bit truncated salt is not a nonce-reuse hazard in practice. [V] + reasoning

### 3.6 Control channel framing

internal/engine/wire.go:65-110:

| Field | Size | Encoding |
| :--- | ---: | :--- |
| message type | 1 | raw byte, see 3.7 |
| body length | 4 | uint32 big-endian |
| body | 0..4,194,304 | raw bytes |

- Max body on receive: MaxCtrlMsgBytes = 4*1024*1024 (wire.go:57); a larger length aborts the channel (wire.go:96-99). [V]
- **Send side does not enforce the cap** (wire.go:74-89 writes whatever it is given); a peer can therefore send a length that the receiver rejects. [V]
- Writes are serialised by a mutex, so concurrent goroutines may call Send. Reads are single-reader (one demux goroutine per side). [V]

### 3.7 Control message catalogue

All integers big-endian; no varints; all messages fit the 4 MiB body cap. MaxBlockWireBytes = 2 MiB applies to TCP block frames, not control bodies (wire.go:58).

| Type | Name | Direction | Body size |
| ---: | :--- | :--- | :--- |
| 0x10 | MsgTransferReq | client -> server | 12 + len(name) |
| 0x11 | MsgTransferMeta | server -> client | 12 + len(errMsg) |
| 0x12 | MsgCASQuery | sender -> receiver | 6 + 48*n |
| 0x13 | MsgCASReply | receiver -> sender | 6 + n |
| 0x14 | MsgZeroBlock | sender -> receiver | 4 (no payload bytes) |
| 0x15 | MsgBlockAck | receiver -> sender | 2 + 4*n |
| 0x16 | MsgBlockNack | receiver -> sender | 4 |
| 0x17 | MsgUDPFeedback | receiver -> sender | 40 + 4*nDone + 6*nMiss, nMiss <= 256 |
| 0x18 | MsgFin | sender -> receiver | 36 |
| 0x19 | MsgFinAck | receiver -> sender | 7 + len(errMsg) |
| 0x1A | MsgAbort | either direction | arbitrary UTF-8 error text |

Message type byte definitions: wire.go:35-46. Codecs: wire.go:157-394. Decoders are called from client.go, server.go, transfer.go. [V]

#### 0x10 MsgTransferReq (wire.go:157-191)

| Offset | Size | Field |
| ---: | ---: | :--- |
| 0 | 1 | mode: 0x01 = Push (client -> server upload), 0x02 = Pull (server -> client download) |
| 1 | 1 | isDir flag (0/1) |
| 2 | 8 | totalSize uint64 (interpreted as int64) |
| 10 | 2 | name length uint16 (bytes) |
| 12 | var | name (must be <= 65535 bytes; ValidateSafeName later reduces it to a base name) |

For Pull, totalSize is 0 and isDir false as sent by the client; the server fills them in MsgTransferMeta. [V]

#### 0x11 MsgTransferMeta (wire.go:193-229)

| Offset | Size | Field |
| ---: | ---: | :--- |
| 0 | 1 | OK flag |
| 1 | 1 | isDir flag |
| 2 | 8 | totalSize uint64 |
| 10 | 2 | errMsg length uint16 |
| 12 | var | errMsg |

Used both for accept (OK=1) and for rejection (OK=0 plus message), e.g. unknown mode, unsafe name, size limit exceeded, source not found (server.go:381-388,392-395,423,455). [V]

#### 0x12 MsgCASQuery (wire.go:231-267)

| Offset | Size | Field |
| ---: | ---: | :--- |
| 0 | 4 | batchID uint32 (sender-incremented, starts at 1) |
| 4 | 2 | count uint16 |
| 6 | 48*count | records |

Record (48 bytes): [4B index][8B offset][4B length][32B BLAKE2b-256 of the raw block].

Batch size is fixed at 32 blocks by the sender (transfer.go:746,774). This message is a **stop-and-wait** exchange: the sender blocks on MsgCASReply before dispatching the batch (transfer.go:794-810). [V]

#### 0x13 MsgCASReply (wire.go:269-290)

| Offset | Size | Field |
| ---: | ---: | :--- |
| 0 | 4 | batchID (echo) |
| 4 | 2 | count uint16 (= number of queried blocks) |
| 6 | count | one state byte per queried block, in query order |

State byte semantics (comment at wire.go:269): 0 = need transfer; 1 = CAS hit (receiver already holds a verified copy somewhere and writes it locally, 0 wire bytes); 2 = crashed-upload resume from .openfir-state (0 wire bytes). [V]

#### 0x14 MsgZeroBlock (wire.go:40; receiver at transfer.go:1444-1448)

Body [4B blockIdx]. Means "this block is all zeros; commit length from your metadata". The actual block length comes from the previously sent CAS query record, not from this message. [V]

#### 0x15 MsgBlockAck (transfer.go:165-179,1100-1105)

Body [2B count][4B blockIdx]*count. The current receiver sends count=1 per committed TCP/zero block (transfer.go:1100-1105); the format allows batching but it is unused. [V]

#### 0x16 MsgBlockNack (transfer.go:180-188,1059-1063)

Body [4B blockIdx]. Sent when decompression or BLAKE2b verification of a fully assembled block fails; receiver asks for a full clean retransmission. Sender re-sends the whole block over TCP if available, else all slices over UDP (transfer.go:439-465). [V]

#### 0x17 MsgUDPFeedback (wire.go:297-365)

| Offset | Size | Field |
| ---: | ---: | :--- |
| 0 | 8 | wireBytesDelivered uint64 (cumulative UDP bytes received, including headers/tags) |
| 8 | 8 | normGradient float64 as math.Float64bits |
| 16 | 8 | standingQueueUs int64 |
| 24 | 8 | lossRatio float64 as bits |
| 32 | 4 | fecRecovered uint32 (cumulative recovered slices) |
| 36 | 2 | nDone uint16 (completed block indices) |
| 38 | 2 | nMiss uint16 (missing slices, capped at 256 by the encoder) |
| 40 | 4*nDone | completed block indices |
| 40+4*nDone | 6*nMiss | missing slices [4B blockIdx][2B sliceIdx] |

Sent every 30 ms by the UDP receiver (transfer.go:1230-1306). [V]

#### 0x18 MsgFin / 0x19 MsgFinAck (transfer.go:924-944,1450-1514)

- Fin body (36 bytes): [4B totalBlocks][32B streaming binary Merkle root].
- FinAck body: [1B verified][4B extractedItems][2B errLen][errMsg].

#### 0x1A MsgAbort

Body = human-readable error string. Sent on fatal local errors by both engines (transfer.go:781,1008,1517) and treated as fatal on receipt (transfer.go:217-222,1516-1518). There is no machine-readable close code. [V]

### 3.8 Resource caps and queues (relevant for a port)

| Constant / queue | Value | Evidence |
| :--- | :--- | :--- |
| MaxCtrlMsgBytes | 4 MiB | wire.go:57 |
| MaxBlockWireBytes | 2 MiB | wire.go:58 |
| UDPSlicePayloadBytes | 1200 | wire.go:55 |
| UDPSliceHeaderBytes | 17 | wire.go:56 |
| CDC min/avg/max chunk | 16 KiB / 48 KiB / 256 KiB | cdc.go:22-24 |
| Sender batch | 32 blocks | transfer.go:746 |
| Sender in-flight block ceiling | 192 | transfer.go:761 |
| FEC default D / max D / max P / max shard | 16 / 32 / 16 / 1400 B | fec.go:13-16 |
| FEC group flush | 16 data frames or 4 ms ticker | transfer.go:347-376 |
| FEC decoder group slots | 512 (FIFO eviction) | transfer.go:1021; fec.go:382-390,408-411 |
| UDP rx channel | 4096 packets per session, non-blocking drop | client.go:252; server.go:340; server.go:65-74 |
| Control demux channels (sender) | casReply 64, feedback 128, ack 256, nack 128, finAck 1 | transfer.go:122-134 |
| TCP job queue | 64 | transfer.go:257 |
| UDP job queue | 512 | transfer.go:293 |
| Feedback cadence | 30 ms | transfer.go:1234 |
| Progress/telemetry cadence | 50 ms | transfer.go:621,1316 |
| Stall detector cadence | 40 ms | transfer.go:393 |

---

## 4. UDP data plane

### 4.1 Wire header (17-byte cleartext AAD)

internal/security/security.go:36-44, sealed/opened in Seal/Open (security.go:380-426):

| Offset | Size | Field | Notes |
| ---: | ---: | :--- | :--- |
| 0 | 4 | magic 4F 46 31 01 (ASCII OF1 + 0x01) | checked before any crypto |
| 4 | 1 | flags | 0x01 probe, 0x02 probe-ack, 0x03 data, 0x04 parity (wire.go:48-52) |
| 5 | 4 | sessionID uint32 BE | demux key |
| 9 | 8 | seq uint64 BE | monotonic per direction, starts at 1, 0 rejected |
| 17 | n | AES-256-GCM ciphertext | payload |
| 17+n | 16 | GCM tag | |

- Total overhead 33 bytes (17 header + 16 tag); the README states 33 bytes, but the actual UDP payload additionally carries a 7-byte FEC group header and a 17-byte slice header (see 4.4), so the effective per-datagram overhead is 57 bytes for data and 64 bytes for parity. [V]
- The 17 header bytes are passed as **AAD**, so flags/seq/sid are authenticated (security.go:399,418). [V]
- PeekUDPHeader requires at least 34 bytes total (UDPOverhead+1) and rejects sid==0 or seq==0 (security.go:363-378). [V]

### 4.2 Anti-replay window

ReplayWindow at security.go:212-283; params ReplayWindowWords = 256, ReplayWindowBits = 256*64 = 16,384 (security.go:42-43). [V]

- Data structure: highest uint64 + bitmap [256]uint64 (16,384 bits), one window per receive direction (embedded in UDPSessionCipher.replay).
- Open does Allow(seq) **before** AEAD verification and Record(seq) **after** successful decryption (security.go:410-423). Allow is read-only; Record is mutating under a mutex.
- Allow: seq==0 -> false; if uninitialised or seq > highest -> true; if highest-seq >= 16384 -> false; else check bit.
- Record: initialise highest/bitmap[0]; if seq > highest, shift the bitmap left by shift = seq-highest bits (shift/64 words + shift%64 bits), zero the vacated words, set bit 0, update highest; else set the bit at diff = highest-seq if within window.
- Boundary behaviour is unit-tested: Record(20000), then Record(20000-16384+1) succeeds, Record(20000-16384) fails (security_test.go:93-103).
- Seal increments txSeq atomically starting at 1 (security.go:382); probe packets share the same sequence space as data packets (same cipher object).

### 4.3 UDP probe / NAT punch / SRTT calibration

Client, after opening a UDP socket (client.go:217-290):

1. Generates an 8-byte random token.
2. Sends up to 5 probe datagrams (flags=0x01, payload=token) to the advertised UDP address, each followed by a 60 ms read deadline; worst case 300 ms.
3. Accepts only a decrypted packet with flags=0x02 and exactly the same 8-byte payload; records time.Since(attemptStart) as initialRTT, then clears the read deadline.
4. If startUDPReader (true only for Pull on the client), starts a receive goroutine that reads batches of datagrams, decrypts, and pushes UDPInbound into a 4096-slot channel; drops on overflow.

Server, in the global UDP read loop (server.go:459-508): peeks the header, looks up the session by sid, opens the packet; if flags==0x01 it echoes the plaintext token as flags=0x02 and returns. Every authenticated datagram also updates the session peerUDP address (server.go:480). [V]

No keepalive, no periodic probe after session setup. If NAT mapping or ISP UDP policy changes mid-transfer, the stall detector falls back to TCP (or retransmits everything over UDP in UDP-only mode). [V]

### 4.4 UDP slice framing

Payload inside the AEAD, after the 7-byte FEC header (4.6), is one slice frame (wire.go:367-394):

| Offset | Size | Field |
| ---: | ---: | :--- |
| 0 | 4 | blockIdx uint32 |
| 4 | 1 | encoding: 0x00 raw, 0x01 deflate, 0x02 zero (compress.go:15-19) |
| 5 | 2 | sliceIdx uint16 |
| 7 | 2 | totalSlices uint16 (rejects 0 or sliceIdx >= totalSlices) |
| 9 | 8 | sendNano int64 (sender wall clock, used for OWD sampling) |
| 17 | n | slice data, n <= 1200 |

totalSlices = ceil(len(wirePayload)/1200) (min 1) (transfer.go:850-853). The last slice may be shorter. [V]

### 4.5 MTU / wire size budget

| Frame part | Bytes |
| :--- | ---: |
| slice data | <= 1200 |
| slice header | 17 |
| FEC group header | 7 |
| AEAD header | 17 |
| GCM tag | 16 |
| **max data datagram** | **1257** |
| parity payload (7 + maxLen where maxLen = 2 + 17 + 1200 = 1219) | 1226 |
| **max parity datagram** | **1259** |

This is deliberately under the IPv6 minimum MTU 1280 so no IP fragmentation occurs. On Linux TuneUDPConn also sets IP_MTU_DISCOVER = IP_PMTUDISC_DO (netio/udp_linux.go:26-44). [V]

### 4.6 FEC group structure and recovery

All in internal/fec/fec.go. [V]

**Group structure**

- A group is built on the sender from consecutive slice frames buffered in one goroutine; flush when 16 data shards are buffered (DefaultDataShards=16) or every 4 ms ticker (transfer.go:347-376).
- Group ID: uint32, monotonically increasing per sender, starting at 1 (transfer.go:295,305).
- Data shard wire layout (WrapDataShard, fec.go:353-362): [4B groupID][1B D][1B P][1B shardIdx=0..D-1][slice frame] (7-byte header).
- Parity shard wire layout (EncodeGroup, fec.go:302-351): [4B groupID][1B D][1B P][1B shardIdx=D+r][P bytes], where the parity payload length is maxLen = 2 + max(data shard payload length).
- Each data shard is conceptually prefixed with a 2-byte big-endian payload length and zero-padded to maxLen before GF math (fec.go:328-334), so variable-length slices reconstruct losslessly.
- Systematic encoding: data shards are sent unmodified (plus 7-byte header); parity shards are computed as C[r][c] = 1 / (r XOR (P + c)) in GF(2^8) with primitive polynomial 0x11D (fec.go:101-106, tables fec.go:29-56). Any square submatrix of a Cauchy matrix is invertible.
- Parity count per group (transfer.go:306-314): pCount = ceil(activeParity * D / 16), capped at activeParity, and forced to 0 when D < 4. With default D=16 and maxParity=8, a full group gets up to 8 parity shards (50% overhead).
- Adaptive controller (fec.go:229-300): EWMA loss with fast attack (0.5*sample + 0.5*old) and slow decay (0.2*sample + 0.8*old), loss clamped to [0,0.6], 0 parity below 0.2% loss; otherwise need = ceil(1.5 * loss/(1-loss) * D) + 1 if loss >= 5%, clamped to [1, maxParity].

**Receive/recovery**

- Decoder keeps up to 512 groups, FIFO-evicting the oldest (fec.go:382-421).
- PushData: pCount==0 -> immediate pass-through (no allocation, no FEC state), which is the normal lossless case; otherwise store the length-prefixed shard (2-byte length + payload) indexed by shardIdx, and try reconstruction when recvCount >= D (fec.go:423-474).
- PushParity: store parity bytes by index, try reconstruction (fec.go:476-514).
- tryReconstructLocked: pad all present shards to the max observed shard length, assemble the D x D submatrix of the systematic generator for the present rows data+parity, Gauss-Jordan invert over GF(2^8), reconstruct only missing data shards, strip the 2-byte length prefixes (fec.go:516-568).
- Groups are keyed only by groupID; there is no explicit group length field and no last-group flag. The decoder completes a group as soon as all data shards are present.

FEC covers UDP slice datagrams only; it does not protect control messages or TCP lanes (those have their own TLS/TCP reliability). [V]

### 4.7 Sender-side hybrid scheduling and retransmission

RunSender (transfer.go:89-966) runs:

| Component | Behaviour | Evidence |
| :--- | :--- | :--- |
| Transport selection | useUDP = mode != tcp && udpConn && remote && cipher && UDPReachable; useTCP = mode != udp && len(tcpConns) > 0; error if neither | transfer.go:93-103 |
| Control demux goroutine | Single reader for all control messages; dispatches CASReply/Ack/Nack/Feedback/FinAck/Abort into channels; returns on FinAck or Abort | transfer.go:141-225 |
| TCP worker pool | One goroutine per lane, consuming a shared 64-slot tcpJobCh, writing WriteTCPBlock | transfer.go:251-282 |
| UDP sender goroutine | Buffers slice frames, builds FEC groups, calls WaitPace/OnPacketSent per packet, optional chaos drop, GSOBatchWriter.SendBatch; enforces BDP inflight ceiling before enqueue | transfer.go:296-382 |
| Feedback coordinator | Handles ACK/NACK/feedback/stall; updates CC and FEC parity; retransmits missing slices with cooldown; fails over to TCP | transfer.go:387-611 |
| Hybrid split | Warm-up alternates 3 UDP : 1 TCP; if UDP delivery rate < 25% of TCP, sends only 1 in 8 over UDP; otherwise proportional split udpShare = 2..8 out of 10 based on measured wire delivery rates | transfer.go:717-744 |
| CAS batch loop | Chunk 32 blocks, send MsgCASQuery, block for MsgCASReply, skip CAS/resume hits, compress the rest, dispatch | transfer.go:771-908 |
| Backpressure | wait while unackedCount >= 192 | transfer.go:760-769 |
| Drain + finish | wait until all blocks acked, send MsgFin (totalBlocks + Merkle root), wait for MsgFinAck | transfer.go:910-944 |

**Retransmission rules**

| Trigger | Action | Evidence |
| :--- | :--- | :--- |
| MsgUDPFeedback.MissingSlices | Re-send exactly the missing slices, but only if now - lastSliceTx[slice] >= RetransmitCooldown() | transfer.go:499-536; cooldown formula cc.go:205-216 |
| MsgBlockNack (hash/decompress failure) | Re-send the whole block: via TCP if available, else all UDP slices | transfer.go:439-465 |
| Stall detector (40 ms tick): UDP block unacked for max(4*SRTT, 350ms) | If TCP exists: mark UDP degraded and re-send those blocks over TCP (one-time per block); else re-send all slices after cooldown | transfer.go:538-609 |
| UDP loss > 35% with > 8 missing slices | Permanently set udpDegraded=true, divert all subsequent blocks to TCP | transfer.go:494-497 |
| Receiver NACK grace | Missing slices are not reported until the partial block is 12 ms old (to let FEC parity arrive) | transfer.go:1278-1281 |
| Receiver NACK cap | At most 256 missing slice refs per feedback message | transfer.go:1282; wire.go:310-312 |

There is **no per-packet ACK, no RACK/TLP, no fast retransmit by duplicate-ACK counting**, and no SACK scoreboard beyond the missing-slice list. Reliability is: block commit ACK (TCP/zero) or block list in feedback (UDP), plus whole-block NACK.

### 4.8 GSO / GRO

| Feature | Linux | Windows | All other |
| :--- | :--- | :--- | :--- |
| Socket buffers | SetReadBuffer/SetWriteBuffer(16 MiB) + SO_RCVBUFFORCE/SO_SNDBUFFORCE | 16 MiB via SetReadBuffer/SetWriteBuffer | 8 MiB |
| GSO send | UDP_SEGMENT cmsg (option 103) in one WriteMsgUDP; requires all packets except the last to have identical size; segSize <= 1472; on any error permanently disables GSO and falls back to per-packet sends | per-packet WriteToUDP | per-packet |
| GRO receive | UDP_GRO (option 104) socket option; ReadMsgUDP + parse cmsg segSize; split coalesced buffer into original datagrams | per-datagram ReadFromUDP | per-datagram |
| SO_REUSEPORT bind | SO_REUSEADDR+SO_REUSEPORT via net.ListenConfig.Control | plain ListenUDP | plain ListenUDP |
| Timer resolution | no-op (hrtimers) | winmm.timeBeginPeriod(1) around the transfer | no-op |

Evidence: netio/udp_linux.go:17-168; netio/udp_windows.go:11-73; netio/udp_other.go:8-57; call sites transfer.go:116-119,342-344, client.go:223,263, server.go:156,463. [V]

Practical note: the GSO batch is built from the FEC group buffer, which mixes slices of different blocks and includes short last slices; because SendBatch requires all but the last packet to be equal-sized (udp_linux.go:90-99), a short slice in the middle forces the individual-send fallback for that batch. GSO still helps when all buffered slices are full size. [V] + reading

### 4.9 Congestion control / pacing

internal/cc/cc.go, driven by 30 ms MsgUDPFeedback and an initial RTT from the UDP probe. [V]

**Constants** (cc.go:11-20): init 4.0 MiB/s, min 0.5 MiB/s, max 1000.0 MiB/s, target standing queue 15 ms, min burst 32 KiB, max burst 256 KiB, default SRTT 60 ms, min retransmit cooldown 25 ms.

**RTT**: RFC 6298 style srtt = 0.875*srtt + 0.125*sample, rttvar = 0.75*rttvar + 0.25*|srtt-sample|, min RTT tracked; samples outside [0.2 ms, 10 s] ignored (cc.go:173-193).

**Delay gradient (Kalman)**: NormalizedOWDTracker computes g = (deltaRecv - deltaSend)/deltaSend over samples with deltaSend >= 2 ms, gated to (-1.5, 3.0), and filters it with a scalar Kalman filter P=0.05, Q=0.002, R=0.04 (cc.go:29-105). It also maintains a 2-bucket (5 s each) sliding minimum OWD baseline and reports standingQueueUs = oneWay - minBaseline (clamped at 0) (cc.go:64-82,107-111).

**Pacing rate update** (cc.go:271-368) on each feedback:

1. Track peak delivery bandwidth in 2 s windows (peakBwCur, peakBwPrev), EWMA delivery rate with 0.6/0.4 smoothing.
2. Startup -> Cruise when peak bandwidth fails to grow >= 20% for 3 consecutive feedback rounds, or standing queue > 30 ms.
3. If congested (gradient > 0.08 or queue > 30 ms): rate *= 1 - clamp(gradient*0.5, 0.05, 0.20) and force Cruise.
4. Else if CAR-policed (ewmaLoss > 4% and (rate > 1.12*refBw or ewmaLoss > 10%)): converge to 1.12 * EWMA delivery rate (rate = 0.65*rate + 0.35*target), force Cruise.
5. Else in Startup: rate *= 1.45 per feedback.
6. Else Cruise: if gradient < 0.03 and queue < 15 ms: rate = rate*1.08 + 256 KiB (or *1.03 + 128 KiB near the historical peak).
7. Clamp to [minRate, maxRate].

**Token bucket** (WaitPace, cc.go:371-401): refill tokens += elapsed*rate, cap at max(rate*2ms, 32 KiB) and at 256 KiB, subtract packet size, sleep the deficit only if > 250 us. This is a CAR-safe micro-burst cap, not a second CC loop.

**Inflight ceiling** (InflightLimit, cc.go:220-239): max(2.2 * effectivePeakBw * SRTT, 512 KiB) capped at 64 MiB; UDP sender waits while Inflight() > InflightLimit() (max 80 ms wait then proceeds) (transfer.go:357-364). The block-level ceiling of 192 unacked blocks is a second bound.

**Loss accounting**: sender calls OnBytesAckedOrLost with delivered wire-byte deltas from feedback, and with each UDP block size on commit ACK (transfer.go:396-427,467-489).

Note: pacing and CC are only applied to the UDP lane. TCP lanes use the kernel TCP stack; there is no per-lane TCP CC integration or fair sharing.

### 4.10 What the UDP lane is and is not

- It is a loss-recovery lane for **compressed block slices**, reliability provided above the lane by block ACK/NACK + final Merkle check. Individual datagrams can be lost and are only recovered by slice NACK or FEC.
- It has no per-packet retransmission timer (only cooldown-gated NACK response and a whole-block stall fallback).
- It has no stream/flow concept and no ordering guarantee; ordering comes from writing blocks at their file offsets.
- It is unidirectional per transfer: the sender only sends, the receiver only NACKs/feeds back over TLS. Probe-acks are the only server-to-client UDP traffic during a Push; during a Pull the roles mirror (server sends, client NACKs over TLS).

### 4.11 Packet-to-transfer/stream attribution (explicit answer)

**Attribution is by session ID only. There is no transfer ID, file ID, stream ID or connection ID in the UDP or TCP data framing, and there is no multiplexing.**

- The 4-byte sessionID in the 17-byte UDP AAD header identifies the session; the server maps sid -> serverSession -> one udpRxCh -> one RunReceiver.
- Inside a session, the data plane addresses a single logical byte stream by (blockIdx, sliceIdx); the block offset/length/hash is not carried in data frames, it was announced earlier via MsgCASQuery records (index, offset, length, hash).
- A directory transfer is flattened into one "virtual directory extent" byte stream (file headers + file bytes concatenated, section 7.2) before chunking, so even individual files are not addressable on the wire.
- TCP lanes attach to the same sid and carry blocks of the same single transfer.
- One Push/Pull call = one connectSession = one new sid; the session is torn down when the control connection ends. [V]

---

## 5. TCP data lanes

**Setup**: after the control handshake, the client (in auto and tcp modes) dials -tcp-streams (default 4) additional TCP connections, each with its own full TLS 1.3 handshake (same ALPN, same SNI/verify settings), sends the 53-byte attach frame (kind 0x02 + sid + nonce + proof), and waits for a 1-byte 0x01 ACK (client.go:180-215, server.go:272-294). TCP lanes are created only before MsgTransferReq; the server snapshots its lane list when the transfer engine starts (server.go:407,435), so lanes attached later are not used by a running transfer. [V]

**Framing of one block** (wire.go:116-151):

| Offset | Size | Field |
| ---: | ---: | :--- |
| 0 | 4 | blockIdx uint32 |
| 4 | 1 | encoding (0 raw, 1 deflate, 2 zero) |
| 5 | 4 | wire payload length uint32 (<= MaxBlockWireBytes = 2 MiB, else error) |
| 9 | n | complete wire payload of the block (whole block, not chunked) |

- A block is written atomically as one header+payload by a single worker; blocks are never striped across lanes. Each frame is one whole compressed CDC block, so typical max frame ~256 KiB (CDC max chunk) and wire length <= ~262 KiB. [V]
- **Scheduling**: a single shared channel (tcpJobCh, capacity 64) is consumed by one goroutine per lane; whichever lane is free picks up the next block. There is no per-lane affinity, no round-robin guarantee, no per-lane credit, and no ordering guarantee. transfer.go:251-282,893-902 [V]
- **Direction**: lanes are unidirectional (sender writes, receiver reads). There is no reverse traffic and no per-lane ACK; all ACKs/NACKs go over the TLS control channel. [V]
- **Receive**: one goroutine per lane loops ReadTCPBlock and calls commitBlock(..., fromUDP=false), which verifies BLAKE2b, writes at the block offset, and sends an individual MsgBlockAck over the control channel. transfer.go:1111-1126,1045-1106 [V]
- **Control vs data separation**: separate TCP connections distinguished by the first byte after the TLS handshake (0x01 control, 0x02 data lane) (wire.go:26-29, server.go:271-301). The control channel is exactly one per session and carries all metadata, CAS, ACK/feedback and abort traffic.
- **Arbitrary byte streams?** No. A lane can only carry framed CDC blocks of the single transfer extent. There is no stream-open message, no stream ID, no length-delimited arbitrary payload, and no way to address a destination. [V]

---

## 6. Session state machine and error/close semantics

### 6.1 Client (initiator) per Push/Pull

| Step | Actor | Message / action | Failure handling | Evidence |
| ---: | :--- | :--- | :--- | :--- |
| 1 | client | TCP dial server, TLS 1.3 handshake, ALPN openfir/1 | error returned | client.go:116-126 |
| 2 | client | send 81B hello (kind 0x01, nonce, X25519 pub, proof role client) | error | client.go:128-149 |
| 3 | server | verify client proof; allocate sid/cipher; send 87B srvHello; register session; then wait for TransferReq | on failure writes 0x00 and closes | server.go:309-369 |
| 4 | client | read 87B srvHello, check status==0x01, verify server proof, extract sid + server pub + UDP port, derive UDP cipher | ErrAuthFailed or read error | client.go:151-171 |
| 5 | client | (auto/tcp) dial K data lanes, attach each, wait 1B ACK; failures are skipped | transfer still proceeds with fewer lanes | client.go:180-215 |
| 6 | client | (auto/udp, udpPort>0) open UDP socket, tune, up to 5 probes, record initial RTT; for Pull start UDP reader | on no probe ack, UDP lane is marked unreachable | client.go:218-290 |
| 7 | client | send MsgTransferReq; wait MsgTransferMeta; if OK==0 abort | error returned | client.go:320-338 (push), 380-396 (pull) |
| 8a | client (Push) | RunSender: CAS batches, data dispatch, ACK collection, MsgFin, wait MsgFinAck | abort / error | transfer.go:89-966 |
| 8b | client (Pull) | RunReceiver: CAS replies, data/FEC commit, MsgFinAck | abort / error | transfer.go:1002-1520 |
| 9 | client | close control channel and sockets | - | client.go:88-102 via defer |

Note: the client sends its hello **before** opening data lanes and before the UDP probe, and it opens the control connection once per Push/Pull call; there is no session reuse for multiple transfers. [V]

### 6.2 Server

| Step | Actor | Message / action | Evidence |
| ---: | :--- | :--- | :--- |
| 1 | server | tls.Listen on TCP port; optional UDP bind on the same port (SO_REUSEPORT on Linux) or ephemeral port; start accept loop and UDP read loop; asynchronously index root dir into CAS | server.go:127-196 |
| 2 | per TCP conn | TLS handshake (10 s deadline), read 1-byte kind | server.go:252-269 |
| 3 | kind 0x02 | read 52B tail, verify data-lane proof, attach to live session sid, write 0x01 | server.go:272-294 |
| 4 | kind 0x01 | read 80B hello, verify client proof, enforce MaxSessions, allocate sid, derive UDP cipher, register session, send srvHello | server.go:304-369 |
| 5 | control | read MsgTransferReq; validate name (basename only); mode | server.go:374-388 |
| 6a | mode Push | size limit check (only here), send MsgTransferMeta{OK:1}, run RunReceiver writing under rootDir | server.go:391-418 |
| 6b | mode Pull | open source file/dir under rootDir, send MsgTransferMeta with real size/isDir, run RunSender to the session UDP peer | server.go:419-453 |
| 7 | cleanup | on control session end: delete session from map, close TCP lanes, close udpRxCh | server.go:345-350,51-63 |

### 6.3 Receiver engine state (RunReceiver, transfer.go:1002-1520)

| Incoming | Action |
| :--- | :--- |
| MsgCASQuery | Store metas; for each block, check staging.HasVerifiedBlock (state 2) then CAS store read+verify+write (state 1), else state 0; reply MsgCASReply (single reader loop; this is serialized with everything else). |
| MsgZeroBlock | commitBlock(idx, EncodingZero, nil, fromUDP=false) -> write zeros, ack. |
| TCP block frame (any lane) | commitBlock(idx, enc, payload, fromUDP=false); on decompress/hash failure send MsgBlockNack; on success send MsgBlockAck. |
| MsgFin | Compare len(doneBlocks) == totalBlocks and computed Merkle root; if OK: fsync staging, unpack/rename to final path (respecting allowOverwrite), delete state; reply MsgFinAck{verified=1, extractedItems}; else reply MsgFinAck{verified=0, errMsg} and return error. |
| MsgAbort | Return error. |
| control EOF | Return error; staging is preserved via PauseAndClose (crash resume). |

Receiver data-path sub-loops: one goroutine per TCP lane; one goroutine for the UDP rx channel (FEC PushData/PushParity -> slice assembly -> commit); one 30 ms feedback goroutine (acks of UDP blocks + missing-slice NACKs + CC telemetry). [V]

### 6.4 Sender engine state (RunSender, transfer.go:89-966)

Already summarised in 4.7. Key sequence: chunk 32 -> CASQuery -> CASReply -> (skip | ZeroBlock | compress+dispatch) -> acks/feedback ... -> Fin -> FinAck. [V]

### 6.5 Error and close semantics

| Condition | Result | Evidence |
| :--- | :--- | :--- |
| Wrong PSK / bad proof (control) | server writes single 0x00, closes; client fails (usually read error), no session registered | server.go:313-316; client.go:151-159 |
| Wrong PSK / bad proof (data lane) | server closes the lane; client skips it | server.go:281-284; client.go:204-212 |
| ALPN mismatch | TLS alert no_application_protocol at handshake (if both offer ALPN) | Go TLS [V?] |
| Control message > 4 MiB | receiver returns error and the transfer fails | wire.go:96-99 |
| Malformed control body | decoders return error; sender/receiver abort or send MsgAbort | wire.go:177-191 etc.; transfer.go:1008 |
| Block hash/decompress failure | MsgBlockNack, sender re-sends whole block | transfer.go:1057-1063,439-465 |
| Merkle/count mismatch at Fin | MsgFinAck{verified=0, errMsg}, receiver returns error, sender returns "receiver Merkle verification failed" | transfer.go:1458-1494,933-944 |
| Any fatal local error | MsgAbort with text, then connection close | transfer.go:781,1008 |
| Peer closes control | EOF -> error; receiver preserves staging for resume; sender aborts | transfer.go:144-151,1394-1397,1012-1017 |
| Session teardown | No explicit close frame. Server deletes the session when the control handler returns; UDP datagrams for an unknown sid are silently dropped. | server.go:345-350,465-474 |
| Data lane EOF mid-transfer | Reader goroutine exits; blocks on that lane must be recovered by NACK/stall/failover or the transfer stalls until control EOF. | transfer.go:1113-1126 |

There are no keepalives and no idle timeouts at the protocol level (only the 10 s control-handshake deadline and TCP/OS timeouts). [V]

---

## 7. Application semantics above the transport

### 7.1 File-transfer-specific vs generic: classification table

| Mechanism | Where | File-transfer specific? | Notes for reuse |
| :--- | :--- | :--- | :--- |
| MsgTransferReq (name, isDir, totalSize, mode Push/Pull) | wire.go:157-191 | **yes** | A proxy needs open-stream + destination instead |
| MsgTransferMeta (OK, size, isDir, error) | wire.go:193-229 | **yes** | could become generic open-ack / error |
| Rabin CDC chunking (16/48/256 KiB, 48-byte window, poly 0x003614c8012bce63, 15-bit cut mask) | cdc.go:18-214 | **yes** (dedup/resume) | CDC itself is generic content-defined chunking but the geometry is tuned for files |
| MsgCASQuery / MsgCASReply dedup + resume negotiation | wire.go:231-290; transfer.go:793-810,1399-1442 | **yes** | A proxy has no equivalent |
| .openfir-part / .openfir-state persistent resume | storage.go:341-580 | **yes** | disk app logic |
| MsgZeroBlock all-zero optimisation | wire.go:40; transfer.go:1444-1448 | **yes** | useful for sparse file images only |
| Per-block DEFLATE / raw / zero encoding | compress.go | **yes-ish** | generic compression but per-block entropy gating is app logic |
| Per-block MsgBlockAck / MsgBlockNack | transfer.go | **yes** | generic reliable-block ack could be generalised |
| MsgUDPFeedback (wire bytes, gradient, queue, loss, FEC recovered, acks, missing slices) | wire.go:297-365 | mixed | CC fields generic, block/slice acks app-specific |
| MsgFin + Merkle root, MsgFinAck | transfer.go:924-944,1450-1514 | **yes** (bulk integrity proof) | Merkle-over-blocks is reusable for bulk integrity but not for streams |
| BLAKE2b-256 block hashes + streaming binary Merkle (leaf domain 0x00, node 0x01, empty root = BLAKE2b-256("OpenFIR-v1-Empty-Merkle-Root"), odd node duplicated) | cdc.go:216-295 | generic (tree), app (usage) | reusable integrity primitive |
| Directory virtual extent (walk tree, encode entry headers, concatenate) | storage.go:37-206 | **yes** | tar-less directory serialisation |
| Staging + safe extraction + overwrite policy | storage.go:208-339,517-580 | **yes** | app logic |
| CAS store (in-memory hash -> file location, 2M entries, 64-FD LRU) | cdc.go:297-531 | **yes** | app logic |
| ProgressSnapshot telemetry JSON | progress.go | **yes** | UI only |
| TLS 1.3 control transport + exporter PSK proof | security.go:108-206 | generic | reusable |
| X25519 + HKDF + AES-256-GCM UDP AEAD + replay window | security.go:208-426 | generic | reusable |
| 17-byte AAD header + 64-bit seq | security.go:36-44,380-426 | generic | reusable but header semantics app-specific |
| UDP slice/FEC framing | wire.go:367-394; fec.go | block slices app-specific; FEC generic | FEC core reusable |
| FEC adaptive parity controller | fec.go:229-300 | generic | reusable |
| CC / pacing / OWD Kalman | cc.go | generic | reusable |
| GSO/GRO/netio | netio/* | generic | reusable with adaptation to sing-box packet conn interfaces |
| FEC/CC feedback cadence and block scheduler | transfer.go:387-611 | app | needs redesign for streams |

### 7.2 Directory virtual extent wire format (storage.go:37-181)

A directory Push sends one virtual byte stream built by walking the tree with filepath.WalkDir (lexical order), skipping symlinks and special files. For every entry:

| Offset | Size | Field |
| ---: | ---: | :--- |
| 0 | 4 | magic OFE1 (4F 46 45 31) |
| 4 | 1 | entry type: 0x00 file, 0x01 directory (storage.go:23-26) |
| 5 | 4 | permission bits (uint32 BE, value is info.Mode().Perm(), i.e. 0..0777) |
| 9 | 8 | file size uint64 BE (0 for directory entries) |
| 17 | 2 | path length uint16 BE (slash-separated path relative to the transfer root) |
| 19 | n | path bytes (forward slashes) |
| 19+n | size | for file entries: raw file bytes (not separately framed, just concatenated) |

The receiver reconstructs the byte stream, then UnpackDirectoryBundle parses entries until the bundle size is consumed: validates magic/bounds, rejects backslashes and traversal (validateSafeExtractPath, storage.go:223-244), creates directories with 0755, replaces symlinks with regular files, applies perm & 0777 (default 0644 when 0), creates parent dirs. A malicious sender could in principle put a nonzero size on a directory entry and desynchronise the parser (the parser does not consume size bytes for directory entries); [V] (robustness nit, not exploitable for traversal because all paths are validated).

Single-file transfers are just the file bytes; no header at all. isDir comes from MsgTransferReq/Meta.

### 7.3 Crash-resumable staging (storage.go:341-580)

- Staging key: first 8 bytes of BLAKE2b-256(uint64_be(totalSize) || isDir || fileName), hex -> 16 chars (StagingKey, storage.go:363-373).
- Files: .<name>.openfir-part-<key> (pre-allocated to totalSize) and .<name>.openfir-part-<key>.openfir-state in the output dir.
- State file: magic OFS1, [8B totalSize][4B count], then count * 48-byte records [4B index][8B offset][4B length][32B BLAKE2b], written atomically via tmp+rename every 32 committed blocks (storage.go:449-475, transfer.go:1083-1087).
- Before resuming, every persisted block is re-read and re-hashed on disk (HasVerifiedBlock, storage.go:479-496).
- Commit: fsync, optional overwrite check, directory unpack or atomic rename, delete state, register blocks into CAS (storage.go:517-567).
- On any disconnect the receiver calls PauseAndClose, persisting state and deleting nothing (transfer.go:1011-1017; storage.go:571-580).

### 7.4 CAS / dedup / resume negotiation details

- Receiver checks, per queried block: (1) crash-resume from its own .openfir-state (state 2); (2) cross-session CAS on the receiver side: CASStore.ReadVerifiedBlock(hash,length) reads bytes from an already-indexed local file and verifies BLAKE2b before accepting (state 1); else state 0 (transfer.go:1399-1442).
- Server indexes its root dir into CAS at startup asynchronously (server.go:167-168) and re-indexes after directory commits; file commits register already-hashed blocks without extra reads (storage.go:558-565).
- Client (receiver of a Pull) indexes the local output dir at Pull start (client.go:372) so pulls can also dedup against local data.
- CAS map is bounded to 2,000,000 entries (cdc.go:36,419-451); it silently stops registering beyond the cap.
- CAS reply state 1/2 means the sender sends **zero payload bytes** for that block; the receiver has already marked it done and added the Merkle leaf.

### 7.5 Merkle final verification (cdc.go:216-295, transfer.go:924-944,1450-1514)

~~~
leaf(i, len, hash)  = BLAKE2b-256( 0x00 || u32_be(i) || u32_be(len) || hash[32] )
internal(l, r)      = BLAKE2b-256( 0x01 || l[32] || r[32] )
root(count)         = binary tree over leaves 0..count-1, odd node duplicated as right child
                      empty tree = BLAKE2b-256("OpenFIR-v1-Empty-Merkle-Root")
~~~

Sender sends (totalBlocks, root) in MsgFin after every block is committed. Receiver verifies len(doneBlocks) == totalBlocks AND its computed root equals the sent root. Only then does it fsync/commit the staging file and reply verified. This is the end-to-end integrity check on top of per-block hashes.

### 7.6 File/directory transfer semantics, limits, overwrite, progress

| Item | Behaviour |
| :--- | :--- |
| Transfer unit | Exactly one file or one directory tree per session; no multi-file selection; no resume of a different file under the same name unless staging key matches (name+size+isDir). |
| Destination name | Push: client-chosen remote base name (default basename of local path), validated by ValidateSafeName (basename only, no traversal, no volume). Pull: remote base name, same validation. |
| Push size limit | server MaxFileSize (default 256 GiB), checked only for Push (server.go:392-395). Pull is not size-limited. |
| Overwrite | Server-wide -overwrite applies to both pushes and pulls; receiver commit refuses existing destination if false, else truncates file / merges into directory. Directory extraction with overwrite merges and truncates each file. |
| Concurrency | MaxSessions (default 64) live control sessions; checked only after successful PSK auth. |
| Symlinks / special files | Skipped on Push (symlinks) or skipped (special files) (storage.go:67-90); replaced on extraction. |
| Empty dirs | Preserved as EntryTypeDir entries with size 0. |
| Progress | Internal 50 ms ProgressSnapshot callback with bytes, instant/goodput MB/s, pacing MB/s, RTT, active lane (HYBRID/UDP-GSO/TLS1.3-TCP/FAILOVER-TCP), wire UDP/TCP bytes, block breakdown, FEC parity/recovered, fallback blocks, Merkle root hex. C ABI marshals it to JSON at 20 Hz. No progress is sent over the wire to the peer. |

---

## 8. Reusable-core assessment for a sing-box transport

### 8.1 What can be lifted and what cannot

| Area | Verdict | What exactly | Effort / caveats |
| :--- | :--- | :--- | :--- |
| PSK + TLS exporter auth (security.go:108-206) | **liftable** | MasterKey handling, ComputeChannelAuthProof/Verify, role strings, constant-time compare | Need to decide whether sing-box reuses its own TLS stack; requires a tls.ConnectionState that supports ExportKeyingMaterial (see 8.4). The self-signed cert generator is useful as a default. |
| UDP AEAD transport (security.go:208-426) | **liftable almost verbatim** | X25519, HKDF, directional AES-256-GCM, 17B AAD header, 64-bit seq, replay window | Header semantics (flags/blockIdx) belong to the new framing; keep the 17-byte fixed header shape and use the flags/payload fields for the new wire format. |
| Replay window (security.go:212-283) | **liftable verbatim** | 256-word bitmap, 16,384 packets | None. |
| FEC core (fec/fec.go) | **liftable** | GF(2^8) tables, Cauchy encoder, streaming decoder, adaptive parity | Group header (groupID/D/P/shardIdx) is fine; the payload-is-a-slice-frame assumption is in the caller, not the codec. Memory: decoder holds up to 512 groups. |
| CC / pacing (cc/cc.go) | **liftable** | Kalman OWD gradient, delivery-rate controller, token bucket, RTT/cooldown helpers | Needs telemetry source; expects cumulative wire bytes + gradient + queue + loss. Very self-contained (stdlib only). |
| GSO/GRO (netio/*) | **liftable with adaptation** | Linux UDP_SEGMENT write batching and UDP_GRO read split; socket tuning; Windows/other fallbacks | Takes *net.UDPConn; sing-box wraps packet connections and may use its own GSO helpers. Does not work through a generic net.PacketConn/QUIC stack; must be re-wired to the actual socket. Linux-only acceleration; functional fallback exists. |
| DEFLATE/zero block encoding (compress.go) | **liftable** | Entropy-gated flate.BestSpeed per block | Only useful if the new framing keeps per-message compression; adds CPU; not needed for already-compressed proxy payloads (most proxy traffic is TLS/QUIC, and the entropy gate will choose raw). |
| BLAKE2b-256 + Merkle (cdc.go:81-108,216-295) | partially | hash function and binary Merkle tree | Only needed for bulk integrity / resumable transfer, not for per-stream forwarding. x/crypto dependency. |
| CDC chunker (cdc.go:110-214) | app-only | Rabin fingerprint chunker | Tied to dedup/resume; not needed for a proxy framing. |
| CAS store / FD LRU (cdc.go:297-531) | app-only | file dedup index | Drop. |
| Staging / extent / directory bundle (storage.go) | app-only | disk file management, tar-less tree, resume journal, extraction | Drop for a proxy. |
| Sender/receiver engines (transfer.go) | app-only, but design ideas reusable | hybrid scheduler, block ACK/NACK, failover heuristics, stall detection | A stream transport can reuse the failover policy (UDP degraded -> TCP) and retransmit cooldown logic; cannot reuse block/CAS/Merkle flow. |
| Control protocol (wire.go:74-394) | app-only except CtrlChannel framing | 1B type + 4B len framing, message dispatch | CtrlChannel is a clean generic framed control channel; message catalogue is file-specific. |
| CLI / C ABI / progress | app-only | flags, JSON config, telemetry | Only a source of option names/defaults. |

### 8.2 Package dependency graph (verified imports)

| Package | Imports (non-stdlib) | Platform files | CGO |
| :--- | :--- | :--- | :--- |
| internal/security | golang.org/x/crypto/argon2 | none | no |
| internal/fec | none (stdlib only) | none | no |
| internal/cc | none | none | no |
| internal/netio | golang.org/x/sys/unix (linux only) | udp_linux.go (//go:build linux), udp_windows.go (windows), udp_other.go (!linux && !windows) | no |
| internal/cdc | golang.org/x/crypto/blake2b | none | no |
| internal/compress | internal/cdc (only for IsAllZero) | none | no |
| internal/storage | golang.org/x/crypto/blake2b, internal/cdc | none | no |
| internal/engine | internal/{cc,cdc,compress,fec,netio,security,storage} | none | no |
| cmd/openfir | internal/{cc,engine,security} | stdlib syscall.SIGTERM (portable) | no (CGO_ENABLED=0 build in CI) |
| cmd/openfir-cabi | internal/{engine,security} | import "C" | **yes, only this file**; core is CGO-free |

CI builds the CLI with CGO_ENABLED=0 and the C shared library with CGO_ENABLED=1 (.github/workflows/build-all-clients.yml), which confirms the core transport has no CGO dependency. [V]

### 8.3 What a new sing-box framing layer must add

The existing data lanes cannot carry arbitrary connections. A sing-box inbound/outbound that reuses the transport primitives needs, at minimum:

| Missing capability | Why OpenFIR cannot provide it | Suggested reuse |
| :--- | :--- | :--- |
| Destination address + stream identity | Data frames carry only blockIdx; control carries a file name | New control messages / new frame header with streamID + target (Socksaddr) |
| Multiplexing of independent connections | One session == one transfer; no stream table | New mux over the UDP lane / one TCP lane per stream, or a length-prefixed stream framing over TCP lanes |
| Stream open/close/error | No such messages | New control message types (requires new ALPN/version, section 2) |
| Per-stream flow control | Reliable blocks are ACKed per block, no windows per stream | New windowing on top of the existing ack machinery, or a QUIC-like stream layer |
| Latency-friendly retransmission | NACK grace 12 ms, feedback 30 ms, block-level commit | Keep FEC (fec.go) + replay/AEAD (security.go) + CC (cc.go), replace block ACK logic with per-frame RACK/TLP or a datagram mux |
| Fairness across sessions | CC is per sender loop, no host-level fairness | Add scheduling/session fairness |
| Dynamic lanes / migration | Lanes fixed at session start; no path migration | Optional |
| Keepalive | None | New control message or timer |
| Version negotiation | None | New ALPN (for example openfir/2) or an explicit version in the new hello |

Practical reuse split that makes sense: (a) keep security AEAD/replay/PSK proof as the datagram security layer; (b) keep fec + cc + netio for the UDP fast path; (c) write a new framing/mux layer with stream IDs and flow control; (d) keep TLS 1.3 for the control channel and for TCP fallback lanes, with the block-frame replaced by a stream frame. The file-transfer app layer (cdc, storage, compress zero/deflate, CAS/Merkle) is not needed for a proxy and should not be ported.

### 8.4 sing-box TLS-stack compatibility caveat

The exporter-based auth requires tls.ConnectionState.ExportKeyingMaterial from crypto/tls. sing-box supports TLS via its own common/tls abstraction (including uTLS for fingerprint mimicry). Whether the chosen sing-box TLS client exposes exported keying material on the actual connection state must be verified by the sing-box-side research task (task-2); if sing-box uses plain crypto/tls for this protocol it is fine, if it uses uTLS the exporter may need a custom implementation or a fallback auth proof. Marked [?] because it depends on packages outside the openfir repo.

Similarly, netio expects a raw *net.UDPConn for ReadMsgUDP/WriteMsgUDP GSO/GRO. sing-box listener abstractions may hide the socket; the GSO/GRO acceleration may need to be re-implemented against the concrete socket type or skipped (functional fallback exists in udp_windows.go/udp_other.go).

### 8.5 Licensing / attribution

OpenFIR is Apache-2.0; sing-box is GPLv3. Apache-2.0 code is one-way compatible with GPLv3 (Apache-2.0 code may be included in a GPLv3 work), provided the Apache-2.0 notices and NOTICE are preserved (Apache-2.0 sections 4(a)-4(d)). Porting/deriving code requires keeping the SPDX headers and adding attribution in the sing-box NOTICE/third-party notices. Keep LICENSE, NOTICE, THIRD_PARTY_LICENSES.md provenance if any file is copied. [V] (license files present)

---

## 9. Config surface and mapping to sing-box inbound/outbound options

### 9.1 CLI flags (cmd/openfir/main.go:27-45, README table README.md:154-176)

| Flag | Default | Meaning | Where consumed | Proposed sing-box mapping |
| :--- | :--- | :--- | :--- | :--- |
| -mode | "" | server / push / pull / keygen / selftest | CLI dispatch | not a config option |
| -listen | :9900 | single TCP port (+ same UDP port) | ServerConfig.ListenAddr | inbound listen + listen_port |
| -server | 127.0.0.1:9900 | server host:port | ClientConfig.ServerAddr | outbound server + server_port |
| -sni | host part of -server | TLS SNI | ClientConfig.ServerName | outbound TLS server_name |
| -verify-ca | false | enforce PKI verification | ClientConfig.VerifyCA | TLS insecure inverted (sing-box convention) |
| -tls-cert / -tls-key | "" | server cert/key PEM; empty => ephemeral ECDSA P-256 self-signed | ServerConfig.TLSCertFile/TLSKeyFile | inbound TLS certificate_path/key_path, with auto-generated default |
| -dir | ./openfir_data | server root dir, or client output dir for pull | ServerConfig.RootDir, Pull out dir | inbound root_dir (file-transfer-only option) |
| -file | "" | local path (push) or remote name (pull) | CLI only | not a config option (per-request) |
| -name | basename | remote name override for push | CLI only | not a config option |
| -secret | $OPENFIR_SECRET | 64-hex or pass:<passphrase> | security.ParseSecret | inbound/outbound secret (string) |
| -transport | auto | auto / udp / tcp | ClientConfig.Mode; server always hybrid (UDP can only be disabled in ServerConfig) | transport option |
| -tcp-streams | 4 | number of parallel TLS TCP data lanes | ClientConfig.TCPStreams | tcp_streams |
| -init-mbps | 4.0 | initial pacing rate MiB/s | ClientConfig.InitMBps | init_mbps |
| -max-mbps | 1000.0 | max pacing rate MiB/s | ClientConfig.MaxMBps | max_mbps |
| -max-parity | 8 | max FEC parity shards per 16-shard group | ClientConfig.MaxParity | max_parity |
| -overwrite | false | allow overwrite of destination | server + pull client | allow_overwrite |
| -max-file-gb | 256 | server Push size cap (GiB) | ServerConfig.MaxFileSize | max_file_size |
| -max-sessions | 64 | max concurrent authenticated sessions | ServerConfig.MaxSessions | max_sessions |

Server-side DisableUDP exists only in ServerConfig (used by tests, server.go:36,153), not exposed by the CLI or the C ABI. [V]

### 9.2 Secret formats and KDFs (security.go:54-90)

| Format | Accepted input | Derivation | Notes |
| :--- | :--- | :--- | :--- |
| hex | hex.DecodeString(trimmed); requires decoded length >= 16 bytes (code: len(decoded) < 16 -> error; error text says ">=32 hex chars"), 64 hex chars recommended. Longer than 32 bytes also accepted. | MasterKey = HKDF-SHA256(decoded, salt="OpenFIR-v1.0-Hex-Salt", info="OpenFIR-v1.0-MasterKey") | The printed keygen value is 64 hex chars, i.e. 32 random bytes; but the effective key is HKDF of those bytes. [V] |
| pass:<passphrase> | prefix is matched case-insensitively (strings.ToLower(s)), passphrase is s[5:], min 8 chars | salt = SHA-256("OpenFIR-v1.0-Argon2id-MasterSalt") (a **fixed constant salt**), Argon2id(pass, salt, time=2, memory=32*1024 KiB, threads=2, keyLen=32) | Fixed salt + no per-deployment salt; identical passphrases produce identical MasterKeys across deployments. [V] |
| env fallback | OPENFIR_SECRET if -secret empty | same as above | [V] |

Keygen: 32 random bytes from crypto/rand, lowercase hex, 64 chars (security.go:84-90).

### 9.3 C ABI / JSON config (include/openfir.h:32-71)

Transfer job JSON keys: op, server, sni, verify_ca, secret, file, name, dir, transport, tcp_streams, init_mbps, max_mbps, max_parity, overwrite (parsed in cmd/openfir-cabi/main.go:55-68).

Server JSON keys: listen, dir, secret, tls_cert, tls_key, overwrite, max_file_gb, max_sessions (include/openfir.h:57-71; cmd/openfir-cabi/main.go:72-79).

No disable_udp and no FEC data_shards knob are exposed. [V]

### 9.4 Proposed sing-box option structs (structural sketch, names not final)

A file-transfer-faithful port would look like this; a proxy-oriented port would replace the file options with stream/mux options:

~~~
{
  "type": "openfir",
  "tag": "openfir-in",
  "listen": "::",
  "listen_port": 9900,
  "secret": "64-hex-or-pass:...",
  "transport": "auto",
  "tcp_streams": 4,
  "init_mbps": 4.0,
  "max_mbps": 1000.0,
  "max_parity": 8,
  "max_sessions": 64,
  "max_file_size": "256GiB",
  "allow_overwrite": false,
  "root_dir": "./openfir_data",
  "disable_udp": false,
  "tls": { "enabled": true, "server_name": "", "alpn": ["openfir/1"],
           "certificate_path": "", "key_path": "" }
}
~~~

~~~
{ "type": "openfir", "tag": "openfir-out", "server": "example.com", "server_port": 9900,
  "secret": "64-hex-or-pass:...", "transport": "auto", "tcp_streams": 4,
  "init_mbps": 4.0, "max_mbps": 1000.0, "max_parity": 8,
  "tls": { "enabled": true, "server_name": "", "insecure": true } }
~~~

Gaps for a real sing-box inbound/outbound (proxy semantics): there is no field for a target/destination, no multiplexing, no per-stream flow control, no udp timeouts, no sniff, no override behaviour. The inbound cannot implement adapter.Inbound stream routing on top of this protocol without a new framing layer, because incoming bytes are a single file/directory extent, not connection streams. [V] + sing-box interface knowledge deferred to task-1/task-2.

---

## 10. Security review

### 10.1 What authenticates what

| Property | Mechanism | Evidence |
| :--- | :--- | :--- |
| Server authenticates client | Client proves knowledge of MasterKey with HMAC over the TLS 1.3 exported keying material: HMAC-SHA256(MasterKey, "OpenFIR-v1-Auth-client" + EKM + clientNonce). No client certificate. | security.go:182-206; server.go:313 |
| Client authenticates server | Same HMAC with role server and server nonce, sent inside TLS: HMAC-SHA256(MasterKey, "OpenFIR-v1-Auth-server" + EKM + serverNonce). This is the only server identity proof when -verify-ca is off (the default). | security.go:182-206; client.go:161 |
| Data lane authorisation | HMAC with role data-lane over the lane TLS exporter + lane nonce; the client proves MasterKey knowledge again; the server then attaches the lane to the claimed session ID. | client.go:194-213; server.go:281-291 |
| UDP packet authenticity | AES-256-GCM with per-session directional keys derived from MasterKey + X25519 ECDH + sid; the 17-byte header is AAD, so flags/sid/seq are authenticated. | security.go:307-361,380-426 |
| Bulk integrity | Per-block BLAKE2b-256 in CAS records, streaming binary Merkle root in MsgFin, verified before commit. | cdc.go:82-92,216-295; transfer.go:1450-1514 |
| Confidentiality | TLS 1.3 for control/TCP lanes; AES-256-GCM for UDP payloads. The UDP header (sid, seq, flags) is cleartext. | [V] |

### 10.2 Replay and session fixation resistance

- **TLS/TCP replay**: TLS 1.3 record layer with per-connection keys and nonces; handshake replay fails. [V?]
- **Handshake proof replay**: proof covers the live TLS exporter, so it is valid only on that exact TLS connection. A recorded proof cannot be replayed on a different connection. [V]
- **UDP replay**: 64-bit monotonic sequence + 16,384-packet sliding window per receive direction; replay of a recorded datagram is rejected with ErrReplay; seq=0 rejected; stale packets beyond the window rejected (security_test.go:42-104). [V]
- **Session fixation**: the server generates the session ID randomly and collision-checks it against live sessions; the client cannot propose one. Even if an ID were reused later, the per-session X25519 keys differ, so old datagrams cannot decrypt. [V]
- **Cross-session data injection**: requires MasterKey + a fresh TLS exporter handshake for the lane; a lane can claim any live sid (see weakness W4). UDP packets are sid-bound by AEAD, so injection into another session requires that session cipher keys. [V]

### 10.3 Key rotation and forward secrecy

- Per session: fresh X25519 key pairs on both ends, fresh client/server nonces, fresh session ID, fresh AES-256-GCM keys. UDP keys therefore have per-session forward secrecy with respect to the long-term MasterKey: after the session, the ephemeral secrets are gone; recorded UDP cannot be decrypted with the MasterKey alone. [V] + reasoning
- There is **no in-session rekey/ratchet** and no MsgRekey; the UDP keys live for the whole transfer. A long single transfer uses one key pair. [V]
- The MasterKey is static configuration; rotating it requires reconfiguring/restarting both peers. No key IDs, no overlap window, no graceful rotation. [V]
- TLS session tickets use in-process ephemeral ticket keys (Go default), no persistence. [V?]
- Go does not zeroize the X25519 private keys or AEAD keys on session close (GC); a memory-disclosure attacker after the session may recover them. Standard Go limitation. [V?]

### 10.4 Weaknesses and recommendations

| # | Severity | Finding | Evidence | Recommendation for the sing-box port |
| ---: | :--- | :--- | :--- | :--- |
| W1 | Medium | Fixed Argon2id salt (SHA-256("OpenFIR-v1.0-Argon2id-MasterSalt")) and fixed HKDF salts. Identical passphrases across deployments derive identical MasterKeys; precomputation/rainbow tables possible. | security.go:71-72,81 | Generate a random per-inbound salt or use a stored salt:/base64 secret format; at minimum document and migrate. |
| W2 | Medium-High | With the default -verify-ca=false, a client accepts any server certificate, then sends a proof computed from the PSK. An active MITM can therefore harvest one client proof and run an offline dictionary attack on pass: secrets (Argon2id 32 MiB, t=2, p=2 is the only cost). | security.go:141-148; default flag cmd/openfir/main.go:31; security.go:182-195 | Prefer 256-bit hex secrets by default; if passphrases are allowed, raise Argon2 parameters and/or require CA validation or a pinned server public key. |
| W3 | Medium | No server identity binding beyond the PSK (no pinning of the server certificate/public key). The server proof is the only identity check. Acceptable for a PSK model, but it means any holder of the secret can impersonate the server and decrypt all traffic. | security.go:116-148 | If a stronger identity is desired, add cert pinning or a signature over the server X25519 key by a long-term identity key. |
| W4 | Low-Medium | Data-lane proof does not cover the session ID and is not bound to the control session TLS exporter. Any MasterKey holder can attach a lane to any live sid. In a single-PSK deployment all peers are equivalent anyway; in a multi-user adaptation this is a cross-session injection vector (blocks fail hash checks, but can disrupt transfers and occupy resources). | client.go:194-213; server.go:272-294 | New framing: HMAC over sid + control-session EKM + lane nonce, or derive per-session subkeys from the control session exporter. |
| W5 | Low-Medium | Server adopts peerUDP from the last authenticated datagram and uses it as the Pull destination. A key holder (or a NAT rebinding) can redirect the UDP flow; no binding of the UDP 5-tuple to the control connection. | server.go:76-87,480 | Bind peer address at probe time only, or verify it against the control connection address and allow explicit re-binding messages. |
| W6 | Low | Unauthenticated pre-auth work: any TCP client can force a TLS handshake + 81-byte read (10 s deadline), and any UDP packet causes a session lookup and (on header match) an AEAD attempt. MaxSessions is enforced only after PSK auth. There is no pre-auth rate limiting. | server.go:235-249,258,324-329,465-479 | Reuse sing-box accept/rate limiting; consider a pre-auth token or a stateless-cookie style handshake. |
| W7 | Low-Medium | CAS/resume reply is a hash-presence oracle: MsgCASReply tells the sender whether the receiver already holds a block with a specific BLAKE2b-256 hash. A malicious sender can confirm whether known plaintext blocks exist in the receiver root directory (and, via state 2, whether a previous interrupted upload of a given name+size exists). | transfer.go:1399-1442; storage.go:363-373 | File-transfer-specific; irrelevant if the app layer is replaced. If kept, rate-limit/mix CAS replies or require an authenticated per-transfer capability. |
| W8 | Low | CtrlChannel.Send does not enforce the 4 MiB receive cap; a peer can send a length the receiver rejects, causing a hard error at the receiver. Not a memory issue because the receiver checks the cap before allocating. | wire.go:74-89 vs 96-99 | Enforce on both sides. |
| W9 | Low | On auth failure the server writes one 0x00 byte and closes, but the client tries to read 87 bytes, so the client surfaces a read error instead of a clean auth error. | server.go:314-316; client.go:151-159 | Return a well-formed failure status. |
| W10 | Low | No ALPN/version check in application code (see section 2); a client that omits ALPN is accepted. No downgrade is possible today because there is only one framing, but a future version must enforce ALPN/version explicitly. | server.go:252-302 | New protocol version must check NegotiatedProtocol and a version field. |
| W11 | Low | No keepalive or idle timeout; a half-open session is detected only by TCP/OS timeouts or stall heuristics. Server sessions are removed only when the control handler returns. | server.go:345-350 | Add idle/heartbeat handling. |
| W12 | Low | Directory extraction parser does not consume the declared size for directory entries (fSize is validated against bundle bounds but not skipped for dir entries). Sender never emits this, but a malicious peer could desynchronise the parser; extraction paths are still validated, so traversal is not possible. | storage.go:279-297 | Fix if ever reusing the directory bundle. |
| W13 | Info | Documentation vs code: README says 33 bytes UDP overhead; actual per-datagram overhead is 57 bytes (data) / 64 bytes (parity) because of the FEC and slice headers. README says RFC 5705 while the API used is the TLS 1.3 exporter (RFC 8446 section 7.5). | README.md:184-192; fec.go:353-362, wire.go:56; security.go:183 | Do not port the doc claims; use the byte layouts in this report. |

### 10.5 Answers to the specific security questions

| Question | Answer |
| :--- | :--- |
| What authentication binds the shared secret to the handshake? | HMAC-SHA256 keyed by the PSK over the TLS 1.3 exported keying material (label EXPORTER-OpenFIR-v1-ChannelBind, 32 bytes) plus a random 16-byte nonce and a role string. Both directions prove independently. |
| Is there forward secrecy on UDP keys? | Yes, per session: UDP keys are HKDF(MasterKey + X25519 ephemeral shared secret, sid); the X25519 secrets are per-session and never sent. The long-term PSK is not used directly as the data key. No in-session rotation. |
| Can sequence numbers be reused? | Not within a session (monotonic 64-bit atomic counter starting at 1, per direction per cipher). Across sessions the keys differ, so sequence reuse is harmless. |
| Is control unauthenticated? | After the PSK proof, control is protected by TLS 1.3 only (no extra per-message MAC). Before the proof, only the fixed 81/87-byte hellos are accepted. |
| Can a session be fixed or hijacked? | Session ID is server-generated random and collision-checked; UDP packets are AEAD-bound to the session keys; data lanes need a fresh PSK/exporter proof. Residual risk is W4/W5 (same-PSK actors and peer address update). |
| Is there an authentication downgrade? | There is no negotiable auth mode, so no downgrade flag; the only choice is verify-ca (client local), which does not affect the PSK proof. |
| Are keys rotated? | Only by opening a new session/transfer. No rekey message, no master-key rotation support. |

---

## 11. Documentation vs code discrepancies (do not trust the prose)

| Claim | Reality | Evidence |
| :--- | :--- | :--- |
| "33 bytes total UDP overhead" | 33 = 17 AAD + 16 tag, but each datagram also carries a 7-byte FEC group header and a 17-byte slice header => 57 bytes data / 64 bytes parity overhead before IP/UDP. | README.md:184-192; wire.go:56,367-394; fec.go:353-362 |
| "RFC 5705 ExportKeyingMaterial" | Correct API name is RFC 8446 section 7.5 exported keying material for TLS 1.3; Go API ConnectionState.ExportKeyingMaterial. | security.go:179-195 |
| "0 wire payload bytes" for zero blocks | True for block payload, but still a MsgZeroBlock control message and an ACK are sent. | wire.go:40; transfer.go:829-841 |
| "100% wire-compatible v1.0 <-> v2.0" | Consistent with source (no version field, protocol unchanged), but cannot be verified because no v1 source or spec is present in the repo. | RELEASE_NOTES_v2.0.0.md:15 [?] |
| "Single port for TCP and UDP" | Normally true; if the same-port UDP bind fails, the server advertises an ephemeral UDP port inside the TLS hello, or disables UDP (port 0). | server.go:151-165; client.go:165,218 |
| "Enterprise mutual auth" | PSK-based mutual auth, no client certificates, no per-user identities/ACLs. | security.go:116-206 |
| "Linux GSO/GRO" | Linux-only acceleration; other platforms use per-packet send/recv with the same wire format. | netio/* |

---

## 12. Open questions / unverified

1. [V?] Whether crypto/tls server accepts a client that omits ALPN despite NextProtos being set (believed yes). The application code does not check, and the README presents ALPN as mandatory. Verify with a small test if this matters for the sing-box port.
2. [V?] Exact behaviour of ExportKeyingMaterial when the control connection is provided by sing-box/uTLS rather than crypto/tls; this determines whether the PSK-proof mechanism is portable into sing-box unchanged (section 8.4).
3. [?] Actual throughput/latency of the hybrid scheduler on real WANs (the repo only has a local chaos simulator). The stop-and-wait CAS batch is a structural limit regardless: throughput <= 32 blocks / RTT.
4. [V?] Whether net.UDPConn.WriteMsgUDP with UDP_SEGMENT and a mixed-size batch is accepted on all Linux drivers; the code falls back permanently on the first error, so functionally safe.
5. [?] Whether the README/CI claim of v1.0 wire compatibility holds; no v1 tag or spec file is present in this snapshot.
6. [V?] Whether the ephemeral self-signed server certificate (regenerated at each start) can ever pass -verify-ca=true; it cannot unless the operator supplies a real cert.

---

## 13. Citation index (main facts)

| Topic | File:lines |
| :--- | :--- |
| protocol constants (flags, messages, sizes) | internal/engine/wire.go:17-59 |
| control framing | internal/engine/wire.go:65-110 |
| TCP block framing | internal/engine/wire.go:116-151 |
| message codecs | internal/engine/wire.go:157-394 |
| TLS configs | internal/security/security.go:108-177 |
| exporter PSK proof | internal/security/security.go:179-206 |
| replay window | internal/security/security.go:212-283 |
| UDP AEAD cipher + key schedule | internal/security/security.go:285-426 |
| secret formats / KDF | internal/security/security.go:54-106 |
| client session setup | internal/engine/client.go:104-293 |
| client Push/Pull | internal/engine/client.go:296-415 |
| server config/defaults/listeners | internal/engine/server.go:27-196 |
| server accept/kind dispatch | internal/engine/server.go:252-302 |
| server auth + srvHello | internal/engine/server.go:304-369 |
| server TransferReq dispatch | internal/engine/server.go:374-457 |
| server UDP read loop / probe echo | internal/engine/server.go:459-508 |
| sender engine | internal/engine/transfer.go:89-966 |
| receiver engine | internal/engine/transfer.go:1002-1520 |
| receiver commit/ACK/NACK | internal/engine/transfer.go:1045-1106 |
| receiver feedback loop | internal/engine/transfer.go:1230-1306 |
| FEC arithmetic/encoder/decoder | internal/fec/fec.go:12-568 |
| CC / pacing / OWD tracker | internal/cc/cc.go:11-419 |
| compression encodings | internal/compress/compress.go:15-108 |
| CDC chunker / Merkle / CAS | internal/cdc/cdc.go:18-531 |
| directory extent / staging / extraction | internal/storage/storage.go:23-580 |
| GSO/GRO/socket tuning | internal/netio/udp_linux.go:17-168; udp_windows.go:11-73; udp_other.go:8-57 |
| CLI flags | cmd/openfir/main.go:26-46 |
| C ABI config | include/openfir.h:22-80 |
| documented wire spec | README.md:179-193 |
| tests proving wire behaviour | internal/security/security_test.go:42-104; internal/engine/engine_test.go:28-482 |

---

## Appendix A: complete constant / label reference

| Name | Value | File:line |
| :--- | :--- | :--- |
| ALPN | openfir/1 | security.go:34 |
| UDP magic | 4F 46 31 01 | security.go:47 |
| UDP header size / tag / overhead | 17 / 16 / 33 | security.go:39-41 |
| replay window | 256 words, 16,384 bits | security.go:42-43 |
| exporter label | EXPORTER-OpenFIR-v1-ChannelBind | security.go:183 |
| auth HMAC prefix | OpenFIR-v1-Auth- | security.go:188 |
| auth roles | client, server, data-lane | client.go:135,161,194; server.go:281,313,354 |
| HKDF infos (UDP) | OpenFIR-v1-UDP-{C2S,S2C}-{Key,Salt} | security.go:324-327 |
| hex secret HKDF salt/info | OpenFIR-v1.0-Hex-Salt / OpenFIR-v1.0-MasterKey | security.go:81 |
| Argon2id salt input | OpenFIR-v1.0-Argon2id-MasterSalt (SHA-256 of it) | security.go:71; params security.go:72 |
| Argon2id params | time=2, memory=32*1024 KiB, threads=2, keyLen=32 | security.go:72 |
| connection kinds | 0x01 control, 0x02 data lane | wire.go:28-29 |
| modes | 0x01 push, 0x02 pull | wire.go:32-33 |
| UDP flags | 0x01 probe, 0x02 probe-ack, 0x03 data, 0x04 parity | wire.go:48-52 |
| slice payload / header | 1200 / 17 | wire.go:55-56 |
| control body cap | 4 MiB | wire.go:57 |
| TCP block cap | 2 MiB | wire.go:58 |
| FEC D/P limits | default 16, max 32 data, max 16 parity, max shard 1400 B, poly 0x11D | fec.go:12-20 |
| CDC geometry | 16/48/256 KiB, 48-byte window, poly 0x003614c8012bce63, 15-bit mask | cdc.go:22-34 |
| Merkle domain bytes | leaf 0x00, node 0x01, empty root = hash of OpenFIR-v1-Empty-Merkle-Root | cdc.go:238-254,270-273 |
| directory entry magic / state magic | OFE1 / OFS1 | storage.go:29-30 |
| encodings | 0 raw, 1 deflate, 2 zero | compress.go:15-19 |
| CC constants | init 4, min 0.5, max 1000 MiB/s, queue target 15 ms, burst 32KiB..256KiB, SRTT 60 ms | cc.go:11-20 |
| Kalman params | P=0.05, Q=0.002, R=0.04, g gate (-1.5,3.0) | cc.go:49-51,96 |
| FEC adaptive formula | ceil(1.5 * loss/(1-loss) * D) + 1 if loss >= 5% | fec.go:276-293 |
| server defaults | listen :9900, root ./openfir_data, max 256 GiB, 64 sessions | server.go:128-139 |
| client defaults | auto, 4 TCP lanes, init 4 MiB/s, max 1000 MiB/s, parity 8 | client.go:46-66 |

## Appendix B: hex cheat sheet

~~~
Control conn after TLS:
  01 <nonce:16> <x25519pub:32> <hmac:32>                     client hello (81 B)
  01 <sid:4> <nonce:16> <x25519pub:32> <hmac:32> <udpport:2>  server hello (87 B)

Data lane conn after TLS:
  02 <sid:4> <nonce:16> <hmac:32>                            attach (53 B)
  01                                                         ready ACK (1 B)

Control frame:   <type:1> <len:4 BE> <body:len>
TCP block frame: <blockIdx:4> <encoding:1> <wireLen:4> <payload>
UDP datagram:    <4F 46 31 01> <flags:1> <sid:4> <seq:8>  AES-256-GCM(payload) <tag:16>
UDP payload:     <groupID:4> <D:1> <P:1> <shardIdx:1> [slice frame | parity bytes]
Slice frame:     <blockIdx:4> <encoding:1> <sliceIdx:2> <totalSlices:2> <sendNano:8> <data<=1200>
Fin:             <totalBlocks:4> <merkleRoot:32>
FinAck:          <verified:1> <extractedItems:4> <errLen:2> <err>
~~~

End of report.

# sing-box connection / transport layer & single-port TCP+UDP feasibility

**Researcher:** sb-conn (task-2)
**Repo under study:** C:\Users\Administrator\Workspace\Go\sing-box — v1.14.6-74-gd542d013 (HEAD d542d013), go.mod go 1.26.11
**Upstream protocol studied for requirements only:** C:\Users\Administrator\Workspace\Go\openfir (read-only)
**Deliverable:** this file. No source file of either repo was modified.
**Method:** full reads of the cited files plus targeted greps. No build was possible in this environment (no Go toolchain on PATH; module cache is older than go.mod pins — see "Validity caveats").

---

## 0. Executive answers

| # | Question | Answer (short) |
|---|----------|----------------|
| 1 | What are the real connection abstractions? | There is **no** <code>adapter.Connection</code>, <code>adapter.PacketConnection</code>, <code>adapter.ConnEx</code>, <code>adapter.PacketConnEx</code> or <code>adapter.Multiplexer</code> in this checkout. Connections are plain <code>net.Conn</code> and <code>N.PacketConn</code> (from <code>github.com/sagernet/sing/common/network</code>); "Ex" exists only as *method* names (<code>NewConnectionEx</code>, <code>RouteConnectionEx</code>, <code>N.TCPConnectionHandlerEx</code>). Multiplexing = <code>github.com/sagernet/sing-mux</code> wrapped by <code>common/mux</code>. See §2. |
| 2 | How does an inbound hand connections to the router? | <code>router.RouteConnectionEx(ctx, conn, metadata, onClose)</code> and <code>router.RoutePacketConnectionEx(...)</code>; the router performs detour, sniff, rule matching, DNS resolve, outbound chain resolution, tracker hooks, then either calls the final outbound's own <code>NewConnection</code> (if it implements <code>adapter.ConnectionHandler</code>) or <code>ConnectionManager.NewConnection</code>, which dials and copies. See §2.4/§2.5. |
| 3 | How do outbounds dial? | They implement <code>adapter.Outbound</code> = Type/Tag/Network/Dependencies + <code>N.Dialer</code> (<code>DialContext(ctx, network, M.Socksaddr)</code>, <code>ListenPacket(ctx, M.Socksaddr)</code>). They build transport with <code>common/dialer.New*</code> (detour/TFO/netns/bind/network-strategy aware) and <code>common/tls</code>. See §2.6. |
| 4 | Can **one** sing-box inbound own **both** a TCP listener and a UDP socket on the **same port**? | **YES.** This is already done by several inbounds and is the natural shape of <code>common/listener.Listener</code>: one <code>ListenOptions</code> (single <code>listen_port</code>) can bind TCP and UDP; shadowsocks (default network = tcp+udp), naive (TLS/HTTP2 TCP + HTTP/3 QUIC UDP, same <code>tls.ServerConfig</code>), http with <code>version: [1,2,3]</code>, masque server and vless with QUIC transport all do it. There is no registry-level port-conflict check; TCP and UDP port namespaces are independent at the OS level. See §4. |
| 5 | Is TLS reuse adequate for OpenFIR (ALPN openfir/1, TLS 1.3-only, optional client cert, RFC 5705 exporter)? | **YES** on the standard Go TLS path: ALPN, min/max version, inbound client-auth with client CA or pinned SHA-256, outbound client cert/key, NTP-corrected time, certificate provider/ACME are all supported by <code>option.InboundTLSOptions</code> / <code>option.OutboundTLSOptions</code> + <code>common/tls</code>. The RFC 5705 exporter is reachable via <code>conn.ConnectionState().ExportKeyingMaterial(...)</code> on the <code>aTLS.Conn</code> returned by <code>tls.ServerHandshake</code> / <code>tls.ClientHandshake</code>. Caveat: **do not enable REALITY/uTLS** for the exporter-bearing session, because sing-box's REALITY/uTLS wrappers rebuild a <code>crypto/tls.ConnectionState</code> without the unexported EKM closure. See §5. |
| 6 | Is there shared UDP batch/GSO code OpenFIR can reuse? | Partial. Reuse: <code>common/listener</code> UDP bind + <code>bufio.CreatePacketBatchReadWaiter</code> / <code>bufio.NewPacketBatchWriter</code> (recvmmsg/sendmmsg batching), <code>N.PacketBatchWriter</code>, <code>control.UDPSocketBuffer</code> (8 MiB), <code>buf.Buffer</code> pools. **Not** available as a reusable public helper: UDP GSO/GRO (it lives inside the <code>sagernet/quic-go</code> fork's private sys_conn layer; <code>sing-quic</code> only exposes QUIC-level options). OpenFIR's own <code>internal/netio</code> GSO code must be ported. See §6. |
| 7 | How does sing-box multiplex streams? | <code>sing-mux</code> (<code>common/mux</code>): protocol preface (smux/yamux/h2mux) + one abstract session + per-stream <code>StreamRequest</code> header (network flag + SOCKS address). Inbounds wrap the router (<code>common/mux.NewRouterWithOptions</code>) and intercept a magic destination FQDN. Protocol-native multiplexing examples: anytls session pool, hysteria2 QUIC streams + HTTP/3 frames, tuic QUIC streams, legacy trojan smux. Idiomatic approach for a new stream mux = client wrapper implementing <code>N.Dialer</code> + router wrapper implementing <code>adapter.ConnectionRouterEx</code>. See §7. |
| 8 | What must an inbound call for sniffing / destination override / DNS? | Nothing "special": fill <code>adapter.InboundContext</code> and call <code>RouteConnectionEx/RoutePacketConnectionEx</code>. Sniffing is a **route rule action** (<code>sniff</code>), DNS resolve is a rule action (<code>resolve</code>), destination override is a rule-action option (<code>override_address</code>/<code>override_port</code>). Route context is not a special struct on the wire; it is <code>adapter.InboundContext</code> stored in <code>context.Context</code> via <code>adapter.WithContext</code>/<code>ExtendContext</code>/<code>ContextFrom</code>. See §8. |

---

## 1. Validity caveats (read before relying on exact signatures)

1. **Repository state.** HEAD is d542d013 ("Add fork-only release workflow and trim default build tags"), <code>git describe</code> = v1.14.6-74-gd542d013, 3092 commits, clean tree.
2. **Module cache vs go.mod mismatch.** go.mod pins <code>github.com/sagernet/sing v0.9.7-0.20261127131308-bbcd8ecc42a3</code> and <code>github.com/sagernet/sing-quic v0.7.2-0.20261126024618-27f15a98d9c9</code>, but the only extracted modules on this machine are older:
   - C:\Users\Administrator\go\pkg\mod\github.com\sagernet\sing@v0.9.7-0.20261023115510-03a6cce64bf7
   - C:\Users\Administrator\go\pkg\mod\github.com\sagernet\sing-mux@v0.3.10-0.20260929204512-caf09fe32475
   - C:\Users\Administrator\go\pkg\mod\github.com\sagernet\quic-go@v0.61.0-sing-box-mod.12
   - workspace checkout C:\Users\Administrator\Workspace\Go\sing-quic (go.mod: sing v0.9.0-beta.4, quic-go v0.61.0-sing-box-mod.6; commit 497364e)
   Signatures from those files are cited with that caveat. The **sing-box side of every claim is from the repo itself** and is authoritative for this checkout. No Go toolchain is installed (<code>go</code> not on PATH; no C:\Program Files\Go), so nothing was compiled.
3. **No build tags were evaluated.** In particular <code>with_quic</code> gates hysteria2/tuic/HTTP3 (§4.5), <code>with_utls</code> gates REALITY, <code>badlinkname</code> gates the kTLS read-wait wrapper (§5.2), <code>with_naive_outbound</code> gates the naive outbound. "Trim default build tags" means not every protocol is compiled by default.
4. **The task brief's type names did not exist at any point in this repository's recorded history.** Verified negative greps (whole tree + <code>git log --all -S</code>):
   - <code>^type (Connection|PacketConnection|ConnEx|PacketConnEx|Multiplexer|Network) </code> → **0 matches** under adapter, route, common, protocol, transport.
   - <code>OnStarted</code> / <code>OnFatalError</code> / <code>SingLifecycle</code> → **0 matches** in the whole working tree and **0 matches** in <code>git log --all -S</code>.
   The brief's <code>adapter.StartState</code> survives as the final stage value (<code>StartStateStarted</code>), but there is no <code>OnStarted</code> callback; shutdown/fatal handling works through <code>StartStage</code>/<code>Scope</code> and returned errors (§2.1, §3.3).

---

## 2. Adapter connection types, in depth

### 2.1 Lifecycle: Start(stage, scope), not OnStarted

<code>adapter/lifecycle.go</code>:

~~~go
// adapter/lifecycle.go:22-36
type StartStage uint8
const (
	StartStateInitialize StartStage = iota
	StartStateStart
	StartStatePostStart
	StartStateStarted
)
// adapter/lifecycle.go:53-55
type Lifecycle interface {
	Start(stage StartStage, scope *Scope) error
}
~~~

<code>Scope</code> owns cancellation and reverse-order cleanups. Every component is started once per stage; cleanups are appended with <code>scope.Add(...)</code> and run in reverse on <code>Scope.Close()</code>:

~~~go
// adapter/lifecycle.go:91-126 (Scope.Start)
func (s *Scope) Start(name string, component Lifecycle, stage StartStage) error {
	...
	child, loaded := s.children[component]
	if !loaded {
		child = NewScope(s.ctx, s.logger)
		s.children[component] = child
		s.cleanups = append(s.cleanups, func() error { ... closeErr := child.Close() ... })
	}
	...
	err = component.Start(stage, child)
	...
}
// adapter/lifecycle.go:128-142 (Scope.Close: cancel, then reverse cleanup order)
for _, cleanup := range slices.Backward(cleanups) { ... }
~~~

Global stage order and failure policy are in <code>box.go</code>:

- <code>preStart()</code> runs <code>StartStateInitialize</code> for internal services, then network/dns/connection/router/outbound/endpoint/certificate-provider/**inbound**/service, then <code>StartStateStart</code> for outbound/dns-transport/network/connection/http-client/router/dns-router (<code>box.go:546-596</code>).
- <code>start()</code> runs <code>StartStateStart</code> for endpoint/certificate-provider/**inbound**/service (<code>box.go:616-624</code>), then PostStart, then Started (<code>box.go:625-663</code>).
- Any error from any Start returns to <code>Box.Start()</code>'s caller, and <code>Box.Start</code> calls <code>s.Close()</code> on error (<code>box.go:511-519</code>). **There is no per-inbound fatal-error channel**: a runtime listener failure closes that listener and logs; it does not stop the box. Startup bind failures abort the whole box.
- <code>Box.Close()</code> = <code>s.scope.Close()</code> (<code>box.go:666-668</code>), i.e. reverse-order cleanup of everything registered.

**Convention for an inbound:** return early for every stage except the one you need; register cleanups in acquisition order, e.g. <code>tlsConfig.Start()</code> → <code>scope.Add(tlsConfig.Close)</code>, then <code>listener.Start()</code> → <code>scope.Add(listener.Close)</code>, then service start → <code>scope.Add(service.Close)</code>.

### 2.2 Adapter-level handler interfaces

<code>adapter/handler.go</code> (35 lines) and <code>adapter/inbound.go</code>:

~~~go
// adapter/handler.go:12-30
type ConnectionHandler interface {
	NewConnection(ctx context.Context, conn net.Conn, metadata InboundContext, onClose N.CloseHandlerFunc)
}
type PacketHandler interface { NewPacket(buffer *buf.Buffer, source M.Socksaddr) }
type PacketBatchHandler interface { NewPacketBatch(buffers []*buf.Buffer, sources []M.Socksaddr) }
type OOBPacketHandler interface { NewPacket(buffer *buf.Buffer, oob []byte, source M.Socksaddr) }
type PacketConnectionHandler interface {
	NewPacketConnection(ctx context.Context, conn N.PacketConn, metadata InboundContext, onClose N.CloseHandlerFunc)
}
type UpstreamHandlerAdapter interface { N.TCPConnectionHandlerEx; N.UDPConnectionHandlerEx }
~~~

~~~go
// adapter/inbound.go:19-33
type Inbound interface { Lifecycle; Type() string; Tag() string }
type TCPInjectableInbound interface { Inbound; ConnectionHandler }
type UDPInjectableInbound interface { Inbound; PacketConnectionHandler }
~~~

The *InjectableInbound interfaces are the *inbound detour* mechanism (<code>route/route.go:69-87</code>, <code>237-256</code>): a route rule can redirect a connection into another inbound's handler instead of an outbound.

<code>UpstreamHandlerAdapter</code> = the NewConnectionEx-style pair used by protocol libraries (sing-vmess, sing-anytls, hysteria2, tuic, masque, tun, ...). Helper constructors in <code>adapter/upstream.go</code>:

| Constructor | Location | Behaviour |
|---|---|---|
| NewUpstreamHandler(metadata, connHandler, packetHandler) | adapter/upstream.go:16-56 | copies a fixed InboundContext, overwrites Source/Destination when the protocol reports them |
| NewUpstreamContextHandler(connHandler, packetHandler) | adapter/upstream.go:65-95 | takes/extends the InboundContext already present in ctx (ExtendContext) |
| NewRouteHandler(metadata, router) | adapter/upstream.go:97-132 | directly routes to a ConnectionRouterEx |
| NewRouteContextHandler(router) | adapter/upstream.go:134-167 | routes with metadata from ctx |

### 2.3 The actual connection types (from github.com/sagernet/sing/common/network)

Source (cached module, see §1.2): .../sing@v0.9.7-0.20261023115510-03a6cce64bf7/common/network/.

**Stream connections are net.Conn.** No sing-box wrapper interface is required. Optional extension interfaces are discovered by type assertion / <code>common.Cast</code>:

~~~go
// .../common/network/conn.go:15-72
type AbstractConn interface { Close; LocalAddr; RemoteAddr; SetDeadline; SetReadDeadline; SetWriteDeadline }
type PacketReader interface { ReadPacket(buffer *buf.Buffer) (destination M.Socksaddr, err error) }
type PacketWriter interface { WritePacket(buffer *buf.Buffer, destination M.Socksaddr) error }
type PacketConn interface { PacketReader; PacketWriter; Close; LocalAddr; SetDeadline; SetReadDeadline; SetWriteDeadline }
type ExtendedReader interface { io.Reader; ReadBuffer(buffer *buf.Buffer) error }
type ExtendedWriter interface { io.Writer; WriteBuffer(buffer *buf.Buffer) error }
type ExtendedConn interface { ExtendedReader; ExtendedWriter; net.Conn }
~~~

**Packet connections are N.PacketConn** (datagram-oriented in-memory conn: each side supplies the destination Socksaddr). Note there is no RemoteAddr on PacketConn; capture the peer from the read result instead.

**Handler-ex interfaces** (what protocol libraries call back into):

~~~go
// .../common/network/conn.go:105-140
type TCPConnectionHandlerEx interface {
	NewConnectionEx(ctx context.Context, conn net.Conn, source M.Socksaddr, destination M.Socksaddr, onClose CloseHandlerFunc)
}
type UDPConnectionHandlerEx interface {
	NewPacketConnectionEx(ctx context.Context, conn PacketConn, source M.Socksaddr, destination M.Socksaddr, onClose CloseHandlerFunc)
}
type CloseHandlerFunc = func(it error)
// .../common/network/conn.go:76-96
func AppendClose(parent, onClose CloseHandlerFunc) CloseHandlerFunc
func OnceClose(onClose CloseHandlerFunc) CloseHandlerFunc
~~~

**Read/write semantics.**

| Aspect | Stream (net.Conn) | Packet (N.PacketConn) |
|---|---|---|
| Read | standard Read([]byte); may be fast-pathed by N.ReadWaiter / ExtendedReader.ReadBuffer(*buf.Buffer) | ReadPacket(buffer *buf.Buffer) (M.Socksaddr, error); callee fills and Truncate(n)s the caller-owned buffer, returns source/destination address |
| Write | standard Write([]byte); may be fast-pathed by N.VectorisedWriter / ExtendedWriter.WriteBuffer | WritePacket(buffer *buf.Buffer, destination M.Socksaddr) error; **buffer ownership transfers to the callee**, which must Release() it. Evidence: .../common/bufio/conn.go:78-81 defer buffer.Release(); packet_batch.go:73-88 calls buffer.Leak() (disown without freeing) when the writer errored, then releases the rest of the batch |
| Close | Close(); half-close is optional: N.WriteCloser / CloseWrite() is probed by the router (route/conn.go:334-343) and by N.CloseWrite (.../common/network/duplex.go:22-29) | Close() only |
| Deadline | full set, used by sniffing/handshake | interface includes all three Set*Deadline; router wraps via bufio/deadline when the impl needs it (route/route.go:103-105,263-265) |
| Close notification | onClose N.CloseHandlerFunc; should be called exactly once (use N.OnceClose) | same |
| Tracked variants | ConnectionManager.TrackConn returns a tracked net.Conn with splice Detach() (route/conn.go:85-95,501-542) | TrackPacketConn (route/conn.go:97-107,544-585) |

**Handshake signalling** (.../common/network/handshake.go): a conn may implement HandshakeFailure(err) error, ConnHandshakeSuccess(net.Conn) error, PacketConnHandshakeSuccess(net.PacketConn) error. The router calls N.ReportConnHandshakeSuccess(conn, remoteConn) after dialing (route/conn.go:139) and N.CloseOnHandshakeFailure(conn, onClose, err) on any failure. **An inbound/protocol that sends a protocol-level handshake response must implement one of these** (e.g. hysteria2's serverConn implements HandshakeFailure / HandshakeSuccess in C:\Users\Administrator\Workspace\Go\sing-quic\hysteria2\service.go:393-411).

**Early/server-first connections**: N.EarlyReader / N.EarlyWriter (old: NeedHandshake()) let the router push the first payload from source to destination before starting the copy loops. The router implements this in route/conn.go:369-436 (kickWriteHandshake, using N.CachedReader.ReadCached() to consume bytes already peeked by sniffing).

**Buffer contract** (github.com/sagernet/sing/common/buf):
- buf.New() = pooled BufferSize; buf.NewPacket() = pooled UDPBufferSize; buf.NewSize(n) for exact size (.../common/buf/buffer.go:24-56).
- Refcounted: IncRef/DecRef/Release (buffer.go:292-300). bufio.NewCachedConn inc-refs the cached buffer (.../common/bufio/cache.go:19-25).
- Region API: FreeBytes/Truncate/Extend/ExtendHeader/Resize/Reserve/OverCap/Start/Len/FreeLen — used everywhere for headroom (splice/offload, sniffing, padding).

**Buffered reader/writer reality:** <code>common/bufio</code> is **not** <code>bufio.Reader</code>. It is a library of connection adapters. Key constructors (cached sing module; stable API):

| Function | Location | Purpose |
|---|---|---|
| NewPacketConn(net.PacketConn) N.NetPacketConn | bufio/conn.go:15-23 | wraps *net.UDPConn into ExtendedUDPConn implementing ReadPacket/WritePacket |
| NewExtendedConn(net.Conn) | bufio/conn.go:230-239 | adds ReadBuffer/WriteBuffer |
| NewCachedConn(net.Conn, *buf.Buffer) | bufio/cache.go:19-92 | re-inject sniffed bytes; ReadCached() for "early conn" |
| NewCachedPacketConn | bufio/cache.go:172-231 | same for packets |
| CreateReadWaiter / CreatePacketReadWaiter / CreatePacketBatchReadWaiter | bufio/wait.go:15-126 | discovers syscall-level (recvmsg/recvmmsg) readers |
| CreatePacketBatchWriter / NewPacketBatchWriter | bufio/packet_batch.go:12-67 | discovers sendmmsg writer, else per-packet fallback |
| NewVectorisedWriter | bufio/vectorised.go:16-63 | writev/sendmsg discovery |
| deadline.NewConn / deadline.NeedAdditionalReadDeadline | .../common/bufio/deadline | adds deadlines to conns that do not support them |
| NAT conns (NewNATPacketConn, NewDestinationNATPacketConn, NewUnidirectionalNATPacketConn, NewBindPacketConn) | bufio/nat.go, bufio/bind.go | destination rewriting / connected UDP semantics |

The stdlib <code>bufio.Reader</code> is used only at a few handshake sites (e.g. protocol/socks/inbound.go:4,76); for TLS peeking, sing-box uses its own <code>transport/http.Reader</code> (Peek/isHTTP2Preface, transport/http/server.go:83-95, protocol/mixed/inbound.go:118-128).

**ReadWaiter / batch interfaces** (.../common/network/direct.go):

~~~go
// direct.go:16-23
type ReadWaitOptions struct { FrontHeadroom, RearHeadroom, MTU, ReadOverhead int; IncreaseBuffer bool; BatchSize int }
// direct.go:121-164
type ReadWaiter interface { ReadWaitable; WaitReadBuffer() (*buf.Buffer, error) }
type PacketReadWaiter interface { ReadWaitable; WaitReadPacket() (*buf.Buffer, M.Socksaddr, error) }
type PacketBatchReadWaiter interface { ReadWaitable; WaitReadPackets() ([]*buf.Buffer, []M.Socksaddr, error) }
type ConnectedPacketBatchReadWaiter interface { ReadWaitable; WaitReadConnectedPackets() ([]*buf.Buffer, M.Socksaddr, error) }
~~~

### 2.4 Inbound to router handoff

<code>adapter.Router</code> (adapter/router.go:17-30) embeds <code>ConnectionRouterEx</code>:

~~~go
// adapter/router.go:108-112
type ConnectionRouterEx interface {
	ConnectionRouter
	RouteConnectionEx(ctx context.Context, conn net.Conn, metadata InboundContext, onClose N.CloseHandlerFunc)
	RoutePacketConnectionEx(ctx context.Context, conn N.PacketConn, metadata InboundContext, onClose N.CloseHandlerFunc)
}
~~~

Canonical inbound handler pattern (all protocols repeat it; protocol/mixed/inbound.go:146-181):

~~~go
func (h *Inbound) newUserConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	metadata.Inbound = h.Tag()
	metadata.InboundType = h.Type()
	metadata.User = user
	h.router.RouteConnectionEx(ctx, conn, metadata, onClose)
}
func (h *Inbound) streamUserPacketConnection(ctx context.Context, conn N.PacketConn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	metadata.Inbound = h.Tag()
	metadata.InboundType = h.Type()
	metadata.OriginDestination = M.SocksaddrFromNet(conn.LocalAddr()).Unwrap()
	h.router.RoutePacketConnectionEx(ctx, conn, metadata, onClose)
}
~~~

Almost every inbound wraps the router with <code>uot.NewRouter(router, logger)</code> first (common/uot/router.go:23-86) to support UoT (UDP-over-TCP magic address); that wrapper intercepts uot.MagicAddress and converts a stream to an N.PacketConn via uot.NewConn.

### 2.5 What the router does with the connection (route/route.go)

<code>RouteConnectionEx</code> (route/route.go:56-66) → <code>routeConnection</code> (68-173):

1. Inbound detour injection if metadata.InboundDetour is set: pick <code>adapter.TCPInjectableInbound</code> from the inbound manager and call its NewConnection (70-87).
2. Reject deprecated global mux/UoT magic destinations (89-98).
3. TUN DNS hijack shortcut (99-102).
4. Optional deadline.NewConn (103-105).
5. <code>matchRule(ctx,&metadata,conn,nil)</code> (106) — this does *all* sniffing and resolve actions (see §8).
6. Apply rule action: route / bypass / reject / hijack-dns (111-147).
7. <code>resolveOutbound</code> walks outbound groups and checks <code>outbound.Network()</code> (148-152, 175-192).
8. Re-inject bytes sniffing consumed: <code>conn = bufio.NewCachedConn(conn, buffer)</code> (153-155).
9. Set metadata.RouteRule/RouteOutbound/OutboundChain, run ConnectionTracker.RoutedConnection hooks, set interrupt context, register group interrupts (156-165).
10. Dispatch: if the final outbound implements <code>adapter.ConnectionHandler</code> → <code>outboundHandler.NewConnection(...)</code>; else <code>r.connection.NewConnection(ctx, outbound, conn, metadata, onClose)</code> (166-171).

The UDP path is symmetric (route/route.go:225-334), with packet bytes re-injected via <code>bufio.NewCachedPacketConn</code> (310-313).

<code>ConnectionManager.NewConnection</code> (route/conn.go:109-189) is the default outbound executor:

- dial with ParallelNetworkDialer.DialParallelNetwork / N.DialSerial / this.DialContext (115-121), where <code>this</code> is the selected <code>adapter.Outbound</code> (an N.Dialer);
- report handshake success (139);
- try zero-copy splice for TUN (147-159; route/splice.go:128); otherwise optional TLS-fragment (161-162) and TLS-spoof wrappers (163-173);
- run kickWriteHandshake for server-first protocols, then two copy goroutines (174-188); close/unwrap/onClose bookkeeping in finishConnectionCopy (329-367), using bufio.CopyWithIncreateBuffer / bufio.CopyPacket (325, 439);
- the connection manager also tracks live conns for CloseAll on shutdown (adapter/connections.go:10-18; route/conn.go:53-107).

### 2.6 Outbound dialing

<code>adapter.Outbound</code> (adapter/outbound.go:15-21):

~~~go
type Outbound interface {
	Type() string
	Tag() string
	Network() []string
	Dependencies() []string
	N.Dialer // DialContext(ctx, network string, destination M.Socksaddr) (net.Conn, error)
	         // ListenPacket(ctx, destination M.Socksaddr) (net.PacketConn, error)
}
~~~

Optional capability interfaces (all in adapter/outbound.go):

| Interface | Lines | Meaning |
|---|---|---|
| OutboundWithPreferredRoutes | 23-27 | PreferredDomain/PreferredAddress hints for DNS/fakeip |
| OutboundWithMultiplex | 29-32 | native mux support; if true no sing-mux wrapper needed |
| FlowOutbound | 34-38 | direct flow fastpath (tun/wireguard/masque etc.) |
| IdleConnectionKeeper | 53-56 | SetKeepIdleConnections / CloseIdleConnections (used by urltest) |
| Endpoint | adapter/endpoint.go:10-16 | outbound that is also a listening endpoint |

Dialer construction (common/dialer/dialer.go):

~~~go
// common/dialer/dialer.go:40-102
func NewWithOptions(options Options) (N.Dialer, error) {
	// Detour != ""    -> NewDetour(outboundManager, tag, ...)
	// DefaultOutbound -> NewDefaultOutboundDetour(...)
	// else            -> NewDefault(ctx, dialOptions)
	// then wrap with NewResolveDialer(...) if remote is a domain and requested
}
// common/dialer/dialer.go:148-156
type ParallelNetworkDialer interface { N.Dialer; DialParallelNetwork(...); ListenSerialNetworkPacket(...) }
type PacketDialerWithDestination interface { ListenPacketWithDestination(ctx, dest) (net.PacketConn, netip.Addr, error) }
~~~

<code>NewDefault</code> (common/dialer/default.go:61-272) builds net.Dialer/net.ListenConfig with: socket buffer 8 MiB (control.UDPSocketBuffer(listener.UDPSocketBufferSize()), lines 83-85), bind_interface (+ interface-follow callback), routing mark, auto-detect/protect hooks, TFO via tfo.Dialer (245-246), keepalive, UDP fragment, netns, IPv4/IPv6 bind addresses, UoT hooks. DialContext = 290-329, ListenPacket = 391-415, conn tracking/attribution = 490-615. <code>ResolveDialer</code> (common/dialer/resolve.go:27-149) resolves domains through the DNS router (QueryOptions exposed for ECH etc.).

Detour dialer: common/dialer/detour.go:29-99 — lazily resolves outboundManager.Outbound(tag) or the default outbound and forwards DialContext/ListenPacket. This is what makes detour/outbound options work without import cycles.

Reference outbound implementations:
- TLS stream transport: anytls (protocol/anytls/outbound.go:57-79: tls.NewClientWithOptions then tls.NewDialer(dialer, tlsConfig)), trojan (protocol/trojan/outbound.go:60), vless/vmess/shadowsocks (protocol/*/outbound.go:5x-6x).
- QUIC transport: tuic (protocol/tuic/outbound.go:46-107), hysteria2 (protocol/hysteria2/outbound.go:49-150+), hysteria (protocol/hysteria/outbound.go:46).
- Mux wiring: shadowsocks protocol/shadowsocks/outbound.go:46-84, 86-131 (build mux.NewClientWithOptions((*shadowsocksDialer)(h), ...), then DialContext/ListenPacket delegate to it).

### 2.7 Which inbound receives the connection: shortcut handlers

Some outbounds/endpoints themselves implement <code>adapter.ConnectionHandler</code> / <code>PacketConnectionHandler</code> and are called **directly** by the router (no extra dial):

- masque server endpoint (protocol/masque/server.go:36-42, 196-207, 277-283),
- tun inbound (protocol/tun/inbound.go:671-707),
- openvpn/openconnect/wireguard/tailscale endpoints (e.g. protocol/wireguard/endpoint.go:258-299).

This is the idiomatic pattern for a server-side inbound whose data path is a custom framed stream over a shared listener/QUIC session: the session demultiplexer calls <code>router.RouteConnectionEx</code> / <code>RoutePacketConnectionEx</code> for every logical stream/packet-conn (seen in hysteria2 inbound NewConnectionEx/NewPacketConnectionEx, protocol/hysteria2/inbound.go:227-269; tuic analogous).

---

## 3. Listener lifecycle

### 3.1 common/listener.Listener — the one object that owns sockets

common/listener/listener.go:28-85:

~~~go
type Listener struct {
	ctx       context.Context
	logger    logger.ContextLogger
	network   []string          // N.NetworkTCP / N.NetworkUDP
	listenOptions option.ListenOptions
	connHandler   adapter.ConnectionHandler
	packetHandler adapter.PacketHandler
	oobPacketHandler adapter.OOBPacketHandler
	threadUnsafePacketWriter bool
	disablePacketOutput      bool
	setSystemProxy           bool
	systemProxySOCKS         bool
	tproxy                   bool

	tcpListener net.Listener
	udpConn     *net.UDPConn
	udpAddr     M.Socksaddr
	packetOutbound       chan *N.PacketBuffer
	packetOutboundClosed chan struct{}
	shutdown             atomic.Bool
	...
}
type Options struct { Context; Logger; Network []string; Listen option.ListenOptions; ConnectionHandler; PacketHandler; OOBPacketHandler; ThreadUnsafePacketWriter; DisablePacketOutput; SetSystemProxy; SystemProxySOCKS; TProxy }
func New(options Options) *Listener
~~~

Bind/shutdown logic (common/listener/listener.go:87-150):

~~~go
func (l *Listener) Start() error {
	if common.Contains(l.network, N.NetworkTCP) {
		_, err := l.ListenTCP(); if err != nil { return err }
		go l.loopTCPIn()
	}
	if common.Contains(l.network, N.NetworkUDP) {
		_, err := l.ListenUDP(); if err != nil { return E.Errors(err, l.Close()) }
		l.packetOutboundClosed = make(chan struct{})
		l.packetOutbound = make(chan *N.PacketBuffer, 64)
		go l.loopUDPIn()
		if !l.disablePacketOutput { go l.loopUDPOut() }
	}
	if l.setSystemProxy { ... }
	return nil
}
func (l *Listener) Close() error {
	l.shutdown.Store(true)
	... unregister interface callbacks ...
	return E.Errors(err, common.Close(l.tcpListener, common.PtrOrNil(l.udpConn)))
}
~~~

Notable bind features:

- **netns**: ListenNetworkNamespace locks an OS thread and switches netns for the bind (listener.go:229-270).
- **bind_interface** with live re-bind tracking: bindInterfaceFunc/followBindInterface (listener.go:152-215); callbacks unregistered on Close.
- **TCP** (common/listener/listener_tcp.go:22-90): listen address default 127.0.0.1, reuse_addr, routing_mark, keepalive, TFO via tfo.ListenConfig, TCP multipath, TPROXY (redir.TProxy); Proxy Protocol options are hard-rejected (22-26).
- **UDP** (common/listener/listener_udp.go:23-96): ListenUDP() = ListenUDPWithConfig(net.ListenConfig{}); same reuse_addr/routing_mark/TPROXY plus UDP-fragment toggle; stores l.udpConn and l.udpAddr (65-66). ListenPacket(cfg, ctx, network, address) (74-88) is a generic second-socket helper that adds control.UDPSocketBuffer(UDPSocketBufferSize()) (used by protocol/openvpn/server.go:216).
- Accessors: TCPListener() net.Listener (217), UDPConn() *net.UDPConn (221), UDPAddr() M.Socksaddr (listener_udp.go:90-92), PacketWriter() N.PacketWriter (94-96), ListenOptions() (225).

**Accept loops / packet loops semantics** (important for OpenFIR):

- loopTCPIn (listener_tcp.go:92-128): on accept error — if shutdown && E.IsClosed → return; temporary net errors → exponential backoff and retry; otherwise close listener, log, return. On success: fills metadata.InboundDetour (from listenOptions.Detour), metadata.Source from RemoteAddr, metadata.OriginDestination from LocalAddr, then <code>go l.connHandler.NewConnection(ctx, conn, metadata, nil)</code> — onClose is nil from the listener; the protocol/router owns closing.
- loopUDPIn (listener_udp.go:98-162): if the packet handler implements adapter.PacketBatchHandler and a batch read-waiter is available (sBufio.CreatePacketBatchReadWaiter), runs loopUDPInBatch (164-182, recvmmsg-style); else reads one datagram at a time into a pooled buf.NewPacket(); calls packetHandler.NewPacket(buffer, source) (or OOB variant). Errors: same shutdown/retry policy; closes l.udpConn on fatal error.
- loopUDPOut (listener_udp.go:184-225): batches up to 128 N.PacketBuffer items from the packetOutbound channel, writes them with sBufio.NewPacketBatchWriter(packetConn) (sendmmsg) then recycles packet buffers.
- packetWriter.WritePacket (listener_udp.go:239-257): non-blocking send to the channel; if full it releases the buffer and **drops the packet with a Trace log** (returns nil unless shutdown). This is the back-write path used by "stream inbound that also answers UDP" protocols (socks/mixed/shadowsocks).
- threadUnsafePacketWriter disables the shared packet buffer for handlers that keep the buffer (used by shadowsocks inbound, listener_udp.go:110-160).

### 3.2 How a protocol inbound owns its sockets — inventory

All inbounds are constructed in include/registry.go (InboundRegistry(), lines 53-80) and appended to the inbound manager (adapter/inbound/manager.go:60-73). Bind happens in Start(StartStateStart) for every one of them.

| Protocol (file) | TCP owner | UDP owner | TLS | Notes |
|---|---|---|---|---|
| mixed (protocol/mixed/inbound.go) | listener.New(Network:[tcp]) (:77-85) + listener.Start() (:100) | no socket; SOCKS UDP ASSOCIATE over the TCP control conn, writes back through listener.PacketWriter() (:132) | optional tls.NewServerWithOptions (:65-76) | good model for "TCP control + streamed UDP" |
| socks (protocol/socks/inbound.go) | listener.New(Network:[tcp]) (:53-60) | same as mixed (UDP ASSOCIATE) | no | |
| http (protocol/http/inbound.go) | listener.New(Network:[tcp] if version 1/2) (:83-95), listener.Start() (:110) | **HTTP/3 QUIC**: startHTTP3 -> h.server.ListenHTTP3(...h.listener...h.tlsConfig) (:121-131) | required for h3 (:46-48) | **same-port TCP+UDP with one TLS config** |
| naive (protocol/naive/inbound.go) | listener.ListenTCP() + aTLS.NewListener(tcpListener, tlsConfig) + http.Server.Serve (:103-131) | ConfigureHTTP3ListenerFunc(... n.listener ...) (:133-142), implementation in protocol/naive/quic/inbound_init.go -> listener.ListenUDP() (:36-39) | tls.NewServer (:81-87); ALPN auto h2/http/1.1 (117-121) and h3 added by H3 path | **closest existing template for OpenFIR** |
| shadowsocks (protocol/shadowsocks/inbound.go, inbound_multi.go, inbound_relay.go) | listener.New(Network: options.Network.Build()) (:86-94) + listener.Start() (:102) | same Listener when network contains udp (NetworkList default = tcp+udp) | no (AEAD) | **default dual-bind precedent**; ThreadUnsafePacketWriter: true |
| snell (protocol/snell/inbound.go) | listener.New (112) | verify Network option before reuse | optional | |
| vless/vmess/trojan (protocol/{vless,vmess,trojan}/inbound.go) | listener.New(Network:[tcp]) | optional V2Ray "QUIC" transport: listener.ListenUDP() when transport.Network() contains udp (protocol/vless/inbound.go:105-151) | optional tls.NewServerWithOptions | vless shows ListenTCP()+transport.Serve+ListenUDP()+transport.ServePacket; same-port capable when transport says so |
| anytls (protocol/anytls/inbound.go) | listener.New(Network:[tcp]) (:74-81) | no (UoT over stream) | optional (:45-51) | session multiplexer at TLS layer |
| shadowtls (protocol/shadowtls/inbound.go) | listener.New(...) (:97) | no | special TLS-like handshake | |
| hysteria2 (protocol/hysteria2/inbound.go) | no (realm service has TCP for management) | h.listener.ListenUDP() (:282) -> hysteria2.Service.Start(packetConn) (:287) | **required** (:49-55) | QUIC server on the UDP socket; OriginDestination = h.listener.UDPAddr() (:235,257) |
| tuic (protocol/tuic/inbound.go) | no | h.listener.ListenUDP() (:167) -> tuic.Service.Start(packetConn) (:172) | required (:42-48) | QUIC |
| masque server (protocol/masque/server.go) | listener.New(Network:[tcp] when h1/h2) (:128-138) + listener.Start() (:173) | s.httpServer.ListenHTTP3(... s.listener ...) (:178-184) | required for h3 (:72-74) | dual-port-capable endpoint (implements ConnectionHandler) |
| hysteria2 realm service (protocol/hysteria2/realm.go) | listener.New(Network:[tcp]) (:94-99), ListenTCP (:143), TLS wrap (:156) | no | optional | TCP-only management API |
| tun (protocol/tun/inbound.go) | OS TUN device, not a listener (sing-tun); Start at :358; NewConnectionEx/NewPacketConnectionEx :671-707; flow fastpath via JudgeFlow :640-652 | same device | no | best example of "own packet stack, then hand logical conns to router" |
| direct inbound (protocol/direct/inbound.go) | listener.New(Network: options.Network.Build()) (:62-70) | same dual-bind capability | optional | used for sniffing/detour experiments |
| redirect/tproxy (protocol/redirect/*.go) | listener.New with tproxy flag (:35/:62) | tproxy UDP (:65) | no | transparent proxy |

### 3.3 Error reporting and shutdown (the real answer to "OnStarted / OnFatalError")

- **Startup**: return error → Scope.Start wraps with stage/name and the box fails to start (adapter/lifecycle.go:116-125; box.go:622-624). Some inbounds degrade gracefully instead: naive logs a warning and continues when HTTP/3 cannot be configured but TCP was requested too (protocol/naive/inbound.go:137-141); http returns the error.
- **Runtime**: there is no OnFatalError callback. Listener loops log and exit (see §3.1); protocol libraries (hysteria2/tuic/anytls) log accept/connection errors. Nothing restarts an inbound. The only global teardown is Box.Close() -> Scope.Close() (box.go:666-668; adapter/lifecycle.go:128-142), which cancels the scope context (all components get cancellation via their own ctx) and runs cleanups in reverse.
- **Design consequence for OpenFIR**: the inbound must make *runtime* failures visible in logs/statistics, and must register its sockets/services in the scope exactly once. Do not expect a supervisor to restart it.

### 3.4 Minimal skeleton (Pattern A — dual socket, OpenFIR-shaped)

Pseudo-code distilled from naive + hysteria2 + mixed:

~~~go
func (h *Inbound) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	if stage != adapter.StartStateStart { return nil }
	// 1. TLS material (server cert, ALPN, TLS1.3-only, optional client auth) -- section 5
	err := h.tlsConfig.Start(); if err != nil { return E.Cause(err, "create TLS config") }
	scope.Add(h.tlsConfig.Close)
	// 2. TCP control listener (TLS handshake happens per conn in NewConnection)
	tcpListener, err := h.listener.ListenTCP(); if err != nil { return err }
	scope.Add(h.listener.Close) // closes both TCP+UDP eventually
	go h.tcpAcceptLoop(tcpListener)
	// 3. UDP data lane on the SAME port (listener.ListenUDP uses the same ListenOptions.ListenPort)
	udpConn, err := h.listener.ListenUDP(); if err != nil { return err }
	h.udpPort = uint16(h.listener.UDPAddr().Port) // advertise this in the TLS handshake response
	go h.udpReadLoop(udpConn)
	// 4. session manager
	scope.Add(h.sessions.Close)
	return nil
}
~~~

---

## 4. THE key question: one inbound, TCP + UDP, same port

### 4.1 Verdict

**Supported, natively and cleanly.** Two equivalent idioms already exist in-tree:

- **Idiom A — let Listener.Start() bind both.** Set Network: option.NetworkList.Build() (or explicit []string{N.NetworkTCP, N.NetworkUDP}), provide both ConnectionHandler and PacketHandler; the shared listen_port is used for both binds. Precedents: shadowsocks (3 files), snell, direct, socks/mixed using listener.PacketWriter() for UDP association.
- **Idiom B — bind manually in Start(StartStateStart).** Call l.listener.ListenTCP() and l.listener.ListenUDP() on the *same* listener.Listener and run your own accept/read loops. Precedents: naive (protocol/naive/inbound.go:103-142), http+h3 (protocol/http/inbound.go:99-131), masque server (protocol/masque/server.go:148-191), vless with QUIC transport (protocol/vless/inbound.go:105-151), hysteria2/tuic (UDP only, listener.ListenUDP()).

For OpenFIR, **Idiom B is the right one** because the UDP lane is not an adapter.PacketHandler but a session-keyed datagram protocol (OF1 preamble) that must be demultiplexed into logical per-session N.PacketConn/net.Conn objects before routing.

### 4.2 The exact mechanism

1. **One ListenOptions** = one address + one listen_port, shared by the TCP and UDP bind:

~~~go
// option/inbound.go:79-103
type ListenOptions struct {
	Listen *badoption.Addr `json:"listen,omitempty"`
	ListenPort uint16 `json:"listen_port,omitempty"`
	BindInterface string; RoutingMark FwMark; ReuseAddr bool; NetNs string
	DisableTCPKeepAlive bool; TCPKeepAlive ...; TCPFastOpen bool; TCPMultiPath bool
	UDPFragment *bool; UDPTimeout UDPTimeoutCompat; Detour string
	...
}
~~~

2. **listener.New stores it once**; ListenTCP and ListenUDPWithConfig each compute <code>bindAddr := M.SocksaddrFrom(l.listenOptions.Listen.Build(...), l.listenOptions.ListenPort)</code> (common/listener/listener_tcp.go:28; common/listener/listener_udp.go:28) — i.e. **the same port by construction**.
3. **UDP address accessor**: l.udpAddr is set in ListenUDPWithConfig (listener_udp.go:65-66); UDPAddr() exposes it (90-92). hysteria2/tuic use it for metadata.OriginDestination (protocol/hysteria2/inbound.go:235; protocol/tuic/inbound.go:120). This is exactly what OpenFIR needs for the 2-byte UDPPort field it advertises in its TLS handshake (openfir/internal/engine/server.go:359-366).
4. **Independent kernel namespaces**: a TCP listener and a UDP socket on the same numeric port do not conflict; no SO_REUSEPORT is needed to do this (OpenFIR's server uses SO_REUSEPORT on the UDP socket only to mirror TCP's port and allow multi-bind; see openfir/internal/engine/server.go:151-165 and openfir/internal/netio/udp_linux.go:46+). In sing-box the equivalent option is reuse_addr -> control.ReuseAddr() = SO_REUSEADDR + SO_REUSEPORT on unix (.../sing/common/control/reuse_unix.go:13-22; Windows: only SO_REUSEADDR, reuse_windows.go:7-13), wired into TCP in listener_tcp.go:41-43 and UDP in listener_udp.go:38-40.

### 4.3 No registry-level port-conflict detection exists

Verified: searching option/ adapter/ route/ include/ for duplicate|conflict|already in use|listen port returns only tag-dedup and unrelated option conflicts:

- option/options.go:128-141 — duplicate inbound **tag** only.
- adapter/inbound/manager.go:60-73 — duplicate inbound **tag** only.
- route/router.go:96 — duplicate rule-set tag.
- adapter/outbound/manager.go:177 — duplicate outbound tag.
- no listener/port registry, no bind-time bookkeeping.

Consequences:

- Two inbounds binding the same TCP (or same UDP) address:port both succeed **only** with reuse_addr: true (SO_REUSEPORT load-balances on Linux); otherwise the second Start fails with EADDRINUSE and aborts box startup (box.go:616-624).
- One inbound binding one TCP + one UDP on the same port: always fine (different protocol namespaces).
- Multiple sockets inside one inbound (e.g. a fallback ephemeral UDP port like OpenFIR's fallback ListenUDPReusePort(":0")) is fine too; you must advertise the actual port (l.udpAddr).

### 4.4 Closest precedents, quoted

**(a) naive — TLS-over-TCP + QUIC-over-UDP on one port (OpenFIR's exact topology):**

~~~go
// protocol/naive/inbound.go:91-144
func (n *Inbound) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	if stage != adapter.StartStateStart { return nil }
	if n.tlsConfig != nil { ... n.tlsConfig.Start(); scope.Add(n.tlsConfig.Close) }
	scope.Add(n.listener.Close)
	if common.Contains(n.network, N.NetworkTCP) {
		tcpListener, err := n.listener.ListenTCP()          // <-- TCP bind
		...
		listener := net.Listener(tcpListener)
		if n.tlsConfig != nil {
			... n.tlsConfig.SetNextProtos(...)
			listener = aTLS.NewListener(tcpListener, n.tlsConfig)  // TLS terminated by the http.Server
		}
		go func() { n.httpServer.Serve(listener) }()
		scope.Add(n.httpServer.Close)
	}
	if common.Contains(n.network, N.NetworkUDP) {
		http3Server, err := ConfigureHTTP3ListenerFunc(n.ctx, n.logger, n.listener, n, n.tlsConfig, n.options)
		// ^ implementation calls n.listener.ListenUDP() on the SAME Listener/ListenPort
		...
	}
	return nil
}
~~~

with the H3 side in protocol/naive/quic/inbound_init.go:27-98:

~~~go
func init() {
	naive.ConfigureHTTP3ListenerFunc = func(ctx, logger, listener *listener.Listener, handler http.Handler, tlsConfig tls.ServerConfig, options option.NaiveInboundOptions) (io.Closer, error) {
		err := qtls.ConfigureHTTP3(tlsConfig)
		if !common.Contains(tlsConfig.NextProtos(), http3.NextProtoH3) {
			tlsConfig.SetNextProtos(append([]string{}, http3.NextProtoH3))
		}
		udpConn, err := listener.ListenUDP()   // <-- UDP bind, same port
		quicListener, err := qtls.ListenEarly(udpConn, tlsConfig, &quic.Config{...})
		h3Server := &http3.Server{ Handler: handler, ConnContext: ... }
		go func() { sErr := h3Server.ServeListener(quicListener); udpConn.Close(); ... }()
		return quicListener, nil
	}
}
~~~

**(b) HTTP inbound with version: [1,2,3]:** option/simple.go:41-46 (default [1,2]; h3 requires explicit 3), protocol/http/inbound.go:83-95 (Network only tcp when h1/h2), 121-131 (ListenHTTP3 on same listener). transport/http/server_h3.go:26-63 does listener.ListenUDP() + qtls.ListenEarly + http3.Server.ServeListener.

**(c) masque server endpoint:** protocol/masque/server.go:128-138 listener network tcp-only if h1/h2; 148-191 listener.Start() then s.httpServer.ListenHTTP3(s.ctx, s.logger, s.listener, ...).

**(d) shadowsocks — dual bind with default network tcp+udp:**

~~~go
// protocol/shadowsocks/inbound.go:86-95
inbound.listener = listener.New(listener.Options{
	Context:   ctx, Logger: logger,
	Network:   options.Network.Build(),      // "" -> []string{N.NetworkTCP, N.NetworkUDP}
	Listen:    options.ListenOptions,
	ConnectionHandler:        inbound,
	PacketHandler:            inbound,
	ThreadUnsafePacketWriter: true,
})
~~~

with the default coming from option/types.go:59-64:

~~~go
func (v NetworkList) Build() []string {
	if v == "" { return []string{N.NetworkTCP, N.NetworkUDP} }
	return strings.Split(string(v), "
")
}
~~~

**(e) vless with a dual-transport (QUIC) server transport:** protocol/vless/inbound.go:116-150 — listener.ListenTCP() + transport.Serve, and when transport.Network() contains udp, listener.ListenUDP() + transport.ServePacket. The transport contract itself is adapter.V2RayServerTransport (adapter/v2ray.go:10-15):

~~~go
type V2RayServerTransport interface {
	Network() []string
	Serve(listener net.Listener) error
	ServePacket(listener net.PacketConn) error
	Close() error
}
~~~

This is the **only pre-existing dual-transport contract** in the codebase. It is registration-scoped to V2Ray transports (transport/v2ray), so it is not directly available to a new native protocol, but it is the maintainers' intended shape for a TCP+UDP transport plug-in.

### 4.5 Build-tag trap

hysteria2/tuic/hysteria and HTTP/3 are registered only under with_quic (include/quic.go:1-37); without the tag they are stubs returning C.ErrQUICNotIncluded (include/quic_stub.go:38-51). OpenFIR's UDP lane is **not QUIC**, so it should live in the always-built inbound file (like shadowsocks UDP) and must not depend on with_quic. If OpenFIR's UDP lane later wants GSO, note OpenFIR already has its own Linux GSO code; with_quic is irrelevant.

### 4.6 If it were impossible — least invasive extension point

It is not impossible, so no extension is required. The minimal changes if a helper were wanted:

1. Add a small helper in common/listener that returns (net.Listener, *net.UDPConn) from one Options and owns both (today the accessors TCPListener()/UDPConn()/UDPAddr() already exist; the loops are the only thing not shared).
2. Or register the protocol as a new native inbound (inbound.Register[option.OpenFIRInboundOptions]) and instantiate listener.New(...) + ListenTCP + ListenUDP — i.e. exactly what naive does. **No core-file modification is needed**, only additive files + one registration line (include/registry.go:53-80).

---

## 5. TLS reuse (inbound + outbound), uTLS / REALITY / ECH

### 5.1 Option surface (the full mapping OpenFIR needs)

option/tls.go:

| Field (inbound) | Line | Supports OpenFIR need |
|---|---|---|
| Enabled, ServerName, Insecure | 14-16 | standard |
| ALPN badoption.Listable[string] | 17 | **yes** — set to ["openfir/1"] |
| MinVersion / MaxVersion ("1.3") | 18-19 | **yes** — TLS1.3-only |
| CipherSuites, CurvePreferences | 20-21 | optional |
| Certificate / CertificatePath / Key / KeyPath | 22-30 | **yes** — server cert/private key |
| ClientAuthentication tls.ClientAuthType (no/request/require-any/verify-if-given/require-and-verify) | 24, 43-89 | **yes** — optional/required client cert |
| ClientCertificate / ClientCertificatePath | 25-26 | **yes** — client CA bundle |
| ClientCertificateSHA256 / ClientCertificatePublicKeySHA256 | 27-28 | **yes** — pinned client certs without CA |
| KernelTx/KernelRx, HandshakeTimeout, CertificateProvider, ECH, Reality | 31-40 | extra |
| Outbound: Engine (go/apple/windows), DisableSNI, ClientCertificate/ClientCertificatePath/ClientKey..., Fragment/RecordFragment, Spoof, ECH, UTLS, Reality | 108-138 | **yes** for client cert + ALPN + TLS1.3 |

Note: **there is no InboundTLSOptions.Build() / OutboundTLSOptions.Build()**. That naming belongs to a different generation/API. Actual construction is through common/tls (next).

### 5.2 Construction APIs (common/tls)

Type aliases (common/tls/config.go:10-22):

~~~go
type (
	Config                 = aTLS.Config        // github.com/sagernet/sing/common/tls
	ConfigCompat           = aTLS.ConfigCompat
	ServerConfig           = aTLS.ServerConfig
	ServerConfigCompat     = aTLS.ServerConfigCompat
	WithSessionIDGenerator = aTLS.WithSessionIDGenerator
	Conn                   = aTLS.Conn
	STDConfig = tls.Config
	STDConn   = tls.Conn
	ConnectionState = tls.ConnectionState
	CurveID   = tls.CurveID
)
func ParseTLSVersion(version string) (uint16, error) // "1.0".."1.3" -> tls.VersionTLSxx
~~~

Underlying interface (cached sing, .../common/tls/config.go:16-54):

~~~go
type Config interface {
	ServerName() string; SetServerName(string)
	NextProtos() []string; SetNextProtos([]string)
	HandshakeTimeout() time.Duration; SetHandshakeTimeout(time.Duration)
	STDConfig() (*STDConfig, error)
	Client(conn net.Conn) (Conn, error)
	Clone() Config
}
type ServerConfig interface { Config; Start() error; Close() error; Server(conn net.Conn) (Conn, error) }
type Conn interface {
	net.Conn
	NetConn() net.Conn
	HandshakeContext(ctx context.Context) error
	ConnectionState() ConnectionState   // = crypto/tls.ConnectionState
}
~~~

Inbound entry points (common/tls/server.go:22-65):

~~~go
func NewServer(ctx, logger, options option.InboundTLSOptions) (ServerConfig, error)          // :22-28
func NewServerWithOptions(options ServerOptions) (ServerConfig, error)                      // :30-46  (KTLSCompatible, Reality dispatch)
func ServerHandshake(ctx context.Context, conn net.Conn, config ServerConfig) (Conn, error) // :48-65
// ServerHandshake: default 15s (C.TCPTimeout) ctx timeout if config.HandshakeTimeout()==0,
// then aTLS.ServerHandshake, then badtls.NewReadWaitConn (if badlinkname build)
~~~

Implementation dispatch: REALITY -> NewRealityServer (server.go:42-44); else NewSTDServer (common/tls/std_server.go:292-497), which fills tls.Config:

- GetCertificate from certificate provider/ACME/keys (316-321, 361-401), NTP time (322), NextProtos (326), Min/Max version (327-340), ciphers/curves (341-355), ClientAuth (356), client CAs/pinning (402-444), ECH (445-451), handshake timeout default 15s (452-457), auto-reload watcher (187-286), GetConfigForClient for ACME-ALPN (471-483), optional kTLS wrapper (485-496).
- STDServerConfig implements the interface: NextProtos/SetNextProtos (128-140), Server(conn) -> tls.Server(conn, c.config) (162-164), Start/Close (173-185, 288-290).

Outbound entry points (common/tls/client.go):

~~~go
func NewClient(ctx, logger, serverAddress, options option.OutboundTLSOptions) (Config, error) // :59-66
type ClientOptions struct { Context; Logger; ServerAddress string; Options option.OutboundTLSOptions
	AllowEmptyServerName, KTLSCompatible bool; DomainResolver *option.DomainResolveOptions; DirectResolver bool } // :68-77
func NewClientWithOptions(options ClientOptions) (Config, error) // :79-106  Dispatch: Engine(go/apple/windows) -> Reality -> uTLS -> STD
func ClientHandshake(ctx, conn, config) (Conn, error)            // :108-120 (adds badtls ReadWait wrapper)
type Dialer interface { N.Dialer; DialTLSContext(ctx, destination M.Socksaddr) (Conn, error) } // :122-125
func NewDialer(dialer N.Dialer, config Config) Dialer            // :132-134
// defaultDialer.DialTLSContext :147-167 (ECH rejection retry with RetryConfigList), dialContext :169-180
~~~

newSTDClient (common/tls/std_client.go:119-268) fills: NTP time (131), root CAs from ctx (132), insecure/disable-SNI + system verification fallback (133-137, 270-277), pinned cert (138-146), **ALPN** (147-149), min/max version (150-163), ciphers/curves (164-178), custom root cert (179-195), **client cert/key** (196-224), handshake timeout (225-230), TLS spoof/fragment (231-247), ECH (249-255), kTLS (256-266).

### 5.3 The RFC 5705 exporter question (critical for OpenFIR)

OpenFIR derives its mutual-auth proof from the TLS exporter:

~~~go
// openfir/internal/security/security.go:179-195
func ComputeChannelAuthProof(cs tls.ConnectionState, masterKey [32]byte, role string, nonce []byte) ([32]byte, error) {
	ekm, err := cs.ExportKeyingMaterial("EXPORTER-OpenFIR-v1-ChannelBind", nil, 32)
	...
}
~~~

It takes crypto/tls.ConnectionState by value and calls ConnectionState.ExportKeyingMaterial (available in the Go 1.26 toolchain used by both repos; this compiles in openfir today). sing-box's aTLS.Conn exposes exactly that type:

- common/tls/config.go:18 — ConnectionState = tls.ConnectionState (standard library).
- .../sing/common/tls/config.go:49-54 — Conn.ConnectionState() ConnectionState.

Therefore on the **standard Go TLS server path**, this works with no shim:

~~~go
tlsConn, err := tls.ServerHandshake(ctx, conn, h.tlsConfig) // common/tls, returns aTLS.Conn
...
state := tlsConn.ConnectionState()                  // crypto/tls.ConnectionState (EKM closure intact)
proof, err := openfir.ComputeChannelAuthProof(state, masterKey, role, nonce)
~~~

(then conn = tlsConn is used as the stream).

**Caveats / limits:**

1. **REALITY and uTLS wrappers do not carry the EKM.** sing-box's REALITY server/client and uTLS client convert the library ConnectionState into a fresh crypto/tls.ConnectionState field-by-field (common/tls/reality_server.go:223-240, common/tls/reality_client.go:291-308, common/tls/utls_client.go:132-142). The unexported EKM closure of the std type is not set, so ExportKeyingMaterial will fail with "no keying material". **Do not enable REALITY/uTLS for the OpenFIR session if the exporter is required.** (Behavioural caveat; not executed.)
2. **One more wrapper hop:** in badlinkname builds tls.ServerHandshake wraps the conn in badtls.ReadWaitConn (common/tls/server.go:58-64; common/badtls/read_wait.go:13-31, 76-86), which embeds the aTLS.Conn and promotes ConnectionState(); in normal builds badtls.NewReadWaitConn returns os.ErrInvalid and the raw conn is returned (common/badtls/read_wait_stub.go:1-13). Either way ConnectionState() is available; if you ever need the concrete *tls.Conn, use <code>common.Cast[*tls.Conn](conn)</code>, which walks Upstream()/NetConn() (.../sing/common/upstream.go:13-24).
3. **kTLS** (option.*TLSOptions.KernelTx/KernelRx) wraps the config (common/tls/ktls.go; std_server.go:485-496) and uses go:linkname against crypto/tls internals under badlinkname; it should still hand out a *tls.Conn with the EKM closure, but there is no in-tree evidence of exporter+kTLS being tested. Recommendation: leave kTLS off initially (Linux-only, mainly for large throughput).

### 5.4 ALPN enforcement: does not happen automatically

sing-box sets the server's NextProtos but **does not reject** a client that negotiates a different ALPN in most protocols. Examples of what protocols do instead:

- trojan uses ALPN to select a fallback address: protocol/trojan/inbound.go:226-233 (connectionState.NegotiatedProtocol).
- HTTP clients assert ALPN: common/httpclient/helpers.go:25, transport/http/client_h2.go:58.
- The generic HTTP server appends h2/http/1.1 to NextProtos if empty (transport/http/server.go:114-126), and ListenHTTP3 prepends h3 (128-139); naive prepends h2 (protocol/naive/inbound.go:117-121), hysteria2 sets h3 if ALPN is empty (C:\Users\Administrator\Workspace\Go\sing-quic\hysteria2\service.go:106-108).

**OpenFIR inbound must check <code>tlsConn.ConnectionState().NegotiatedProtocol == "openfir/1"</code> after the handshake and fail otherwise** (small hand-written check; no existing helper).

### 5.5 uTLS / REALITY touchpoints (what is where)

| Concern | File | Lines |
|---|---|---|
| uTLS client construction (fingerprint -> utls.ClientHelloID) | common/tls/utls_client.go | constructor 200+; fingerprint map 380-406; newUTLSClient sets ALPN 230-232, pinned certs 221-229, client certs 276-304 |
| uTLS ALPN wrapper (utlsALPNWrapper) | common/tls/utls_client.go | 84-94 (ALPN extension rewriting) |
| uTLS conn adapter + ConnectionState conversion | same | 96-142 |
| REALITY server | common/tls/reality_server.go (go:build with_utls line 1) | 33-156 config build (ServerNames, PrivateKey, ShortIds, handshake dialer via dialer.New), 198-208 utls.RealityServer, 223-240 state conversion, 248-250 CloseWrite->Close |
| REALITY client | common/tls/reality_client.go | 51-214 (uTLS handshake state rewrite, X25519 ECDH, HKDF "REALITY", AES-GCM session id, verifier 252-285, fallback 216-242), 291-308 state conversion |
| REALITY option structs | option/tls.go | inbound 213-224, outbound 254-258 |
| ECH server | common/tls/ech.go:67-91 + std_server.go:445-451 (+ reload 274-284) | see ranges |
| ECH client | common/tls/ech.go:28-65, 128-161 + explicit config list 44-49; DNS HTTPS-query mode 170-237 | see ranges |
| ECH retry after rejection | common/tls/client.go:147-167 | |

**Reuse verdict for OpenFIR:** standard Go TLS (default engine: go, no reality, no utls) gives 100% of the TLS behavior OpenFIR needs, including the exporter. REALITY/ECH/uTLS are additive camouflage features that OpenFIR does not require and that would break the exporter path.

---

## 6. QUIC / custom packet-stack reuse

### 6.1 How hysteria2/tuic structure a UDP transport

Topology (both):

1. Inbound constructs <code>listener.New(listener.Options{Listen: options.ListenOptions})</code> **without** Network (protocol/hysteria2/inbound.go:120-124; protocol/tuic/inbound.go:53-57).
2. <code>Start(StartStateStart)</code>: tlsConfig.Start(), then <code>packetConn, err := h.listener.ListenUDP()</code>, then <code>service.Start(packetConn)</code> (protocol/hysteria2/inbound.go:271-293; protocol/tuic/inbound.go:156-178). The inbound itself never reads the socket; the sing-quic service does.
3. Service builds a quic.Config with EnableDatagrams: true (when UDP enabled), MaxIncomingStreams, receive windows, idle/keepalive; then wraps the net.PacketConn with qtls.ListenWithOptions / qtls.ListenEarlyWithOptions using <code>quic.Transport{Conn: conn}</code> + SetSingleUse(true) (local checkout C:\Users\Administrator\Workspace\Go\sing-quic\quic.go:252-304; service use ...\sing-quic\hysteria2\service.go:82-94, 159-183).
4. Stream demux is QUIC streams; hysteria2 additionally layers http3.Server with a StreamDispatcher to distinguish control vs TCP-request streams (...\sing-quic\hysteria2\service.go:242-256, 331-352), and uses HTTP/3 **datagrams** for UDP (EnableDatagrams, dispatchStream, loopMessages).
5. Callback into sing-box: the service holds a ServerHandler = N.TCPConnectionHandlerEx + N.UDPConnectionHandlerEx, implemented by the inbound (protocol/hysteria2/inbound.go:227-269), which fills metadata and calls the router.
6. <code>metadata.OriginDestination = h.listener.UDPAddr()</code> so routing metadata knows the local server address even for QUIC (there is no per-stream LocalAddr on a QUIC stream; hysteria2's serverConn.LocalAddr() returns an empty M.Socksaddr, ...\sing-quic\hysteria2\service.go:433-439).

option.QUICOptions (option/http.go:24-28) is embedded by hysteria/hysteria2/tuic and by HTTP/3 inbounds:

~~~go
type QUICOptions struct {
	HTTP2Options                          // IdleTimeout, KeepAlivePeriod, StreamReceiveWindow, ConnectionReceiveWindow, MaxConcurrentStreams
	InitialPacketSize       int
	DisablePathMTUDiscovery bool
}
~~~

and converted with qtls.ApplyQUICOptions (sing-quic/quic.go:54-78).

### 6.2 GSO/GRO reality

- All GSO/GRO/ECN batching lives in the sagernet/quic-go fork, not in sing-box or sing-quic's public API. Evidence (cached v0.61.0-sing-box-mod.12): connection.go:2597 sendPacketsWithoutGSO, 2633 sendPacketsWithGSO; sys_conn_helper_linux.go:66 isGSOEnabled, 83 appendUDPSegmentSizeMsg, 98 isGSOError; sys_conn_oob.go:465-510 WritePacket(... gsoSize ...) + WriteSegments; send_conn.go:73+. The pinned v0.66.0-sing-box-mod.1 in go.mod is newer; verify paths before quoting in code reviews.
- The only public sprinkling sing-box does is control.UDPSocketBuffer(listener.UDPSocketBufferSize()) in dialers (common/dialer/default.go:83-85) and in the generic Listener.ListenPacket (common/listener/listener_udp.go:76); size = 8 MiB (constant/network.go:9; BSD variant sizes from sysctl common/listener/socket_buffer_bsd.go:13-22). qtls.SetDesiredBufferSizes(conn) exists (sing-quic/quic.go:80-95) and is called only in common/networkquality/http3.go:44, **not** by the hysteria2/tuic inbound path — i.e. sing-box's inbound QUIC sockets get default kernel buffers unless the user sets listen-level socket options (there is no SO_RCVBUF knob in ListenOptions). For OpenFIR's high-throughput UDP lane this matters: set buffers yourself via (*net.UDPConn).SetReadBuffer/SetWriteBuffer or a custom net.ListenConfig.Control (listener.ListenUDPWithConfig is public — used by openvpn at protocol/openvpn/server.go:216).

### 6.3 Reuse matrix for OpenFIR's raw UDP lane (OF1 datagrams, own AEAD/FEC/replay)

| Need | Reuse from sing-box | Where | Must bring own |
|---|---|---|---|
| Bind UDP on same port as TCP, with netns/bind_interface/routing_mark/reuse_addr/fragment | **YES** | listener.ListenUDP() / ListenUDPWithConfig | — |
| Read/write datagrams in buf.Buffer world | **YES** | bufio.NewPacketConn(udpConn) -> N.NetPacketConn with ReadPacket/WritePacket (.../common/bufio/conn.go:15-114) | — |
| Batched recv/send (recvmmsg/sendmmsg) | **YES** | bufio.CreatePacketBatchReadWaiter + bufio.NewPacketBatchWriter; Listener.loopUDPInBatch/loopUDPOut shows the pattern (common/listener/listener_udp.go:164-225) | — |
| 8 MiB socket buffers | **YES** | control.UDPSocketBuffer, listener.UDPSocketBufferSize() (.../common/control/socket_buffer.go:9-19) | pass custom ListenConfig yourself |
| UDP GSO (UDP_SEGMENT) | **NO public helper** | quic-go private; sing-tun has its own GSO | OpenFIR internal/netio code (linux udp_linux.go, TuneUDPConn) |
| UDP GRO | **NO** | same | OpenFIR / x/sys |
| QUIC transport (if ever wanted) | YES as a *dependency* | sing-quic + option.QUICOptions + quic-go fork; but wire format differs from OpenFIR | — |
| PacketConn adaptation to net.PacketConn/NAT/connected semantics | **YES** | bufio.NewBindPacketConn, NewNATPacketConn, udpnat packages | — |
| FEC / replay window / session cipher | **NO** | — | OpenFIR internal/security, internal/engine |

**Conclusion:** OpenFIR's UDP lane can be built on listener.ListenUDP() + bufio batch helpers, but its GSO/pacing/FEC machinery is protocol-specific and must be ported. Do **not** model it on QUIC; model it on hysteria2's listener ownership (how the socket is acquired and handed to a service) while keeping raw datagrams.

### 6.4 Other UDP-stack precedents

- protocol/tun/inbound.go — full virtual interface + sing-tun stack; the inbound exposes NewConnectionEx/NewPacketConnectionEx to the router (671-707) and a JudgeFlow fastpath (640-652 via adapter.JudgeFlow, adapter/router.go:51-94). This is the pattern to follow if OpenFIR ever needs a TUN-like data plane.
- protocol/direct/inbound.go binds both networks (options.Network.Build(), 62-70).
- common/uot (.../sing/common/uot) — UDP-over-TCP framing used by stream-only protocols; OpenFIR has native UDP, so UoT is optional (useful as a fallback transport policy).

---

## 7. Multiplexing and stream framing (condensed; see repo files listed in Appendix A)

### 7.1 sing-mux (common/mux wrapper around github.com/sagernet/sing-mux)

- Session preface: Request{Version byte, Protocol byte, Padding bool}; version 0 = plain, version 1 = optional padding (length + skip) — .../sing-mux/protocol.go:38-107. Client dials the magic destination sp.mux.sing-box.arpa:444 (protocol.go:33-36).
- Per-stream request: flags uint16 (flagUDP=1, flagAddr=2) + SOCKS address; response Status/Message — protocol.go:109-187.
- Client: Options{Dialer N.Dialer, Protocol "h2mux"/"smux"/"yamux", MaxConnections/MinStreams/MaxStreams, Padding, Brutal}; session pooling picks the least-loaded session; DialContext opens a stream + writes StreamRequest — .../sing-mux/client.go:50-276.
- Server: NewConnectionEx reads preface, creates smux/yamux/h2mux session, accept-loop per stream reads StreamRequest and calls handlerEx.NewConnectionEx / NewPacketConnectionEx — .../sing-mux/server.go:67-186; session backends .../sing-mux/session.go:24-70.
- sing-box wiring: common/mux/client.go:19-59 (NewClientWithOptions), common/mux/router.go:22-76 (NewRouterWithOptions; intercepts metadata.Destination == mux.Destination at :70-76), option/multiplex.go:3-23. Used by shadowsocks/trojan/vless/vmess (inbound.go:66/108/58/58, outbound.go:72/82/102/82 respectively).

### 7.2 Protocol-native multiplexing precedents

| Protocol | Mechanism | Evidence |
|---|---|---|
| anytls | TLS-layer session pool: anytls.Client with DialOut, idle-session options, per-stream padding; inbound anytls.MultiService with PaddingScheme | protocol/anytls/outbound.go:80-160; protocol/anytls/inbound.go:38-118 |
| hysteria2 | QUIC streams + HTTP/3 frames + QUIC datagrams; auth via HTTP POST; BBR/Brutal switch | ...\sing-quic\hysteria2\service.go:242-352, 388-448 |
| tuic | QUIC streams per TCP conn; optional UoT stream; QUIC datagrams for UDP relay | protocol/tuic/outbound.go:109-152 |
| trojan legacy | smux.Server/Client, CommandMux 0x7f | transport/trojan/mux.go:19-85, protocol.go:24 |
| UoT | UDP-over-TCP framing used as stream fallback | .../sing/common/uot; common/uot/router.go:23-86; protocol/anytls/outbound.go:102-105; protocol/tuic/outbound.go:114-131 |

### 7.3 Idiomatic answer for a new multiplexer

If the new protocol defines its own framing (OpenFIR does), do NOT use sing-mux on the wire. Split like anytls/hysteria2: a client session manager implementing N.Dialer wrapped in adapter.Outbound, and a server session manager that demultiplexes into net.Conn/N.PacketConn and calls router.RouteConnectionEx/RoutePacketConnectionEx with a filled adapter.InboundContext. Use common/mux only for sing-box-shaped mux; use uot.Client/uot.NewRouter for UDP-over-stream fallback.

---

## 8. Routing / DNS / sniffing integration (condensed)

- Fill adapter.InboundContext (adapter/inbound.go:47-120): Inbound, InboundType, Source, Destination, OriginDestination, User. Router enriches process/neighbor/fakeip/reverse-DNS (route/route.go:554-602).
- Call router.RouteConnectionEx / RoutePacketConnectionEx (adapter/router.go:108-112). Pipeline: inbound detour -> deadline -> matchRule (sniff/resolve actions) -> rule action -> outbound chain -> trackers -> outbound handler direct-call or ConnectionManager.NewConnection (route/route.go:56-171, 225-334; route/conn.go:109-189).
- Sniffing is a rule action (sniff): route/route.go:714-886 + common/sniff/sniff.go:41-88. Consumed bytes are re-injected via bufio.NewCachedConn/NewCachedPacketConn (route/route.go:137-155, 310-313). Inbound does nothing special, but must not pre-swallow bytes.
- DNS: resolve rule action stores metadata.DestinationAddresses (route/route.go:888-914); outbound dialers prefer them (route/conn.go:115-121, 230-238); hijack-dns action exists (route/route.go:137-143, 298-300; route/dns.go).
- "Route context" is adapter.InboundContext inside context.Context: WithContext/ExtendContext/ContextFrom/ContextForMultiplexSession (adapter/inbound.go:186-236); outbounds enrich it (protocol/shadowsocks/outbound.go:86-90).
- Outbound dispatch: if the outbound implements adapter.ConnectionHandler the router calls it directly, else ConnectionManager dials+copies (route/route.go:166-171).

---

## 9. Connection-layer blueprint for an OpenFIR inbound/outbound

- New native type registered via inbound.Register / outbound.Register in include/registry.go:53-111; option/openfir.go with ListenOptions + InboundTLSOptionsContainer / DialerOptions + ServerOptions + OutboundTLSOptionsContainer; do not gate on with_quic.
- Inbound Start(StartStateStart): tlsConfig.Start() -> scope.Add(close); listener.ListenTCP() (manual TLS handshake per conn with tls.ServerHandshake + ALPN/TLS1.3 check + ExportKeyingMaterial); listener.ListenUDP() for the OF1 lane with own read loop and session demux; scope.Add(listener.Close) + scope.Add(sessions.Close). Both binds use the same ListenOptions/listen_port; advertise listener.UDPAddr().Port in the handshake response.
- Outbound NewOutbound: tls.NewClientWithOptions (ClientOptions{ServerAddress, Options, DomainResolver}); dialer.NewWithOptions; tls.NewDialer(dialer, tlsConfig); implement N.Dialer DialContext/ListenPacket; optional OutboundWithMultiplex true (protocol-native mux); Start(StartStateInitialize) creates client and scope.Add(close); InterfaceUpdated -> client.Reset.
- No core-file modification needed (only additive files + registry lines), unless a shared dual-socket helper is desired.

## 10. Answer to the lead's 6 wrap-up questions (verified against source)

**(1) Is manual ListenTCP+ListenUDP (without Start) idiomatic?** Yes — two accepted patterns:
  - manual binds (naive protocol/naive/inbound.go:103-142; hysteria2/tuic/vless), best when you own the read loops/session demux (OpenFIR's case);
  - listener.Start() with Network []string{TCP,UDP} plus PacketHandler/OOBPacketHandler, best when datagrams can be handled one-by-one (shadowsocks protocol/shadowsocks/inbound.go:86-95; the strongest "raw socket" example is service/resolved/service.go:68-76 + 116-121: Network [tcp,udp], OOBPacketHandler, ThreadUnsafePacketWriter, then replies write directly on UDPConn). There is no better/more abstract path; there is no inbound.NewListener.

**(2) Writing carrier datagrams directly?** Accepted. Precedent: service/resolved/service.go:164 uses <code>i.listener.UDPConn().WriteMsgUDPAddrPort(responseBuffer.Bytes(), oob, source.AddrPort())</code> (echoes received OOB; it uses WriteMsgUDPAddrPort rather than WriteToUDPAddrPort to carry OOB). Direct WriteToUDPAddrPort is fine when no OOB is needed; mutex/ownership is yours — listener.Close() closes the socket. Alternatively use N.PacketConn wrappers from bufio (NewPacketConn) if you want buffer pooling/deadlines.

**(3) ExportKeyingMaterial on the std path?** Yes. common/tls aliases ConnectionState = crypto/tls.ConnectionState (common/tls/config.go:18), and aTLS.Conn has ConnectionState() (…/sing/common/tls/config.go:49-54); the value returned by tls.ServerHandshake()/tls.ClientHandshake() supports ExportKeyingMaterial, exactly like openfir/internal/security/security.go:182-183 uses it. Incompatibilities: REALITY and uTLS wrappers rebuild the state and drop the EKM closure (common/tls/reality_server.go:223-240; reality_client.go:291-308; utls_client.go:132-142); ECH over std TLS is fine (only utls ECH rejection retry path is involved at common/tls/client.go:147-167); kTLS wrapper (common/tls/ktls.go; std_server.go:485-496) is untested w.r.t. exporter — leave disabled. Exporter is also lost if you re-create ConnectionState yourself, so pass the one from the conn.

**(4) Outbound UDP via sing/common/uot?** API (…/sing/common/uot/client.go): <code>type Client struct { Dialer N.Dialer; Version uint8 }</code>; <code>DialContext(ctx, network, destination)</code> dials the UoT magic destination over TCP then DialEarlyConn; <code>ListenPacket(ctx, destination)</code> same; <code>DialConn(conn, isConnect, destination)</code>; <code>DialEarlyConn(conn, isConnect, destination)</code> = <code>NewLazyConn(conn, Request{IsConnect, Destination})</code>. anytls does: <code>&amp;uot.Client{Dialer: anytlsDialer(client.DialContext), Version: uot.Version}</code> (protocol/anytls/outbound.go:102-105) then DialContext/ListenPacket delegate (147-159). For OpenFIR's native UDP lane, prefer real UDP: implement UDP in DialContext/ListenPacket directly rather than UoT; UoT only as fallback for stream-only paths.

**(5) Single-port / same-port gotchas.** OS allows TCP+UDP same numeric port; no registry validation in sing-box; conflicts only same-socket-type and are resolved by reuse_addr (SO_REUSEADDR+SO_REUSEPORT unix; Windows only SO_REUSEADDR — …/common/control/reuse_unix.go:13-22, reuse_windows.go:7-13) and failure aborts box start (box.go:616-624). Gotchas: listen_port 0 means TCP and UDP choose different ephemeral ports — advertise listener.UDPAddr().Port (OpenFIR does this in its handshake: openfir/internal/engine/server.go:151-165, 359-366); netns binds require thread-locked syscall (handled by listener.ListenNetworkNamespace); bind_interface live rebinding only when bind_interface set; udp_fragment default affects PMTU discovery (control.Enable/DisableUDPFragment in listener_udp.go:41-51) — for large OpenFIR datagrams prefer disabling IP fragmentation and doing app-level sizing/FEC; TFO/TCP multipath only affect TCP; Proxy Protocol options are rejected (listener_tcp.go:22-26).

**(6) Deadline / batching / GSO on listener.UDPConn.** SetReadDeadline/SetWriteDeadline on *net.UDPConn work normally (sing-box can wrap with …/common/bufio/deadline if needed; router uses packet deadlines for sniffing, route/route.go:823-826). Batching: use bufio.CreatePacketBatchReadWaiter + bufio.NewPacketBatchWriter (recvmmsg/sendmmsg, …/common/bufio/wait.go:81-126, packet_batch.go:12-67), or simply reuse Listener.loopUDPInBatch/loopUDPOut by using listener.Start with PacketBatchHandler (common/listener/listener_udp.go:164-225). GSO/GRO: no public sing-box helper; it exists only inside the sagernet/quic-go fork (quic-go cache: connection.go:2597/2633, sys_conn_helper_linux.go:66-98, sys_conn_oob.go:465-510) — OpenFIR must port its own netio GSO; also set SO_RCVBUF/SO_SNDBUF yourself (listener.ListenUDP does not; only ListenPacket/dialers add 8 MiB via control.UDPSocketBuffer, listener_udp.go:23-25 vs 74-88).

## Appendix A — primary source index

sing-box: adapter/{lifecycle,inbound,outbound,handler,router,connections,network,upstream,v2ray}.go, adapter/{inbound,outbound}/manager.go, common/listener/*, common/mux/*, common/dialer/*, common/tls/*, common/badtls/*, common/sniff/sniff.go, common/uot/router.go, route/{route,conn,router,splice,dns,network}.go, option/{inbound,outbound,tls,multiplex,http,types,options,naive,shadowsocks,hysteria2,tuic}.go, protocol/{mixed,socks,http,naive,shadowsocks,vless,anytls,hysteria2,tuic,masque,tun,direct}/*, transport/http/{server,server_h3}.go, transport/trojan/*, box.go, include/{registry,quic,quic_stub}.go, constant/{timeout,network}.go.
sing (cached): C:\Users\Administrator\go\pkg\mod\github.com\sagernet\sing@v0.9.7-0.20261023115510-03a6cce64bf7 — common/network/*, common/bufio/*, common/buf/buffer.go, common/control/*, common/tls/config.go, common/uot/*, common/upstream.go.
sing-mux (cached): ...\sing-mux@v0.3.10-0.20260929204512-caf09fe32475 — protocol.go, client.go, server.go, session.go, padding.go.
sing-quic (workspace C:\Users\Administrator\Workspace\Go\sing-quic): quic.go, hysteria2/service.go; quic-go cached: connection.go, sys_conn*.go.
OpenFIR (read-only): internal/engine/{server,client}.go, internal/security/security.go, internal/netio/udp_linux.go, cmd/openfir/main.go.

## Appendix B — re-verify the single-port claim

~~~powershell
cd C:\Users\Administrator\Workspace\Go\sing-box
Select-String -Path common\listener\listener.go -Pattern 'NetworkTCP|NetworkUDP'
Select-String -Path common\listener\listener_tcp.go,common\listener\listener_udp.go -Pattern 'ListenPort'
Select-String -Path protocol\naive\inbound.go -Pattern 'ListenTCP|ConfigureHTTP3ListenerFunc'
Select-String -Path protocol\naive\quic\inbound_init.go -Pattern 'ListenUDP'
Select-String -Path service\resolved\service.go -Pattern 'Network:|WriteMsgUDPAddrPort'
Select-String -Path option\options.go,adapter\inbound\manager.go -Pattern 'duplicate'
~~~

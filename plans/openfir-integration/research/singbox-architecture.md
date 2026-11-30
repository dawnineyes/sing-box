# sing-box core architecture & "how to add a protocol X" checklist

> **Research report** for the OpenFIR → sing-box transport integration project.
> Read-only study of `C:\Users\Administrator\Workspace\Go\sing-box`.
> Tree: branch `testing`, commit `d542d013` (`git describe` = `v1.14.6-74-gd542d013`), 2026-11-30.
> Author: `sb-arch` (parallel researcher #1 of 3). Sibling reports: `openfir-wire-protocol.md` (wire format), `singbox-connection-layer.md` (connection/transport/TLS/UDP).
> Everything below was verified by reading the tree; line numbers are tied to `d542d013` and will drift on rebase.

---

## 0. TL;DR — the 12 facts that matter for this project

| # | Fact | Evidence |
|---|------|----------|
| 1 | The repo is a **fork** of `SagerNet/sing-box` (`origin` = `dawnineyes/sing-box`, `upstream` = `SagerNet/sing-box`), branch `testing`, 74 commits past `v1.14.6`. | `git remote -v`, `git describe` |
| 2 | Module path is `github.com/sagernet/sing-box`, **root package name is `box`** — that IS the public Go library API (`box.New(box.Options{...})`, `box.Context(...)`). The top-level `sing-box/` directory in this checkout is **not** a Go package: it is a stray, git-ignored notes dir (matches `.gitignore`'s `/sing-box` build-output rule). | `go.mod:1`, `box.go:1`, `.gitignore:9`, `git check-ignore -v sing-box/.txt` |
| 3 | Layering is strictly `option` (data) ← `adapter` (interfaces) ← `protocol` (impl) ← `include` (wiring). `adapter` never imports `protocol`; `common` never imports `protocol`; `dns` never imports `route`/`protocol`; only `route/dns.go:9` reaches into `protocol/dns` (legacy DNS outbound shim). | grep of internal imports (matrix in §2.2) |
| 4 | There is **no type switch over inbound/outbound types in the data path**. Protocols self-register into generic registries at `box.New` time through the `context`. | `include/registry.go:53-111`, `adapter/inbound/registry.go:15-27` |
| 5 | ⚠️ **`adapter.Connection`, `adapter.NewConnectionEx`, `registry.List()` do not exist in this version.** The modern equivalents are plain `net.Conn` / `N.PacketConn` + `adapter.ConnectionRouterEx.RouteConnectionEx(..., onClose)`, and `Registry.OptionTypes()` / `CreateOptions()`. | grep (§3.2, §4.2) |
| 6 | An inbound = `adapter.Inbound` (embeds `adapter.Lifecycle` + `Type()` + `Tag()`) + usually `adapter.ConnectionHandler` (`NewConnection`) and/or `adapter.PacketConnectionHandler`. An outbound = `adapter.Outbound` (`Type/Tag/Network/Dependencies` + `N.Dialer`). | `adapter/inbound.go:19-38`, `adapter/outbound.go:15-21` |
| 7 | The canonical minimum set of changed files to add a protocol is **exactly 16 files** — proven by upstream commit `14fd94e9 "Add snell protocol"`. | `git show --stat 14fd94e9` (§7.1) |
| 8 | Config structs live in `option/` (one file per protocol family), are JSON `snake_case` with `omitempty`, embed `ListenOptions` (inbound) or `DialerOptions`+`ServerOptions` (outbound) and the TLS container, and are decoded with **unknown-field rejection**. | `option/anytls.go:5-25`, `option/outbound.go:51`, `sing/common/json/badjson/merge_objects.go:56` |
| 9 | JSON schema is **generated from the registry into `docs/schema.json`** by `make schema` (`sing-box schema`); it is *not* checked by CI. Docs are **hand-written** EN + ZH markdown with an explicit `mkdocs.yml` nav entry. | `Makefile:33-34`, `cmd/sing-box/cmd_schema.go:35-45`, `mkdocs.yml:163-184` |
| 10 | CI only runs `golangci-lint` (6 GOOS via workflow matrix) + `go test ./...`; no `go generate`, no schema diff check, no doc lint. | `.github/workflows/lint.yml`, `.github/workflows/test.yml`, `.golangci.yml` |
| 11 | Build tags gate *whole protocol families* via paired `include/xxx.go` / `include/xxx_stub.go` files. QUIC protocols (`hysteria`, `hysteria2`, `tuic`) live behind `with_quic`. **This fork trimmed its default build tags**: `release/DEFAULT_BUILD_TAGS*` no longer include `with_utls`, `with_acme`, `with_clash_api`, `with_tailscale`, `with_naive_outbound`. | `include/quic.go:1`, `include/quic_stub.go:1`, `release/DEFAULT_BUILD_TAGS*` |
| 12 | `constant.Version` is a build-time ldflag (`var Version = "unknown"`), the dev tree is post-1.14.6 heading to 1.15 (`go 1.26.11` in `go.mod`; docs "sing-box 1.15 · Go 1.26.11", CI also tests `~1.27`). | `constant/version.go:3`, `Makefile:10`, `go.mod:3`, `docs/installation/build-from-source.md:9-11` |

**Environment limitation:** `go` is **not** installed / not on `PATH` in this session (`go version` → "not recognized"; only `%USERPROFILE%\go\pkg\mod` cache exists). I could **not** compile, run `make schema`, or run lint/tests. All statements below are source-reading, not build-verified.

---

## 1. Repo identity, version, toolchain

| Item | Value | Evidence |
|------|-------|----------|
| Module | `github.com/sagernet/sing-box` | `go.mod:1` |
| Go directive | `go 1.26.11` (no `toolchain` line) | `go.mod:3` |
| Root package | `package box` (public library entry point) | `box.go:1` |
| `constant.Version` | `var Version = "unknown"` — injected with `-X 'github.com/sagernet/sing-box/constant.Version=$(VERSION)'` | `constant/version.go:3`, `Makefile:9-10` |
| Version source of truth | `cmd/internal/read_tag` (git tag), used by `Makefile:7` | `Makefile:7` |
| Branch / remotes | `testing`; `origin https://github.com/dawnineyes/sing-box.git` (fork), `upstream https://github.com/SagerNet/sing-box.git` (fetch-only: `upstream no_push`) | `git remote -v` |
| Last upstream-ish version | `v1.14.6` + 74 commits | `git describe --tags` |
| Submodules | `clients/apple`, `clients/android`, `clients/desktop` (client GUIs, not needed) | `.gitmodules` |
| Binary entry | `./cmd/sing-box` (`main.go`, cobra commands) | `Makefile:12`, `cmd/sing-box/main.go` |

Fork-only commits that matter to us (top 3 of `git log`):

```
d542d013 Add fork-only release workflow and trim default build tags   # release/DEFAULT_BUILD_TAGS*
72540971 Bump version
1dba909c Sync tailssh with tailscale v1.106.1
```

`d542d013` reduced the default tag lists to `with_quic,with_dhcp,with_wireguard,badlinkname,tfogo_checklinkname0` (`+with_purego` on Windows). Consequence for OpenFIR: **uTLS / ECH-outbound / REALITY / ACME / Clash-API are not compiled by default in this fork's builds**, even though `docs/installation/build-from-source.md:52-70` still claims they are. `common/tls` is fully tag-gated (`utls_stub.go`, `reality_stub.go`, `acme_stub.go`, `ech_tag_stub.go`), so a new protocol must not hard-depend on those features.

---

## 2. Top-level layout and dependency direction

### 2.1 What each directory owns

| Dir | Owns | Key files (line counts) | Imports upward? |
|-----|------|------------------------|-----------------|
| `box.go` (root pkg `box`) | Public library: assemble all managers from `option.Options`, lifecycle, `Start/Close`, accessors `Router()/Inbound()/Outbound()/Network()`. Defines `box.Options` = embedded `option.Options` + `Context`, `PlatformLogWriter`, `NetworkNamespaceHolderArgs`. | `box.go` (700) | imports adapter/*, route, dns, log, option, transport-agnostic common, `protocol/direct` (only for the fallback direct outbound) |
| `adapter/` | **Interface-only layer**: Inbound/Outbound/Endpoint/Service/DNS/Router/Rule/Lifecycle/Network/ConnectionManager + registry & manager implementations that are protocol-agnostic. Also `adapter.InboundContext` (the per-connection metadata bag) and handler adapters. | `inbound.go` (236), `router.go` (146), `lifecycle.go` (156), `upstream.go` (168), `dns.go` (101), `connections.go` (18) | only `constant`, `log`, `option`, `common/*` (never `protocol/*` — grep: 0 hits) |
| `adapter/inbound|outbound|endpoint|service|certificate` subpackages | `Adapter` base structs (`NewAdapter`, `NewAdapterWithDialerOptions`) + generic `Register[Options]` registry + `Manager` (tag→instance map). | `registry.go` 80 lines each, `manager.go` 74–185 | same |
| `common/` | Cross-cutting *mechanisms*: `listener` (TCP/UDP listener w/ ListenOptions), `dialer` (dial-fields → `N.Dialer`), `tls` (server/client config + handshake wrappers over crypto/tls, uTLS, ECH, REALITY, kTLS), `uot`, `mux`, `sniff`, `interrupt`, `httpclient`, `certificate`, `taskmonitor`, `trafficcontrol`, `urltest`, `netns`, `process`, `geosite/geoip/srs`. | ~60 subdirs, e.g. `common/listener/listener.go` (270), `common/dialer/dialer.go` (156), `common/tls/*` | imports `adapter` (69 import lines), `option`, `constant`, `log` — but **not** `protocol` (0 hits) |
| `constant/` | String constants for every config `type` discriminator, protocol names, network names, timeouts, `ErrTLSRequired`, `Version`. Zero external sing-box deps (only `sing/common`). | `proxy.go` (131), `protocol.go` (22), `dns.go`, `rule.go`, `err.go` (7), `version.go` (3) | leaf; `option` imports `constant` |
| `option/` | **All config structs** + their custom JSON (un)marshalers + schema describers. No runtime logic. | `options.go` (166), `inbound.go` (184), `outbound.go` (202), `tls.go` (258), `schema.go` (71), + one file per protocol | imports only `constant` + `schema` (+ `sing/common/json*`) — **never** `adapter`/`protocol` |
| `schema/` | Hand-rolled JSON-Schema (draft 2020-12) builder: `Node`, `Builder`, `Describer`, `Generate`, `registryUnion` helpers. | `schema.go` (138), `generator.go` (414), `builder.go` (58), `generate.go` (25) | imports only `sing/common/json/badjson` |
| `protocol/` | One package per protocol: `protocol/<name>/{inbound.go,outbound.go,...}`. Each exports `RegisterInbound(*inbound.Registry)` / `RegisterOutbound(*outbound.Registry)` (sometimes `RegisterEndpoint`, `RegisterRealmService`). Wire codecs are usually thin wrappers over external `github.com/sagernet/sing-*` modules. | 27 dirs (§2.4) | imports `adapter`, `adapter/inbound|outbound`, `common/*`, `option`, `constant`, `log`, `transport/*`, `dns` — never `route` |
| `transport/` | Reusable *stream transports* (not protocols): `v2ray{http,httpupgrade,websocket,grpc,grpclite,quic}`, `http` (h2/h3/connect-udp/masque tunnels), `trojan` (mux/service helpers), `simple-obfs`, `sip003`, `wireguard`, `device` (tun stack), `v2raygrpc*`. | 16 dirs, ~150 files | imports `adapter`, `option`, `common/*` |
| `route/` | Routing engine: `Router` (rule matching, outbound selection, connection tracking), `ConnectionManager`, `NetworkManager`, rule-set implementations (`route/rule`), `splice` (fast path), neighbor/process/platform helpers, `ReferenceManager`. | `route.go` (894), `router.go` (310), `conn.go` (554), `rule/*` | imports `adapter`, `dns`, `option`, `common/*`, `log`; **only** `protocol/dns` (`route/dns.go:9`) |
| `dns/` | DNS engine: `Router` (1789 lines), `TransportManager`, `TransportRegistry`, transports in `dns/transport/*` (udp/tcp/tls/https/quic/h3/hosts/local/mdns/fakeip/resolved/dhcp…). | `router.go` (1789), `transport_registry.go` (80) | imports `adapter`, `option`, `common/*`, `log`; never `route`/`protocol` |
| `service/` | Long-lived services (config `services[]`): `api` (gRPC/daemon), `resolved`, `ssmapi`, `ccm`, `ocm`, `derp`, `origin_ca`, `oomkiller`, `powerreport`, `usbip`. | 11 dirs | imports `adapter`, `common/*`, `protocol/{dns,tailscale}` in 2 places |
| `experimental/` | Optional/aux subsystems: `clashapi` (Clash dashboard/API), `v2rayapi` (stats), `clashmode`, `cachefile`, `deprecated` (deprecation notices), `libbox` (mobile FFI), `boxdd` (daemon app), `locale`. | 8 dirs | imports everything incl. `protocol/*` in a few leaf places |
| `include/` | **The only wiring layer**: `include.Context(ctx)` + the six `Registry()` factories + build-tag-gated registration files (`quic.go`/`quic_stub.go`, `wireguard.go`, `acme.go`, `clashapi.go`, …). | `registry.go` (187), `quic.go` (37), `quic_stub.go` (78) | imports all `protocol/*` (31 import lines) |
| `log/` | Logger factory + `ContextLogger` alias, formatter, observable log for Clash API, levels, platform writer. | 11 files | imports `constant` only |
| `daemon/` | gRPC daemon (`sing-box run` as a service, `started_service.go` 2030 lines, protobufs). Protocol-agnostic; imports `protocol/group` only. | 15+ files | — |
| `cmd/` | CLI (`cmd/sing-box/*`: run, check, format, merge, geoip/geosite, rule-set, tools, api, generate, schema) + `cmd/internal/*` build tooling (`build`, `build_libbox`, `format_docs`, `read_tag`, `protogen`). | ~120 files | top of the graph |
| `docs/` | Hand-written MkDocs site: `docs/configuration/{inbound,outbound,shared,...}`, `docs/migration.md`, `docs/deprecated.md`, generated `docs/schema.json` (494 KB). | — | content |
| `test/` | **Separate Go module** (`module test`, `replace github.com/sagernet/sing-box => ../`) with end-to-end tests that start a real `box.Box`. | 45 `*_test.go` | depends on parent |
| `release/`, `.github/`, `Makefile`, `mkdocs.yml`, `.golangci.yml` | build/release/docs/CI config | — | — |

### 2.2 Dependency direction (measured)

Matrix of internal imports (count of import *lines* of `github.com/sagernet/sing-box/<target>` per importer dir, `d542d013`):

```
importer     adapter cmd common constant daemon dns experimental include log option protocol route schema service transport
(root box.go)      6    1      8        3      0    1            4       0   2      3      1      1      0       0         0
adapter            10    0      3        5      0    0            0       0  18     10      0      0      0       0         0
cmd                 5    8     20       14     36    2            1       2  49     14      1      2      1       0         0
common             69    0     62       53      0    1            2       0  15     45      0      2      0       1         0
constant            0    0      0        1      0    0            0       0   0      0      0      0      0       0         0
daemon              4    0      7        3      2    0            7       0   3      1      1      0      0       3         0
dns                24    0     20       20      0   31            1       0  16     18      0      2      0       1         0
experimental       28    0     19       20     27    4           22       4  22     15      5      2      2       9         0
include            57    0      2       14      0   18            4       0  16     16     31      0      0      10         2
option              0    0      1       16      0    0            0       0   0      0      0      0     34       0         0
protocol          147    0    119       62      0    9            3       0  62     68      2      1      0      10        32
route              76    0     22       24      0    2            5       0   7     21      1      3      0       0         0
service            35    0     20       17      1    5            0       0  19     20      2      0      0       0         0
transport          23    0     42       18      0    0            0       0   8     21      0      0      0       1        23
```

Rules that actually hold (verified by targeted greps):

| Rule | Evidence |
|------|----------|
| `constant` is a leaf (imports nothing internal except a self-reference). | matrix row `constant` |
| `option` depends only on `constant` + `schema`. | matrix row `option`; grep `option -> adapter/protocol` = 0 |
| `schema` depends only on `sing/common/json/badjson`. | `schema/schema.go:3-5` |
| `adapter` never imports `protocol` (0 hits). | grep `sing-box/protocol/` in `adapter/` = 0 |
| `common` never imports `protocol` (0 hits). | grep = 0 |
| `dns` never imports `route` nor `protocol` (0 hits). | grep = 0 |
| `protocol` never imports `route` (0 hits). | grep = 0 |
| `route` imports `protocol/dns` in exactly one file (legacy DNS outbound used by routing actions). | `route/dns.go:8-9` |
| `include` is the single place that imports ~all `protocol/*` packages. | `include/registry.go:22-41`, `include/quic.go:11-15` |
| `option` + `constant` + `schema` are safe for a *separately versioned* config package; `adapter` is the interface boundary an alternative protocol implementation must satisfy. | — |

**Practical implication for OpenFIR:** a new protocol package `protocol/openfir` may import `adapter`, `adapter/inbound|outbound`, `option`, `constant`, `log`, `common/{listener,dialer,tls,uot,interrupt}`, `transport/*`; it must **not** import `route`, `dns`, or `include` (that would be a cycle through `include`). The only file that must learn about the new package is `include/registry.go` (+ a stub file if tag-gated).

### 2.3 Boot sequence (`box.New`, `box.go:110-499`)

Order matters when adding a protocol; every constructor receives `ctx`, `router`, `logger`, `tag`, and typed options.

1. `service.ContextWithDefaultRegistry(ctx)`; pull the six registries out of the context (`box.go:116-142`); error if missing.
2. log factory (`174-185`); certificate store (`190-200`); netns manager (`201-206`).
3. Construct managers: `endpoint`, `inbound` (with endpoint mgr), `outbound` (with `route.final`), `dnsTransport`, `service`, `certificateProvider` (`208-219`), then `dnsRouter`, `connectionManager`, `networkManager`, `httpClientManager`, `router` (`220-242`).
4. Register all of the above in the context via `service.MustRegister[...]` so protocol constructors (and `common/dialer`) can resolve them **without** extra parameters (`214-238`).
5. Populate config in this order: **DNS servers → endpoints → inbounds → services → outbounds → certificate providers** (`264-388`). Tags default to the array index; an `adapter.InboundContext{Outbound: tag}` hack is injected into endpoint/outbound creation contexts (`289-295`, `352-358`).
6. `outboundManager.Initialize(direct fallback)` (`446-457`), `dnsTransportManager.Initialize(local fallback)` (`458-469`), `dnsRouter.Initialize`, `router.ValidateRuleActions()` (`470-477`).
7. `Box.PreStart()` → `preStart()` (`546-596`) and `Box.Start()` → `start()` (`598-664`): two-phase lifecycle with four stages.

Inbound construction happens **before** outbounds are created, but inbounds are only *started* after outbound/DNS/network initialization. A protocol whose `NewInbound` needs an outbound must not dial in the constructor.

### 2.4 `protocol/` inventory (27 packages)

`anytls, block, bridge, cloudflare, direct, dns, group(selector,urltest), http, hysteria, hysteria2, masque, mixed, naive(+naive/quic), openconnect, openvpn, redirect, shadowsocks, shadowtls, snell, socks, ssh, tailscale(+tailssh, tailcat_*), tor, trojan, tuic, tun, vless, vmess, wireguard`.

Naming convention: package name == config `type` string; `RegisterInbound`/`RegisterOutbound` exported from the package; constructors named `NewInbound`/`NewOutbound` and referenced by `inbound.Register[option.XInboundOptions](registry, C.TypeX, NewInbound)`.

---

## 3. `adapter/` interfaces in full detail

### 3.1 Core inbound / outbound

```go
// adapter/inbound.go:19-45
type Inbound interface {
	Lifecycle                     // Start(stage StartStage, scope *Scope) error  — NOT Start()/Close()
	Type() string                 // config discriminator, e.g. "anytls"
	Tag() string                  // user tag
}
type TCPInjectableInbound interface { Inbound; ConnectionHandler }   // :25-28
type UDPInjectableInbound interface { Inbound; PacketConnectionHandler } // :30-33
type InboundRegistry interface {
	option.InboundOptionsRegistry                                  // OptionTypes()/CreateOptions()
	Create(ctx, router Router, logger log.ContextLogger, tag string, inboundType string, options any) (Inbound, error)
}                                                                  // :35-38
type InboundManager interface {
	Lifecycle
	Inbounds() []Inbound
	Get(tag string) (Inbound, bool)
	Create(ctx, router, logger, tag, inboundType string, options any) error
}                                                                  // :40-45
```

```go
// adapter/outbound.go:15-60
type Outbound interface {
	Type() string
	Tag() string
	Network() []string        // ["tcp"], ["udp"], or both — shown in Clash API "udp" flag & used by dialer selection
	Dependencies() []string   // other outbound tags this one needs (detour/final/…); drives topological sort
	N.Dialer                  // github.com/sagernet/sing/common/network.Dialer
}
type OutboundWithPreferredRoutes interface { Outbound; PreferredDomain(*InboundContext, domain string) bool; PreferredAddress(*InboundContext, netip.Addr) bool }
type OutboundWithMultiplex interface { Outbound; MultiplexEnabled() bool }
type FlowOutbound interface { Outbound; tun.Port; PreMatchFlow(network string, destination netip.Addr) PreMatchAction }
type OutboundRegistry interface { option.OutboundOptionsRegistry; CreateOutbound(...) (Outbound, error) }
type OutboundManager interface { Lifecycle; Outbounds() []Outbound; Outbound(tag string) (Outbound, bool); Default() Outbound; Create(...) error }
type IdleConnectionKeeper interface { SetKeepIdleConnections(bool); CloseIdleConnections() }
type Referrer interface { References() (outbounds []string, dnsServers []string) }
```

`N.Dialer` is defined in the external module `github.com/sagernet/sing/common/network` (imported as `N` everywhere):

```go
type Dialer interface {
	DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error)
	ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error)
}
```

### 3.2 Connection model — no `adapter.Connection` (important correction)

The task brief mentions `adapter.Connection`, `adapter.PacketConnection` and `adapter.NewConnectionEx`. **They do not exist in this tree** (`grep "type Connection interface"` → 0 hits; `grep adapter\.Connection` → 0 hits). The historical v1.8-era `adapter.Connection` (a `net.Conn` + `Reader`/`Writer` multiplex abstraction) was replaced by:

| Old (≤ ~1.8) | Now (`d542d013`) |
|---|---|
| `adapter.Connection` interface | plain `net.Conn`; packet side = `N.PacketConn` (`sing/common/network`) |
| `adapter.NewConnectionEx(...)` helper | `adapter.NewRouteHandler(metadata, router)` / `adapter.NewRouteContextHandler(router)` / `adapter.NewUpstreamHandler` / `adapter.NewUpstreamContextHandler` returning `adapter.UpstreamHandlerAdapter` (`adapter/upstream.go:16-168`) |
| `inbound.NewConnectionEx` message | `N.TCPConnectionHandlerEx.NewConnectionEx(ctx, conn, source, destination, onClose)` where the interface lives in `sing/common/network` (see `transport/v2raywebsocket/server.go:118`, `transport/trojan/service.go:107`) |
| `router.RouteConnection` | `router.RouteConnectionEx(ctx, conn, metadata, onClose)` (+ deprecated `RouteConnection`) |

So the idiomatic inbound wiring is:

```go
// style A: inbound receives raw conns from common/listener and routes them itself
func (h *Inbound) NewConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	metadata.Inbound = h.Tag()
	metadata.InboundType = h.Type()
	h.router.RouteConnectionEx(ctx, conn, metadata, onClose)     // h.router is adapter.ConnectionRouterEx
}
// style B: hand a protocol "service" an adapter.UpstreamHandlerAdapter
service := anytls.NewMultiService[string](anytls.ServiceOptions{Handler: adapter.NewUpstreamContextHandler(h.newConnectionEx, h.newPacketConnectionEx)})
```

### 3.3 Interface inventory (the ones a protocol touches)

| Interface | File:line | Signature (abridged) |
|---|---|---|
| `Lifecycle` | `adapter/lifecycle.go:53` | `Start(stage StartStage, scope *Scope) error` |
| `SimpleLifecycle` | `adapter/lifecycle.go:17` | `Start() error; Close() error` |
| `LifecycleService` | `adapter/lifecycle.go:57` | `Name() string; Lifecycle` |
| `StartStage` | `adapter/lifecycle.go:22-36` | `StartStateInitialize, StartStateStart, StartStatePostStart, StartStateStarted` |
| `Scope` | `adapter/lifecycle.go:62-142` | `Context()`, `Add(func() error)`, `Start(name, Lifecycle, stage)`, `Close()`; LIFO cleanup |
| `ConnectionHandler` | `adapter/handler.go:12` | `NewConnection(ctx, conn net.Conn, metadata InboundContext, onClose N.CloseHandlerFunc)` |
| `PacketHandler` | `adapter/handler.go:16` | `NewPacket(buffer *buf.Buffer, source M.Socksaddr)` |
| `PacketConnectionHandler` | `adapter/handler.go:28` | `NewPacketConnection(ctx, conn N.PacketConn, metadata InboundContext, onClose)` |
| `UpstreamHandlerAdapter` | `adapter/handler.go:32` | `N.TCPConnectionHandlerEx; N.UDPConnectionHandlerEx` |
| `Router` | `adapter/router.go:17-30` | `Lifecycle; ConnectionRouter; PreMatch; HijackDNSPacket; ConnectionRouterEx; RuleSet(tag); Rules(); NeedFindProcess(); NeedFindNeighbor(); NeighborResolver(); AppendTracker(); ResetNetwork()` |
| `ConnectionRouterEx` | `adapter/router.go:108-112` | `RouteConnection(ctx, conn, metadata) error` + `RouteConnectionEx(ctx, conn, metadata, onClose)`; same for packet |
| `ConnectionTracker` | `adapter/router.go:96-100` | `RoutedConnection/RoutedPacketConnection/RoutedFlow` (Clash API/v2ray stats) |
| `ConnectionManager` | `adapter/connections.go:10-18` | `TrackConn(net.Conn) net.Conn; TrackPacketConn(net.PacketConn); NewConnection(...); NewPacketConnection(...)` |
| `DNSRouter` | `adapter/dns.go:16-25` | `Exchange/ExchangeAsync/Lookup/ClearCache/LookupReverseMapping/LookupECHPublicName/ResetNetwork` |
| `DNSTransport` | `adapter/dns.go:61-71` | `Lifecycle; Type; Tag; Dependencies; Reset; Exchange; ExchangeAsync` |
| `Endpoint` | `adapter/endpoint.go:10-16` | `Lifecycle; Type; Tag; Outbound; IsEndpoint()` — endpoints are *also* outbounds |
| `Service` | `adapter/service.go:10-14` | `Lifecycle; Type; Tag` |
| `Rule` / `HeadlessRule` / `DNSRule` / `RuleAction` | `adapter/rule.go:9-35` | `Match(*InboundContext) bool`, `String()`, `Type()`, `Action()` |
| `RuleSet` | `adapter/router.go:114-126` | `Name/StartContext/Metadata/ExtractIPSet/IncRef/DecRef/Cleanup/RegisterCallback/Close/HeadlessRule` |
| `NetworkManager` | `adapter/network.go:16-44` | interface discovery, default interface, marks, protect func, monitors, WIFI state |
| `PlatformInterface` | `adapter/platform.go:12` | mobile/desktop hooks (`Initialize`, auto-redirect, bridge, …) |
| `OutboundGroup` / `URLTestGroup` | `adapter/experimental.go:152-163` | selector/urltest contracts |
| `InterfaceUpdateListener` | `adapter/network.go:57` | `InterfaceUpdated(ctx)` — optional on outbounds that must reset sessions |
| `IdleConnectionKeeper` | `adapter/outbound.go:53` | used by `route/reference.go`/`referenceManager.CloseIdleConnections()` |
| `Referrer` | `adapter/outbound.go:58` | declares outbound/DNS-server references for lifecycle |
| `NeighborResolver`, `FakeIPStore/Storage/Transport`, `CertificateStore/Provider`, `CacheFile`, `V2RayServer`, `TailscaleEndpoint`, `OpenConnectEndpoint`, `OpenVPNEndpoint`, `ManagedSSMServer` | various | subsystem-specific, not needed for a plain proxy protocol |

### 3.4 `adapter.InboundContext` — the metadata bag (`adapter/inbound.go:47-120`)

Carries everything a rule can match; created by the inbound, mutated by router/sniffer/DNS. Fields a new protocol must (or may) set:

| Field(s) | Set by | Notes |
|---|---|---|
| `Inbound`, `InboundType` | inbound, in `NewConnection`/`NewPacketConnection` | **must** be set — used by rules + Clash API |
| `Source`, `Destination` (`M.Socksaddr`) | inbound / listener | destinations may be FQDN (proxy protocols) |
| `Network` | router (`N.NetworkTCP`/`"udp"`) | |
| `User` | inbound after auth | shown in logs/Clash |
| `Domain`, `Protocol`, `Client`, `SniffContext`, `SnifferNames`, `SniffError` | sniffer | |
| `Outbound`, `OutboundChain`, `RouteRule`, `RouteOutbound` | router/tracker | |
| `InboundDetour`, `LastInbound` | legacy inbound chaining (`Deprecated: implement in rule action`) | one protocol-adjacent path remains: `route/route.go:69-87` |
| `OriginDestination`, `RouteOriginalDestination`, `UDPDisableDomainUnmapping`, `UDPConnect`, `UDPTimeout`, `TLSFragment*`, `TLSSpoof*` | rule actions | |
| `IPVersion`, `DestinationAddresses`, `DNSResponse`, `NamedDNSResponses`, `FakeIP`, `QueryType`, `SourceMACAddress`, `SourceHostname`, `ProcessInfo`, geo fields | router/DNS/platform | |
| rule-cache flags (`SourceAddressMatch`, `DeferredIPCIDRMatchGroups`, …) | router | reset with `ResetRuleCache()` |

Helpers: `adapter.WithContext(ctx, &metadata)` (`:210`), `adapter.ContextFrom(ctx)` (`:214`), `adapter.ExtendContext(ctx)` (`:222`, copy-on-write + returns the new pointer), `adapter.ContextForMultiplexSession(ctx)` (`:199`, resets outbound-only metadata for mux sessions).

### 3.5 Base implementations to embed

| Base | File | What you get | Example |
|---|---|---|---|
| `inbound.Adapter` | `adapter/inbound/adapter.go:3-21` | `Type()`, `Tag()` from `NewAdapter(type, tag)` | `anytls.Inbound` embeds it (`protocol/anytls/inbound.go:29-36`) |
| `outbound.Adapter` | `adapter/outbound/adapter.go:7-45` | `Type/Tag/Network/Dependencies`; `NewAdapter(type, tag, network, deps)`; `NewAdapterWithDialerOptions(type, tag, network, dialOptions)` auto-adds `dialOptions.Detour` as dependency (`:23-29`) | `anytls.Outbound` (`protocol/anytls/outbound.go:33-42`) |
| `adapter.Lifecycle` impl | hand-written | `Start(stage, scope)`; typical: `if stage != adapter.StartStateStart { return nil }`, then `listener.Start()` + `scope.Add(listener.Close)`; outbounds usually act on `StartStateInitialize` and `scope.Add(client.Close)` | `protocol/snell/inbound.go:122-132`, `protocol/anytls/outbound.go:92-107` |
| `inbound/outbound.Register[Options]` | `adapter/*/registry.go:17-27` | generic constructor adapter; handles nil options via `common.PtrValueOrDefault` | |
| handler adapters | `adapter/upstream.go:16-168` | `NewUpstreamHandler(metadata, connFn, pktFn)`, `NewUpstreamContextHandler(connFn, pktFn)`, `NewRouteHandler(metadata, router)`, `NewRouteContextHandler(router)` | `protocol/vmess/inbound.go:69`, `protocol/anytls/inbound.go:60` |
| `uot.NewRouter(router, logger)` | `common/uot/router.go:23` | wraps a `ConnectionRouterEx` so a magic destination FQDN is transparently turned into a `N.PacketConn` (UDP-over-TCP) | `protocol/anytls/inbound.go:41`, `protocol/snell/inbound.go:44` |
| `listener.New(listener.Options{...})` | `common/listener/listener.go:68-85` | full ListenOptions handling: TCP+UDP, TFO, keep-alive, reuse_addr, netns, marks, UDP fragment, detour (`options.Listen.Detour`) | §6 of `singbox-connection-layer.md` |
| `dialer.New/NewWithOptions` | `common/dialer/dialer.go:32-102` | turns `option.DialerOptions` into `N.Dialer`, incl. detour via `OutboundManager`, domain resolution via `DNSTransportManager`, network strategy, TFO, bind-interface | |
| `tls.NewServer / tls.ServerHandshake / tls.NewClientWithOptions / tls.NewDialer` | `common/tls/server.go:22,30,48`, `client.go:59,79,108,132` | TLS server/client configs honoring all `option.InboundTLSOptions` / `OutboundTLSOptions` (ALPN, versions, certs, ECH, REALITY, uTLS, kTLS, handshake timeout); `tls.Dialer.DialTLSContext(ctx, server)` | `protocol/anytls/*`, `protocol/tuic/*`, `protocol/hysteria2/*` |

### 3.6 Registries and managers (concrete)

`Registry` = `map[string]optionsConstructor func() any` + `map[string]constructor func(..., options any) (...)`, guarded by a mutex (`adapter/inbound/registry.go:36-40`). `Manager` = ordered slice + tag map + duplicate-tag rejection (`adapter/inbound/manager.go:14-74`; outbound manager additionally does dependency topological sort with cycle reporting, `adapter/outbound/manager.go:92-141`, and default-outbound selection `:38-63`).

---

## 4. Registration mechanism

### 4.1 Generic registration (typed constructor, untyped storage)

```go
// adapter/inbound/registry.go:15-27   (outbound/endpoint/service/certificate identical)
type ConstructorFunc[T any] func(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, options T) (adapter.Inbound, error)

func Register[Options any](registry *Registry, outboundType string, constructor ConstructorFunc[Options]) {
	registry.register(outboundType, func() any { return new(Options) },
		func(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, rawOptions any) (adapter.Inbound, error) {
			var options *Options
			if rawOptions != nil { options = rawOptions.(*Options) }
			return constructor(ctx, router, logger, tag, common.PtrValueOrDefault(options))
		})
}
```

Three things happen from one `Register` call:
1. `CreateOptions(type)` returns a **zero `*Options`** — used by the JSON decoder before it knows the concrete type (`option/inbound.go:42`).
2. `Create(type, rawOptions)` returns the constructed adapter — used by the manager.
3. `OptionTypes()` returns the sorted type list — used **only** for JSON-schema `oneOf` generation (`option/schema.go:19`).

### 4.2 Registry public surface — there is no `List()`

| Method | File:line | Purpose | Consumers |
|---|---|---|---|
| `Register[Options](registry, typeString, ctor)` | `adapter/inbound/registry.go:17`, outbound `:17`, endpoint/service/certificate `:17` | declare a protocol | protocol packages' `RegisterInbound/RegisterOutbound` |
| `OptionTypes() []string` | `adapter/inbound/registry.go:49-53` | **sorted** list of registered type strings | `option/schema.go:19` only (schema `oneOf`) |
| `CreateOptions(typeString) (any, bool)` | `:55-63` | allocate zero options value | `option/inbound.go:42`, `option/outbound.go:47`, `option/endpoint.go:39`, `option/dns.go:135` |
| `Create(ctx, router, logger, tag, typeString, options) (Inbound, error)` | `:65-73` | construct | `adapter/inbound/manager.go:61` |
| `CreateOutbound(...)` | `adapter/outbound/registry.go:65` | construct | `adapter/outbound/manager.go:169` |
| `CreateDNSTransport(...)` | `dns/transport_registry.go:65` | construct DNS transport | `box.go:459` |

If code wants "all inbound types" at runtime it uses **managers**, not registries: `Box.Inbound().Inbounds()`, `Box.Outbound().Outbounds()` (`box.go:678-688`).

### 4.3 `include/registry.go` — the central wiring file

`include/registry.go` builds the six registries eagerly in this order:

| Function | Lines | Contents |
|---|---|---|
| `Context(ctx)` | `49-51` | `box.Context(ctx, InboundRegistry(), OutboundRegistry(), EndpointRegistry(), DNSTransportRegistry(), ServiceRegistry(), CertificateProviderRegistry())` |
| `InboundRegistry()` | `53-80` | tun, redirect, tproxy, direct, socks, http, mixed, shadowsocks, snell, vmess, trojan, naive, shadowtls, vless, anytls, then `registerQUICInbounds`, `registerCloudflaredInbound`, `registerTailcatInbound`, `registerStubForRemovedInbounds` |
| `OutboundRegistry()` | `82-111` | direct, bridge, block, selector, urltest, socks, http, shadowsocks, snell, vmess, trojan, naive (tag-gated), tor, ssh, shadowtls, vless, anytls, QUIC outbounds, tailcat, removed stubs |
| `EndpointRegistry()` | `113-123` | wireguard, openconnect, openvpn ×2, masque ×2, tailscale |
| `DNSTransportRegistry()` | `125-145` | tcp/udp/tls/https + hosts/local/mdns/fakeip/resolved + QUIC/dhcp/tailscale/openconnect/openvpn |
| `ServiceRegistry()` | `147-162` | api, resolved, ssmapi + QUIC realm, derp, ccm, ocm, oom-killer, usbip |
| `CertificateProviderRegistry()` | `164-172` | acme, tailscale, cloudflare-origin-ca |
| `registerStubForRemoved*` | `174-187` | registers *removed* types (`shadowsocksr`, outbound `wireguard`, dns `legacy`) with constructors that return a migration error — this is the pattern for deprecating a type without breaking config decode |

### 4.4 How the public library / CLI build instances

`include.Context` is the only supported entry; the registries must be in the context **before** config unmarshalling, because `option.Inbound.UnmarshalJSONContext` looks `InboundOptionsRegistry` up in the ctx and fails with "missing inbound fields registry in context" (`option/inbound.go:38-45`).

| Consumer | Code |
|---|---|
| CLI (`sing-box run/check`) | `cmd/sing-box/cmd.go:73` → `globalCtx = include.Context(service.ContextWith(globalCtx, deprecated.NewStderrManager(...)))`; then `cmd_run.go`/`cmd_check.go:30-43` → `box.New(box.Options{Context: ctx, Options: options})` |
| Go library user / integration tests | `test/box_test.go:34-36` `globalCtx = include.Context(context.Background())`; `:52-56` `box.New(box.Options{Context: ctx, Options: options})` then `instance.Start()` |
| Mobile FFI (`libbox`) | `experimental/libbox/config.go:29-41` builds its own `box.Context(...)` from `include.*Registry()` (so it can inject a platform DNS transport) — the model for a **fork-private registry** if OpenFIR should not live in `include` |
| Alternate registries without touching `include` | `box.Context(ctx, in, out, ep, dns, svc, cert)` is exported (`box.go:71-108`) and only fills registries that are absent — so a downstream module can compose its own `include2.Context()` |

Note on ordering inside `include.Context`: registries are only installed if absent (`box.go:80-106`), so a caller can pre-seed a custom registry and `include.Context` will not overwrite it. This is the cleanest hook for an experimental protocol.

### 4.5 Build-tag gated registration (paired files)

Pattern: `include/<feature>.go` with `//go:build with_<feature>` registering real constructors; `include/<feature>_stub.go` with `//go:build !with_<feature>` registering constructors that return `C.ErrQUICNotIncluded` / similar. This keeps `include/registry.go` build-tag-free.

| Feature tag | Real file | Stub file | Notes |
|---|---|---|---|
| `with_quic` | `include/quic.go:1` | `include/quic_stub.go:1` | hysteria, tuic, hysteria2 inbounds/outbounds, QUIC DNS transports, hysteria realm service, naive HTTP3 |
| `with_wireguard` | `include/wireguard.go` | `include/wireguard_stub.go` | WireGuard endpoint |
| `with_dhcp` | `include/dhcp.go` | `include/dhcp_stub.go` | DHCP DNS transport |
| `with_acme` | `include/acme.go` | `include/acme_stub.go` | ACME certificate provider |
| `with_clash_api` | `include/clashapi.go` | `include/clashapi_stub.go` | Clash dashboard/API |
| `with_v2ray_api` | `include/v2rayapi.go` | `include/v2rayapi_stub.go` | stats API |
| `with_naive_outbound` | `include/naive_outbound.go` | `include/naive_outbound_stub.go` | NaiveProxy outbound |
| `with_tailscale`, `with_ccm`, `with_ocm`, `with_openconnect`, `with_openvpn`, `with_cloudflared`, `with_usbip` | same pattern | | |

Design choice for OpenFIR: **no tag needed** unless the wire protocol requires a heavyweight/non-portable dependency (e.g. QUIC). If it does, add `include/openfir.go` + `include/openfir_stub.go` and extend `release/DEFAULT_BUILD_TAGS*`, `.golangci.yml:4-15`, `docs/installation/build-from-source.md`, plus the release workflows (`release/DEFAULT_BUILD_TAGS` consumed by `Makefile:3` and `.github/workflows/fork-release.yml:77,93`).

---

## 5. `option/` package — exact config shape for a new protocol

### 5.1 Top-level document and strict decoding

```go
// option/options.go:14-33
type _Options struct {
	RawMessage  json.RawMessage  "json:\"-\""        // (tags abbreviated: real file has back-ticked struct tags)
	CommentsSet *json.CommentSet "json:\"-\""
	Schema      string           "json:\"$schema,omitempty\" examples:\"https://sing-box.sagernet.org/schema.json\""
	Log *LogOptions "json:\"log,omitempty\""; DNS *DNSOptions "json:\"dns,omitempty\""; NTP *NTPOptions "json:\"ntp,omitempty\""
	Certificate *CertificateOptions "json:\"certificate,omitempty\""
	CertificateProviders []CertificateProvider "json:\"certificate_providers,omitempty\""
	HTTPClients []HTTPClient "json:\"http_clients,omitempty\""
	NetworkNamespaces []NetworkNamespace "json:\"network_namespaces,omitempty\""
	Endpoints []Endpoint "json:\"endpoints,omitempty\""
	Inbounds  []Inbound  "json:\"inbounds,omitempty\""
	Outbounds []Outbound "json:\"outbounds,omitempty\""
	Route *RouteOptions "json:\"route,omitempty\""
	Services []Service "json:\"services,omitempty\""
	Experimental *ExperimentalOptions "json:\"experimental,omitempty\""
}
type Options _Options      // alias so methods don't leak into JSON
```

(The tags above are rendered without back-ticks for markdown safety; the literal source is `option/options.go:14-31`.)

Top-level decode: `Options.UnmarshalJSONContext` uses `json.NewDecoderContext(...).DisallowUnknownFields()` then `checkOptions` (`option/options.go:39-48`). `checkOptions` only validates **tag uniqueness** for inbounds/outbounds+endpoints/cert providers/http clients (`:79-166`). There is **no `option/*/validate` layer** (`grep "func .*Validate" option/` → 0 hits): semantic validation lives in each protocol's `NewInbound`/`NewOutbound` and is reported by `sing-box check`, which simply calls `box.New` + `Close` (`cmd/sing-box/cmd_check.go:29-43`).

### 5.2 Polymorphic container decoding (how `"type": "x"` finds your struct)

```go
// option/inbound.go:16-68
type _Inbound struct {
	Type    string "json:\"type\""
	Tag     string "json:\"tag,omitempty\""
	Options any    "json:\"-\""
}
func (h *Inbound) UnmarshalJSONContext(ctx context.Context, content []byte) error {
	err := json.UnmarshalContext(ctx, content, (*_Inbound)(h))          // 1. read "type"/"tag"
	registry := service.FromContext[InboundOptionsRegistry](ctx)        // 2. registry from ctx
	options, loaded := registry.CreateOptions(h.Type)                   // 3. zero *YourOptions
	if !loaded { return E.New("unknown inbound type: ", h.Type) }
	err = badjson.UnmarshallExcludedContext(ctx, content, (*_Inbound)(h), options) // 4. decode rest into it
	if listenWrapper, isListen := options.(ListenOptionsWrapper); isListen {       // 5. reject removed legacy fields
		if listenWrapper.TakeListenOptions().InboundOptions != (InboundOptions{}) { return E.New(...) }
	}
	h.Options = options
	return nil
}
```

`badjson.UnmarshallExcludedContext` finishes with `json.UnmarshalContextDisallowUnknownFields` (`sing/common/json/badjson/merge_objects.go:56`, verified in module cache), so **any unknown key inside your options struct is a hard error** — typos in the new protocol's fields are caught at parse time. Outbound (`option/outbound.go:34-63`), Endpoint (`option/endpoint.go:30-49`), DNSServer (`option/dns.go:120-146`) follow the identical pattern.

### 5.3 The exact struct shape a new protocol must add

Conventions (all verifiable in `option/`):
* one file `option/<proto>.go` (lowercase, no underscores; e.g. `anytls.go`, `hysteria2.go`, `snell.go`);
* inbound options struct name = `<Proto>InboundOptions`, outbound = `<Proto>OutboundOptions`;
* embed `ListenOptions` for inbounds (positional embedding, no tag);
* embed `DialerOptions` + `ServerOptions` for outbounds (`DialerOptions` first);
* embed `InboundTLSOptionsContainer` / `OutboundTLSOptionsContainer` if TLS is used (adds `"tls": {...}`);
* JSON tags: lowercase snake_case, `omitempty` on everything except fields that are semantically required (`option/snell.go:21,80` use bare `json:"psk"`, `option/outbound.go:184` uses bare `json:"server"`);
* document enum values with the `enum:"a,b,c"` tag (schema + docs generator pick it up: `option/tls.go:110,131`), example lists with `examples:"..."`, hide a field from the schema with `schema:"omit"`, cross-reference another config tag with `reference:"outbound"|"dns_server"|...`;
* if the protocol uses the `<proto>_user` list convention, define `<Proto>User` struct (`option/anytls.go:12-15`).

Minimal real example (`option/anytls.go:5-25`, field names verbatim; struct tags abbreviated):

```go
type AnyTLSInboundOptions struct {
	ListenOptions
	InboundTLSOptionsContainer
	Users         []AnyTLSUser               "json:\"users,omitempty\""
	PaddingScheme badoption.Listable[string] "json:\"padding_scheme,omitempty\""
}
type AnyTLSUser struct {
	Name     string "json:\"name,omitempty\""
	Password string "json:\"password,omitempty\""
}
type AnyTLSOutboundOptions struct {
	DialerOptions
	ServerOptions
	OutboundTLSOptionsContainer
	Password                 string             "json:\"password,omitempty\""
	IdleSessionCheckInterval badoption.Duration "json:\"idle_session_check_interval,omitempty\""
	IdleSessionTimeout       badoption.Duration "json:\"idle_session_timeout,omitempty\""
	MinIdleSession           int                "json:\"min_idle_session,omitempty\""
	ClientMetadata           string             "json:\"client_metadata,omitempty\""
}
```

The JSON in the docs pages is hand-copied from these tags, so keep names in sync.

### 5.4 Listen / Dial / Server / TLS field reference (what you inherit for free)

**`option.ListenOptions`** (`option/inbound.go:79-103`) — inherited by every inbound:

| JSON | Go | Notes |
|---|---|---|
| `listen` | `*badoption.Addr` | `option.ListenOptions.Listen.Build(netip.IPv4Unspecified())` |
| `listen_port` | `uint16` | |
| `bind_interface`, `routing_mark`, `reuse_addr`, `netns`, `detour` | | `netns` has `reference:"network_namespace"`, `detour` `reference:"inbound"` |
| `disable_tcp_keep_alive`, `tcp_keep_alive`, `tcp_keep_alive_interval`, `tcp_fast_open`, `tcp_multi_path` | | |
| `udp_fragment`, `udp_timeout` | `*bool`, `UDPTimeoutCompat` | `udp_timeout` accepts int (seconds) or duration string (`:151-171`) |
| (removed) `proxy_protocol`, `proxy_protocol_accept_no_header`, legacy `InboundOptions` | `schema:"omit"` | rejected at decode (`option/inbound.go:50-55`) |

**`option.DialerOptions`** = `Detour string` + `AbstractDialerOptions` (`option/outbound.go:80-112`): `detour`, `bind_interface`, `inet4_bind_address`, `inet6_bind_address`, `bind_address_no_port`, `protect_path`, `routing_mark`, `reuse_addr`, `netns`, `connect_timeout`, `tcp_fast_open`, `tcp_multi_path`, `disable_tcp_keep_alive`, `tcp_keep_alive`, `tcp_keep_alive_interval`, `udp_fragment`, `domain_resolver` (string or object — `DomainResolveOptions` has dual JSON form, `:114-168`), `network_strategy`, `network_type`, `fallback_network_type`, `fallback_delay`; deprecated `domain_strategy` (`schema:"omit"`).

**`option.ServerOptions`** (`option/outbound.go:183-201`): `server`, `server_port`, plus helpers `Build() M.Socksaddr` and `ServerIsDomain()`.

**TLS** (`option/tls.go`): `InboundTLSOptions` (`:13-41`) and `OutboundTLSOptions` (`:108-138`) — enabled, server_name, insecure, alpn, min/max version, cipher_suites, curve_preferences, certificate/key (+paths), client auth, kTLS, handshake_timeout, certificate_provider, ECH, reality, and on the outbound side engine/disable_sni/fragment/utls/spoof. Embedding the *Container* is enough for config; you still have to call `tls.NewServer`/`tls.NewClientWithOptions` yourself.

**Multiplex** (`option/multiplex.go`): `InboundMultiplexOptions{enabled,padding,brutal}`, `OutboundMultiplexOptions{...,protocol enum:h2mux,smux,yamux,...}`.

### 5.5 Schema integration (how options become JSON schema)

* Any type may implement `schema.Describer` — `DescribeSchema(builder schema.Builder) (*schema.Node, error)` (`schema/builder.go:17-19`). `option.Options`, `DNSOptions`, `Inbound`, `Outbound`, `Endpoint`, `DNSServer` all do (`option/options.go:50`, `option/dns.go:51`, `option/inbound.go:60`, `option/outbound.go:65`, `option/endpoint.go:51`, `option/dns.go:148`).
* Fields are reflected by `builder.FlattenStruct`; tags honored: `json`, `enum`, `schema:"omit"`, `examples`, `reference`, plus custom types' `DescribeSchema` (e.g. `UDPNATBehavior` `option/inbound.go:147`, `DomainStrategy` `option/types.go:132`, `UDPTimeout` `option/inbound.go:167`).
* Unions: `option.registryUnion(builder, registry, excludeTypes, withTag)` iterates `OptionTypes()`, honors `schema.Describer`, and injects `"type": const` (+ optional `"tag"`) via `prependTypeTag` (`option/schema.go:17-71`). This is why **registering is enough** for the new protocol to appear in `schema.json` — no schema file to edit by hand.
* Discriminated sub-unions inside a protocol: `schema.DiscriminatedUnion(builder, "version", true, []schema.UnionVariant{...}, buildBase)` (`schema/builder.go:27-58`, used by Snell v5/v6 and Hysteria2 obfs/masquerade).

### 5.6 Migration patterns (there is **no** `option/migration.go`)

`grep "func .*Migrate" option/` → none; the file `option/migration.go` **does not exist** in this tree (full `option/` listing has no such file). Migration is done with four local mechanisms:

| Mechanism | Where | What it looks like |
|---|---|---|
| **Base + extension struct** (for adding/renaming fields without breaking old JSON) | `option/dns.go:18-28` (`RawDNSOptions` + `DNSOptions{RawDNSOptions}`), `option/dns.go:184-190` (`RawLocalDNSServerOptions` + `LocalDNSServerOptions`), `option/simple.go:28-39` (`_HTTPInboundOptions` + `HTTPInboundOptions`), `option/snell.go:12-25`, `option/hysteria2.go:64-70` | private `_X` struct carries raw shape; exported `X` alias adds methods; `MarshalJSON`/`UnmarshalJSON` call `badjson.MarshallObjects`/`UnmarshallExcluded` to split by discriminator |
| **Reject-on-decode of removed fields** | `option/dns.go:30-49` (`removedLegacyDNSOptions.FakeIP`), `option/inbound.go:50-55` (legacy inbound fields), `option/outbound.go:43-46` (DNS outbound), `include/registry.go:174-187` | decode the removed key, return a message with version + link to `https://sing-box.sagernet.org/migration/#...` |
| **Runtime deprecation notice** (`deprecated.Report`) | `experimental/deprecated/constants.go` (`Note{Name,Description,DeprecatedVersion,ScheduledVersion,EnvName,MigrationLink}` + `var Options = []Note{...}`), `experimental/deprecated/manager.go`; called from `box.go:390`, `common/dialer/dialer.go:90,132`, `include/*` | prints once per process, also exposed via env name; `docs/deprecated.md` is the human list |
| **Docs** | `docs/migration.md` (per-migration section with anchors referenced by the error messages), `docs/deprecated.md` | must be updated when adding/removing/renaming an option |

For a brand-new protocol no migration is needed; the pattern to follow if the protocol is later renamed is: keep the old `type` string registered to a constructor that returns `E.New("X is deprecated in 1.x.0 and removed in 1.y.0, checkout migration: ...")` (exact precedent: `include/registry.go:174-187`).

---

## 6. JSON schema + docs pipeline

### 6.1 Schema generation chain

```
option.Options.DescribeSchema(builder)        option/options.go:50-59
  └─ builder.FlattenStruct(reflect.TypeFor[Options]())
       └─ field type Inbound  →  option.Inbound.DescribeSchema     option/inbound.go:60-68
            └─ registryUnion(builder, InboundOptionsRegistry, [shadowsocksr], true)   option/schema.go:17
                 └─ for each registry.OptionTypes(): CreateOptions(t) → DescribeSchema/FlattenStruct → prependTypeTag
schema.Generate(ctx, reflect.TypeFor[option.Options]())   schema/generate.go:9-25   → JSON bytes + "$defs"
```

Invocation: `sing-box schema [-o file]` (`cmd/sing-box/cmd_schema.go:18-45`; `generateSchema` calls `schema.Generate(include.Context(context.Background()), reflect.TypeFor[option.Options]())`), wired as `make schema` → `go run ... schema -o docs/schema.json` (`Makefile:33-34`). Mobile: `libbox.GenerateConfigSchema()` (`experimental/libbox/config.go:264-270`).

**Therefore registering the protocol automatically adds it to the schema**; the only manual step is regenerating and committing `docs/schema.json` (494 KB; `docs/schema.json:6701` / `:12153` are the hysteria2 consts — grep proof that per-protocol consts live in that file).

### 6.2 Docs pipeline (hand-written, i18n suffix, explicit nav)

| Artifact | Requirement for a new protocol | Evidence |
|---|---|---|
| `docs/configuration/inbound/<proto>.md` | page with front-matter (icon material/new-box block), an admonition "`!!! question "Since sing-box X.Y.Z"`", `### Structure` JSON block, `### Listen Fields` link, `### Fields` with `#### field` sections (`==Required==`, `!!! note`) | template: `docs/configuration/inbound/snell.md:1-96` |
| `docs/configuration/inbound/<proto>.zh.md` | Chinese translation, same structure; i18n plugin uses **suffix** layout `docs_structure: suffix` with `fallback_to_default: true` | `mkdocs.yml:260-273` |
| `docs/configuration/outbound/<proto>.md` + `.zh.md` | same for outbound | `docs/configuration/outbound/anytls.md` |
| `docs/configuration/inbound/index.md` table row | a row "snell / Snell link / TCP" — 3rd column = "Injectable": `TCP`/`UDP` if you implement `adapter.TCPInjectableInbound`/`UDPInjectableInbound`, else the material-close icon | `docs/configuration/inbound/index.md:18-39` |
| `docs/configuration/outbound/index.md` table row | a 2-column row "snell / Snell link" | `docs/configuration/outbound/index.md` |
| `mkdocs.yml` nav | one entry under `Configuration → Inbound` and one under `Outbound`; ZH nav labels are auto-translated by the plugin (only section names are in `nav_translations`, protocol names stay as-is) | `mkdocs.yml:163-184` (inbound), `:185-209` (outbound), `:274-325` (translations) |
| `docs/migration.md` / `docs/deprecated.md` | only if options are added/renamed/removed | — |
| `docs/schema.json` | regenerate with `make schema` | `Makefile:33-34` |
| `docs/installation/build-from-source.md` | only if a **new build tag** is introduced (add a row to the tag table + note default-on/off) | `:52-70` |
| Manual page (optional) | `docs/manual/proxy-protocol/<proto>.md` + nav under `Manual → Proxy Protocol` for protocol-level tutorial content | `mkdocs.yml:75-78` |

Formatter: `make fmt_docs` → `go run ./cmd/internal/format_docs` walks all `docs/**/*.md` and only normalizes trailing double-spaces inside `!!! quote "sing-box ..."` blocks (`cmd/internal/format_docs/main.go:12-28`). It does **not** generate or validate content.

### 6.3 What CI actually lints

| Workflow | What runs | Gating for a new protocol |
|---|---|---|
| `.github/workflows/lint.yml` | `golangci/golangci-lint-action@v8`, `version: latest`, `--timeout=30m`, matrix GOOS ∈ {windows amd64/386/arm64, linux amd64/arm64/arm/386, darwin amd64/arm64, android arm64}; path-ignores `**.md` | `.golangci.yml` enables `ineffassign, staticcheck, unused, modernize` + formatters `gci, gofumpt` (import grouping: stdlib / `github.com/sagernet/` / rest, `custom-order: true`); build tags preset in `.golangci.yml:4-15` |
| `.github/workflows/test.yml` | `go test -v -exec sudo -tags "$BUILD_TAGS" ./...` on ubuntu/win/mac × Go `~1.26`,`~1.27`; `BUILD_TAGS` = `release/DEFAULT_BUILD_TAGS_OTHERS` | the parent-module unit tests; the `test/` module runs only via `make test` (`Makefile:243-247`, `-tags "$(TAGS_TEST)"`) |
| `.github/workflows/build.yml`, `linux.yml`, `docker.yml` | goreleaser / package builds | not affected unless tags change |
| `.github/workflows/fork-release.yml` | fork-only: builds linux/amd64 + windows/amd64 using `release/DEFAULT_BUILD_TAGS` / `..._WINDOWS` | if you add a tag you must add it to those files |
| **Nothing** verifies `docs/schema.json` freshness, `docs/` links, or an `mkdocs` build | — | schema/docs drift is possible and is the reviewer's burden |

No `go generate` step exists for protocols/schema: the only `go:generate` directives are `constant/goos/goos.go:12` (GOOS table), `common/schannel/syscall_windows.go:8`, `service/powerreport/syscall_windows.go:3` (both mkwinsyscall). Do **not** expect `go generate ./...` to do anything useful for a new protocol.

`google/json` is **not** used: decoding goes through `github.com/sagernet/sing/common/json` (sing's own context-aware fork, `internal/contextjson`, exposing `UnmarshalContext`, `UnmarshalContextDisallowUnknownFields`, `UnmarshalExtendedContext`) plus `badjson` composition helpers.

---

## 7. End-to-end checklist: adding protocol `X` (inbound + outbound)

### 7.1 Ground truth: the last protocol added upstream touched 16 files

`git show --stat 14fd94e9 "Add snell protocol"`:

| File | Δ lines | Role |
|---|---|---|
| `constant/proxy.go` | +3 | `TypeSnell = "snell"` + `case TypeSnell: return "Snell"` in `ProxyDisplayName` |
| `include/registry.go` | +3 | import + `snell.RegisterInbound(registry)` + `snell.RegisterOutbound(registry)` |
| `option/snell.go` | +118 | config structs + JSON/schema |
| `protocol/snell/inbound.go` | +209 | inbound impl + `RegisterInbound` |
| `protocol/snell/outbound.go` | +141 | outbound impl + `RegisterOutbound` |
| `docs/configuration/inbound/snell.md` + `.zh.md` | +96 each | docs |
| `docs/configuration/outbound/snell.md` + `.zh.md` | +125 / +124 | docs |
| `docs/configuration/inbound/index.md` + `.zh.md` | +1 each | table row |
| `docs/configuration/outbound/index.md` + `.zh.md` | +1 each | table row |
| `mkdocs.yml` | +2 | nav entries |
| `go.mod` / `go.sum` | +1 / +2 | external wire library (`sing-snell`) |

No test file in that commit (protocol tests live in the separate `test/` module and were added separately or not at all for snell; tuic/vless/hysteria2 have `test/<proto>_test.go`).

### 7.2 The checklist (ordered, with exact content)

| # | File | Action | Details |
|---|---|---|---|
| 1 | `constant/proxy.go` | add `TypeX = "x"` to the const block (`:3-49`) | string must equal the JSON `type` value AND the Go package dir name by convention |
| 2 | `constant/proxy.go` | add `case TypeX: return "X"` to `ProxyDisplayName` (`:56-131`) | falls back to `"Unknown"` otherwise; used by Clash API `proxyInfo` (`experimental/clashapi/proxies.go:68`) |
| 3 | `option/x.go` | new file with `XInboundOptions` / `XOutboundOptions` (+ user/obfs/version sub-structs, `MarshalJSON`, `UnmarshalJSON`, optional `DescribeSchema`) | §5.3; import `badoption`/`badjson`/`schema`; no init/registration needed — `include` registration of the *adapter* is what makes `CreateOptions` work |
| 4 | `protocol/x/inbound.go` | `func RegisterInbound(registry *inbound.Registry)` + `type Inbound struct{ inbound.Adapter; ... }` + `NewInbound(ctx, router adapter.Router, logger log.ContextLogger, tag string, options option.XInboundOptions) (adapter.Inbound, error)` + `Start(stage, scope)` + `NewConnection` (+ `NewPacketConnection`) | set `metadata.Inbound/InboundType`, log, then `router.RouteConnectionEx` (or wrap with `uot.NewRouter` first) |
| 5 | `protocol/x/outbound.go` | `func RegisterOutbound(registry *outbound.Registry)` + `type Outbound struct{ outbound.Adapter; ... }` + `NewOutbound(...)` + `DialContext` + `ListenPacket` | `outbound.NewAdapterWithDialerOptions(C.TypeX, tag, network, options.DialerOptions)`; build `dialer.New(...)` and `tls.NewClientWithOptions(...)`; implement optional `Start` (`StartStateInitialize` + `scope.Add(close)`), `MultiplexEnabled`, `InterfaceUpdated`, `IdleConnectionKeeper` |
| 6 | `protocol/x/` (optional extra files) | `service.go`, `mux.go`, `quic.go`, `realm.go`… mirroring `protocol/hysteria2/{realm.go,realm_server.go}`, `protocol/tuic/*` | only if the protocol needs a server-side session manager |
| 7 | `include/registry.go` | import + `x.RegisterInbound(registry)` (after the closest analogue, before `registerQUICInbounds`) and `x.RegisterOutbound(registry)` | `:53-80` / `:82-111`; if QUIC-based use `include/quic.go` + `include/quic_stub.go` instead (§4.5) |
| 8 | `docs/configuration/inbound/x.md` + `.zh.md` | new pages | template `docs/configuration/inbound/snell.md` |
| 9 | `docs/configuration/outbound/x.md` + `.zh.md` | new pages | template `docs/configuration/outbound/anytls.md` |
| 10 | `docs/configuration/inbound/index.md` + `.zh.md` | add table row (type / link / Injectable) | `:18-39`; `TCP` if you implement `adapter.TCPInjectableInbound` |
| 11 | `docs/configuration/outbound/index.md` + `.zh.md` | add table row | 2-column table |
| 12 | `mkdocs.yml` | add nav items under `Configuration → Inbound` and `→ Outbound` (`:163-184`, `:185-209`) | English label only; ZH comes from the i18n suffix files |
| 13 | `docs/schema.json` | `make schema` and commit the diff | automatic from registry (`Makefile:33-34`) |
| 14 | `test/x_test.go` (in the `test/` module) | end-to-end self test: build `option.Options` with your inbound+outbound+route rule, `startInstance(t, options)`, then `testSuit(t, clientPort, testPort)` / `testSuitLargeUDP` | `test/box_test.go:38-86`, `test/tuic_test.go:15-113`; `test/go.mod:5-7` uses `replace => ../` |
| 15 | `test/config/*.json` fixtures | only for tests that spawn a second sing-box binary/container (`docker_test.go`) | see `test/config/hysteria2-{client,server}.yml` |
| 16 | `go.mod` / `go.sum` | only if you depend on an external wire library | snell added `github.com/sagernet/sing-snell`; if OpenFIR's wire code lives in `protocol/openfir/`, no dependency change is needed |
| 17 | `docs/installation/build-from-source.md` + `release/DEFAULT_BUILD_TAGS*` + `.golangci.yml` | only if you introduce a new build tag | §4.5 |
| 18 | `docs/migration.md` / `docs/deprecated.md` | only when changing/removing an existing option or type | §5.6 |

**Files that must NOT be touched** (they are protocol-agnostic by design): `box.go`, `adapter/*`, `route/*`, `dns/*`, `common/*`, `log/*`, `service/*`, `daemon/*`, `cmd/*`. If a change is needed there, the design is wrong — the only legitimate reasons are a new *capability* (e.g. a new outbound interface) or a new build-tag family.

### 7.3 All touchpoints for a protocol type string — grep evidence

Searching the whole tree for the newest protocols' literals/constants (`hysteria2`, `anytls`, `snell`, `C.TypeHysteria2`, `C.TypeAnyTLS`, `C.TypeSnell`) yields only:

| Category | Files |
|---|---|
| definition | `constant/proxy.go:15,24,28` (consts), `constant/proxy.go:80-107` (display names) |
| registration | `include/registry.go:34,71,104`, `include/quic.go:12,21,27`, `include/quic_stub.go:45,60` |
| implementation | `protocol/{snell,anytls,hysteria2}/*.go` |
| docs | `docs/configuration/{inbound,outbound}/*.md(.zh.md)`, `docs/schema.json`, `docs/manual/proxy-protocol/hysteria2.md` |
| tests | `test/{hysteria2,tuic,ech,domain_inbound}_test.go`, `test/config/*.json` |

**No** protocol-specific branch exists in `route/`, `dns/`, `box.go`, `common/*`, `service/*`, `daemon/*`. That is the payoff of the registry design — and the reason the OpenFIR integration should follow it instead of adding `if type == "openfir"` branches.

---

### 7.4 Where type switches / type-name branches still exist (complete list + action)

| Location | Code | Why | Action for protocol `X` |
|---|---|---|---|
| `constant/proxy.go:56-131` | `switch proxyType { case TypeTun: ... }` in `ProxyDisplayName` | human-readable name for Clash API/logs | **add a case** (else "Unknown") |
| `experimental/clashapi/proxies.go:61-88` | `switch detour.Type() { case C.TypeBlock: "Reject"; default: C.ProxyDisplayName(...) }` | Clash `proxies` payload | covered by #1 |
| `experimental/clashapi/proxies.go:104-110` | `switch detour.Type() { case C.TypeDirect, C.TypeBlock, C.TypeDNS: continue }` | hide non-proxy outbounds from dashboard | nothing (your type shows up as a proxy, which is desired) |
| `experimental/clashapi/connections.go:35` | `metadata.OutboundType != C.TypeDNS` | connection list filter | nothing |
| `cmd/sing-box/cmd_merge.go:77-80` | `switch outbound.Type { case C.TypeSSH: mergeSSHOutboundOptions(...) }` | `sing-box merge` copies inline file contents into config for SSH (reads key files) | **only if** your protocol inlines file paths that must be baked in (cert/key paths are already generic via `option.OutboundTLSOptionsWrapper`, `:72-83`) |
| `experimental/libbox/config.go:287-295` | `slices.ContainsFunc(inbounds, it.Type == C.TypeTun)` (`HasTunInbound`) | mobile UI needs TUN detection | nothing |
| `route/route.go:99,260` | `metadata.InboundType == C.TypeTun && metadata.Protocol == C.ProtocolDNS` | TUN DNS hijack | nothing |
| `route/route.go:69-87` | `metadata.InboundDetour` → `adapter.TCPInjectableInbound` cast | legacy inbound chaining (deprecated in favor of rule actions) | implement `TCPInjectableInbound` if you want `"detour"` on other inbounds to point at `X`; also list `TCP` in the docs "Injectable" column |
| `route/route.go:89-98` | rejects reserved magic FQDNs (`mux`, `vmess mux`, `uot`) | protocol-agnostic but protocol-defined constants | nothing |
| `option/outbound.go:43-46` | `switch h.Type { case C.TypeDNS: ... }` | removed DNS outbound | nothing |
| `include/registry.go:174-187` | stub registrations for removed types | migration | nothing (unless X replaces something) |
| `include/*_stub.go` | per-feature stubs | build tags | only if X is tag-gated |
| `route/route.go:113-...` | type switch on **rule actions** (`*R.RuleActionRoute`, `Bypass`, `Reject`, `HijackDNS`, …), not on protocols | routing | nothing |

No `switch` on inbound type exists anywhere except the TUN+DNS special case above.

### 7.5 Variants: when `X` is not a plain TCP inbound+outbound

| If X is… | Do this | Precedent |
|---|---|---|
| QUIC / UDP-only | register from `include/quic.go` AND `include/quic_stub.go` (`C.ErrQUICNotIncluded`); inbound gets `QUICOptions`; use `common/tls` + `sing-quic`; no `listener` (you own the UDP socket / `quic.Transport`) | `protocol/hysteria2`, `protocol/tuic`, `protocol/hysteria` |
| TLS-over-TCP | embed `InboundTLSOptionsContainer`/`OutboundTLSOptionsContainer`; inbound: `tls.NewServer` in `NewInbound`, `tls.ServerHandshake` in `NewConnection`; outbound: `tls.NewClientWithOptions` + `tls.NewDialer` | `protocol/anytls`, `protocol/trojan`, `protocol/shadowtls` |
| own TCP socket loop (not `common/listener`) | still implement `adapter.Inbound` + `ConnectionHandler`; open sockets in `Start` and `scope.Add(close)` | `protocol/tun` (inbound), `protocol/hysteria2` |
| endpoint-like (L3 / needs to be a `tun.Port`, e.g. WireGuard) | implement `adapter.Endpoint` (embeds `Outbound` + `IsEndpoint()`) and register via `endpoint.Register[...]`; add to `option/endpoint.go` registry and `docs/configuration/endpoint/` | `protocol/wireguard/endpoint.go`, `protocol/masque/*`, `protocol/tailscale/endpoint.go` |
| long-lived service (server-side broker) | implement `adapter.Service` and register via `service.Register[...]`; docs under `docs/configuration/service/` | `service/derp`, `service/ssmapi`, `protocol/hysteria2/realm_server.go` |
| needs UDP-over-TCP fallback | compose `uot.NewRouter` on inbound and `uot.Client` on outbound | `protocol/anytls`, `protocol/snell`, `protocol/vmess` |
| multiplexed sessions | implement `adapter.OutboundWithMultiplex.MultiplexEnabled()`; use `adapter.ContextForMultiplexSession(ctx)` when dialing; honor `SetKeepIdleConnections`/`CloseIdleConnections`; `common/mux` handles the sing-mux side | `protocol/anytls`, `protocol/snell`, `protocol/vmess` |

---

## 8. Versioning, build tags, release

| Concern | Fact | File |
|---|---|---|
| Version constant | `var Version = "unknown"`, set via `-X 'github.com/sagernet/sing-box/constant.Version=$(VERSION)'`; `VERSION` comes from `cmd/internal/read_tag` (git tag) | `constant/version.go:3`, `Makefile:7,9-10` |
| Dev version | `v1.14.6-74-gd542d013` (branch `testing`); docs already say "sing-box 1.15 / Go 1.26.11" | `git describe`, `docs/installation/build-from-source.md:9-11` |
| Go directive | `go 1.26.11`; test module also `1.26.11`; CI tests `~1.26` and `~1.27` | `go.mod:3`, `test/go.mod:3`, `.github/workflows/test.yml:35-37` |
| Build tags (this fork's defaults) | `with_quic,with_dhcp,with_wireguard,badlinkname,tfogo_checklinkname0` (+`with_purego` on Windows) — **trimmed by `d542d013`**, so `with_utls`/`with_acme`/`with_clash_api`/`with_tailscale`/`with_naive_outbound` are OFF by default here | `release/DEFAULT_BUILD_TAGS`, `_WINDOWS`, `_OTHERS`; `Makefile:3`; `.github/workflows/fork-release.yml:77,93` |
| Linker flags | `-X runtime.godebugDefault=multipathtcp=0,tlssha1=1 -checklinkname=0` (must accompany `badlinkname`) | `release/LDFLAGS`, `Makefile:9-10` |
| `with_quic` effect | gates hysteria/hysteria2/tuic in+out, QUIC/H3 DNS transports, hysteria-realm service, naive HTTP3, `v2rayquic` transport | `include/quic.go:18-37`, `include/quic_stub.go:38-78` |
| Lint tag set | `.golangci.yml` lists a *superset* (`with_utls, with_acme, with_clash_api, with_tailscale, with_ccm, with_ocm, ...`) so tag-gated code is still type-checked in CI | `.golangci.yml:4-15` |
| **Does a new plain protocol need a build tag?** | **No.** Only if it pulls a dependency that cannot build on all 6 lint GOOS / 3 test OSes (e.g. QUIC → `with_quic`; cgo/gVisor/tailscale-like → its own tag). Precedent: snell, anytls, shadowsocks, vmess, trojan are tag-free. | §4.5 |

---

## 9. Answers to the specific questions in the brief

1. **"Top-level module layout, who may import whom"** → §2.1/§2.2: `constant → schema → option → adapter → {common, protocol} → {route, dns, transport, service} → experimental → include → {box, cmd, daemon}`; `include` is the only importer of all protocols; `adapter`/`common`/`option` must stay protocol-free.
2. **"adapter interfaces in full detail … base implementations to embed … adapter.NewConnectionEx, inbound.New*, outbound.New*"** → §3.1–3.6. Corrections: `adapter.Connection`/`NewConnectionEx`/`PacketConnection` are gone; embed `inbound.Adapter`/`outbound.Adapter` (via `inbound.NewAdapter`/`outbound.NewAdapterWithDialerOptions`) and use `adapter.NewRouteHandler`/`NewUpstreamContextHandler` + `Router.RouteConnectionEx`.
3. **"Registration mechanism: include/registry.go; how the public library builds them; what registry.List() exposes"** → §4. `include.Context` → `box.Context` puts 6 registries into the service context; `box.New` reads them from the context and creates instances. `Registry` exposes `OptionTypes()` (sorted), `CreateOptions()`, `Create()/CreateOutbound()` — **not** `List()`. Managers expose `Inbounds()/Outbounds()`.
4. **"option/ package: options.go, TLS, Listen/Dial, migration, defaults, validation, json tags, merge"** → §5. No `option/migration.go`; migration = base+extension structs, decode-time rejection, `deprecated.Report`, docs. No `validate` funcs; validation in constructors + `checkOptions` tag-uniqueness. Merge: `badjson.MarshallObjects/UnmarshallExcluded` (composition), `sing-box merge` for inlining file paths (`cmd_merge.go`).
5. **"JSON schema + docs pipeline; google/json? make lint, go generate"** → §6. Schema generated by `sing-box schema` / `make schema` from the registry into `docs/schema.json`; docs hand-written EN+ZH with explicit `mkdocs.yml` nav; CI = golangci-lint (6 GOOS matrices) + `go test`; no schema/docs check; no `go generate` for protocols; JSON package is sing's own `sing/common/json` + `badjson`, not google/json.
6. **"Exact end-to-end checklist … grep for TypeHysteria2 … where type switches still exist"** → §7, with the 16-file evidence commit and the complete type-switch table (§7.4).
7. **"Versioning/context: constant/version.go, git branch/remote (fork?), Go version, build tags, do new protocols need tags?"** → §8 + §1: fork of SagerNet, `testing`, `v1.14.6-74`, Go 1.26.11, fork trimmed tags; plain protocols need no tag.

---

## 10. Uncertainties / things I could not verify

| Item | Status |
|---|---|
| Build/compile correctness of anything | **Not verified** — no Go toolchain in this session. |
| Whether upstream policy requires wire implementations to live in separate `github.com/sagernet/sing-*` modules | **Probably convention, not enforcement**: every recent protocol (anytls, snell, vmess, vless, hysteria2, tuic, shadowtls, naive, shadowsocks) wraps an external `sing-*` module per `go.mod`, but nothing in-tree *requires* it — `protocol/<name>` may contain arbitrary Go code. Decision for OpenFIR: in-tree `protocol/openfir/` (simplest, no second module versioning) vs. `sing-openfir` module (matches upstream style, needed only if the protocol is to be shared). I lean in-tree for a fork-specific integration, but this is a design call, not a repo constraint. |
| Whether the maintainers' CI will ever add a schema-freshness check | unknown; currently absent. |
| Exact lineage of `sing/common/json/internal/contextjson` (fork of `encoding/json` vs goccy) | not investigated; behaviorally it is a strict, context-aware `encoding/json` clone with `DisallowUnknownFields` variants. |
| `adapter/prestart.go` is an empty file (only `package adapter@@) | dead file; `PreStart` is a method on `*Box` (`box.go:501`), not an adapter interface. |
| `docs/installation/build-from-source.md:52-70` claims `with_utls`/`with_acme`/`with_clash_api`/`with_tailscale` are on by default, contradicting the fork's trimmed `release/DEFAULT_BUILD_TAGS*` | doc drift introduced by `d542d013`; treat the `release/` files as authoritative. |
| `sing-box/.txt` | untracked/ignored local notes (Chinese git-fork instructions), **not** a Go package and not the public library. |
| Some line numbers for very large files (e.g. `dns/router.go`, `route/route.go`) | given as ranges from targeted greps, not exhaustive reads. |

---

## Appendix A — minimal skeleton for `protocol/x`

`option/x.go`

```go
package option

import "github.com/sagernet/sing/common/json/badoption"

type XUser struct {
	Name     string `json:"name,omitempty"`
	Password string `json:"password,omitempty"`
}

type XInboundOptions struct {
	ListenOptions
	InboundTLSOptionsContainer
	Users          []XUser            `json:"users,omitempty"`
	HandshakeMode  string             `json:"handshake_mode,omitempty" enum:"legacy,v1"`
	SessionTimeout badoption.Duration `json:"session_timeout,omitempty"`
}

type XOutboundOptions struct {
	DialerOptions
	ServerOptions
	OutboundTLSOptionsContainer
	Password   string             `json:"password,omitempty"`
	Network    NetworkList        `json:"network,omitempty"`
	UDPOverTCP *UDPOverTCPOptions `json:"udp_over_tcp,omitempty"`
}
```

`protocol/x/inbound.go`

```go
func RegisterInbound(registry *inbound.Registry) {
	inbound.Register[option.XInboundOptions](registry, C.TypeX, NewInbound)
}

type Inbound struct {
	inbound.Adapter
	tlsConfig tls.ServerConfig
	router    adapter.ConnectionRouterEx
	logger    logger.ContextLogger
	listener  *listener.Listener
	service   *x.Service            // wire implementation
}

func NewInbound(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, options option.XInboundOptions) (adapter.Inbound, error) {
	inbound := &Inbound{
		Adapter: inbound.NewAdapter(C.TypeX, tag),
		router:  uot.NewRouter(router, logger),
		logger:  logger,
	}
	if options.TLS != nil && options.TLS.Enabled {
		tlsConfig, err := tls.NewServer(ctx, logger, common.PtrValueOrDefault(options.TLS))
		if err != nil { return nil, err }
		inbound.tlsConfig = tlsConfig
	}
	service, err := x.NewService(x.ServiceOptions{ /* users, handler = (*inboundHandler)(inbound) */ })
	if err != nil { return nil, err }
	inbound.service = service
	inbound.listener = listener.New(listener.Options{
		Context: ctx, Logger: logger,
		Network: []string{N.NetworkTCP, N.NetworkUDP},   // declare what you serve
		Listen:  options.ListenOptions,
		ConnectionHandler: inbound,
		PacketHandler:     inbound,                       // if UDP
	})
	return inbound, nil
}

func (h *Inbound) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	if stage != adapter.StartStateStart { return nil }
	if h.tlsConfig != nil {
		if err := h.tlsConfig.Start(); err != nil { return err }
		scope.Add(h.tlsConfig.Close)
	}
	if err := h.listener.Start(); err != nil { return err }
	scope.Add(h.listener.Close)
	return nil
}

func (h *Inbound) NewConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	if h.tlsConfig != nil {
		tlsConn, err := tls.ServerHandshake(ctx, conn, h.tlsConfig)
		if err != nil { N.CloseOnHandshakeFailure(conn, onClose, err); h.logger.ErrorContext(ctx, E.Cause(err, "TLS handshake")); return }
		conn = tlsConn
	}
	if err := h.service.NewConnection(adapter.WithContext(ctx, &metadata), conn, metadata.Source, onClose); err != nil {
		N.CloseOnHandshakeFailure(conn, onClose, err)
		h.logger.ErrorContext(ctx, E.Cause(err, "process connection from ", metadata.Source))
	}
}
```

`protocol/x/outbound.go`

```go
func RegisterOutbound(registry *outbound.Registry) {
	outbound.Register[option.XOutboundOptions](registry, C.TypeX, NewOutbound)
}

type Outbound struct {
	outbound.Adapter
	dialer    tls.Dialer          // or N.Dialer
	server    M.Socksaddr
	client    *x.Client
	uotClient *uot.Client
	logger    log.ContextLogger
}

func NewOutbound(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, options option.XOutboundOptions) (adapter.Outbound, error) {
	o := &Outbound{
		Adapter: outbound.NewAdapterWithDialerOptions(C.TypeX, tag, options.Network.Build(), options.DialerOptions),
		server:  options.ServerOptions.Build(),
		logger:  logger,
	}
	if options.TLS == nil || !options.TLS.Enabled { return nil, C.ErrTLSRequired }
	tlsConfig, err := tls.NewClientWithOptions(tls.ClientOptions{
		Context: ctx, Logger: logger, ServerAddress: options.Server,
		Options: common.PtrValueOrDefault(options.TLS), DomainResolver: options.DomainResolver,
	})
	if err != nil { return nil, err }
	baseDialer, err := dialer.NewWithOptions(dialer.Options{Context: ctx, Options: options.DialerOptions, RemoteIsDomain: options.ServerIsDomain()})
	if err != nil { return nil, err }
	o.dialer = tls.NewDialer(baseDialer, tlsConfig)
	o.client = x.NewClient(x.ClientOptions{DialOut: func(ctx context.Context) (net.Conn, error) {
		return o.dialer.DialTLSContext(adapter.ContextForMultiplexSession(ctx), o.server)
	}, Password: options.Password, Logger: logger})
	o.uotClient = &uot.Client{Dialer: xDialer(o.client.DialContext), Version: uot.Version}
	return o, nil
}

func (h *Outbound) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	if stage != adapter.StartStateInitialize { return nil }
	scope.Add(h.client.Close)
	return nil
}

func (h *Outbound) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	ctx, metadata := adapter.ExtendContext(ctx)
	metadata.Outbound = h.Tag(); metadata.Destination = destination
	switch N.NetworkName(network) {
	case N.NetworkTCP: h.logger.InfoContext(ctx, "outbound connection to ", destination); return h.client.DialContext(ctx, destination)
	case N.NetworkUDP: h.logger.InfoContext(ctx, "outbound UoT packet connection to ", destination); return h.uotClient.DialContext(ctx, network, destination)
	}
	return nil, os.ErrInvalid
}

func (h *Outbound) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	ctx, metadata := adapter.ExtendContext(ctx)
	metadata.Outbound = h.Tag(); metadata.Destination = destination
	return h.uotClient.ListenPacket(ctx, destination)
}

func (h *Outbound) MultiplexEnabled() bool { return true }
```

Config that results (`inbounds[]`/`outbounds[]`), derived mechanically from the struct tags:

```json
{
  "inbounds": [{
    "type": "x", "tag": "x-in",
    "listen": "::", "listen_port": 443,
    "handshake_mode": "v1",
    "session_timeout": "5m",
    "users": [{ "name": "u1", "password": "p1" }],
    "tls": { "enabled": true, "server_name": "example.org", "certificate_path": "/c.pem", "key_path": "/k.pem" }
  }],
  "outbounds": [{
    "type": "x", "tag": "x-out",
    "server": "example.org", "server_port": 443,
    "password": "p1", "network": ["tcp", "udp"],
    "tls": { "enabled": true, "server_name": "example.org" },
    "domain_resolver": "local"
  }]
}
```

---

## Appendix B — verification commands (once a Go toolchain is available)

```bash
go build ./...                                  # compiles everything (no tags)
go build -tags with_quic,with_dhcp,with_wireguard,badlinkname,tfogo_checklinkname0 ./...
make build                                      # release defaults + ldflags
make schema                                     # regenerate docs/schema.json (commit the diff)
grep -c '"type": "x"' docs/schema.json          # expect >0 after regen (const appears for inbound+outbound)
make fmt_docs                                   # normalize docs formatting
golangci-lint fmt && GOOS=linux golangci-lint run ./...   # mirrors .github/workflows/lint.yml
cd test && go test -run 'TestX' .               # end-to-end self test
./sing-box check -c config.json                 # decode+construct validation only
```

---

## Appendix C — quick file:line index for the most-cited anchors

| Anchor | Location |
|---|---|
| `Inbound` iface | `adapter/inbound.go:19` |
| `Outbound` iface | `adapter/outbound.go:15` |
| `Lifecycle`/stages/`Scope` | `adapter/lifecycle.go:22,53,62` |
| `ConnectionHandler`/`PacketConnectionHandler` | `adapter/handler.go:12,28` |
| handler adapters | `adapter/upstream.go:16,65,97,134` |
| `Router`/`ConnectionRouterEx` | `adapter/router.go:17,108` |
| `DNSTransport`/`DNSRouter` | `adapter/dns.go:61,16` |
| `Endpoint`/`Service` | `adapter/endpoint.go:10`, `adapter/service.go:10` |
| `InboundContext` | `adapter/inbound.go:47` |
| generic `Register` | `adapter/inbound/registry.go:17` (outbound `:17`) |
| `inbound.Adapter` | `adapter/inbound/adapter.go:3` |
| `outbound.Adapter`/`NewAdapterWithDialerOptions` | `adapter/outbound/adapter.go:7,23` |
| `include.Context`/registries | `include/registry.go:49,53,82,113,125,147,164` |
| `box.Context`/`box.New`/lifecycle | `box.go:71,110,501,511,546,598` |
| `option.Options`/strict decode | `option/options.go:14,39,79` |
| inbound container decode | `option/inbound.go:21,33,60,79` |
| outbound container decode | `option/outbound.go:22,34,65,80` |
| TLS options | `option/tls.go:13,91,108,140` |
| schema union helpers | `option/schema.go:17,47` |
| schema generator | `schema/generate.go:9`, `schema/builder.go:10,27` |
| schema command | `cmd/sing-box/cmd_schema.go:35` |
| `make schema` / lint targets | `Makefile:33,39-50` |
| docs nav inbound/outbound | `mkdocs.yml:163-184,185-209` |
| inbound docs table | `docs/configuration/inbound/index.md:18-39` |
| CLI bootstrap | `cmd/sing-box/cmd.go:40-74` |
| test harness | `test/box_test.go:34,38,72` |
| snell addition commit | `14fd94e9` (16 files) |
| protocol display names | `constant/proxy.go:56-131` |
| build tags defaults | `release/DEFAULT_BUILD_TAGS*` |
| lint config | `.golangci.yml:1-59` |

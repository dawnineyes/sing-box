package openfir

import (
	"context"
	"io"
	"net"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/inbound"
	"github.com/sagernet/sing-box/common/listener"
	"github.com/sagernet/sing-box/common/mux"
	"github.com/sagernet/sing-box/common/tls"
	"github.com/sagernet/sing-box/common/uot"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	ofTransport "github.com/sagernet/sing-box/transport/openfir"
	"github.com/sagernet/sing/common"
	E "github.com/sagernet/sing/common/exceptions"
	N "github.com/sagernet/sing/common/network"
)

func RegisterInbound(registry *inbound.Registry) {
	inbound.Register[option.OpenFIRInboundOptions](registry, C.TypeOpenFIR, NewInbound)
}

var _ adapter.TCPInjectableInbound = (*Inbound)(nil)

type Inbound struct {
	inbound.Adapter
	ctx          context.Context
	logger       log.ContextLogger
	tlsConfig    tls.ServerConfig
	listener     *listener.Listener
	router       adapter.ConnectionRouterEx
	server       *ofTransport.Server
	transport    transportConfig
	maxSessions  int32
	idleTimeout  time.Duration
	sessionCount atomic.Int32
}

func NewInbound(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, options option.OpenFIRInboundOptions) (adapter.Inbound, error) {
	if options.TLS == nil || !options.TLS.Enabled {
		return nil, E.New("openfir: tls is required")
	}
	if len(options.Users) == 0 {
		return nil, E.New("openfir: at least one user is required")
	}
	users := make(map[string][32]byte, len(options.Users))
	for _, user := range options.Users {
		if user.Name == "" {
			return nil, E.New("openfir: user name is required")
		}
		if _, loaded := users[user.Name]; loaded {
			return nil, E.New("openfir: duplicate user: ", user.Name)
		}
		userKey, err := ofTransport.ParseSecret(user.Secret)
		if err != nil {
			return nil, E.Cause(err, "openfir: user ", user.Name)
		}
		users[user.Name] = userKey
	}

	transportOptions, err := normalizeTransportOptions(common.PtrValueOrDefault(options.Transport))
	if err != nil {
		return nil, err
	}

	tlsOptions := common.PtrValueOrDefault(options.TLS)
	if tlsOptions.MinVersion == "" {
		tlsOptions.MinVersion = "1.3"
	}
	if tlsOptions.MinVersion != "1.3" || tlsOptions.MaxVersion != "" && tlsOptions.MaxVersion != "1.3" {
		return nil, E.New("openfir: tls 1.3 is required")
	}
	if tlsOptions.Reality != nil && tlsOptions.Reality.Enabled {
		return nil, E.New("openfir: reality is not supported (exporter channel binding is required)")
	}
	if len(tlsOptions.ALPN) == 0 {
		tlsOptions.ALPN = append(tlsOptions.ALPN, ofTransport.ALPNProtocol)
	} else if !common.Contains(tlsOptions.ALPN, ofTransport.ALPNProtocol) {
		return nil, E.New("openfir: tls.alpn must contain ", ofTransport.ALPNProtocol)
	}

	tlsConfig, err := tls.NewServer(ctx, logger, tlsOptions)
	if err != nil {
		return nil, err
	}
	if tlsConfig == nil {
		return nil, E.New("openfir: tls is required")
	}
	if !common.Contains(tlsConfig.NextProtos(), ofTransport.ALPNProtocol) {
		tlsConfig.SetNextProtos(append([]string{ofTransport.ALPNProtocol}, tlsConfig.NextProtos()...))
	}

	inbound := &Inbound{
		Adapter:     inbound.NewAdapter(C.TypeOpenFIR, tag),
		ctx:         ctx,
		logger:      logger,
		tlsConfig:   tlsConfig,
		transport:   transportOptions,
		maxSessions: int32(options.MaxSessions),
		idleTimeout: time.Duration(options.IdleTimeout),
	}
	if inbound.maxSessions <= 0 {
		inbound.maxSessions = 256
	}
	if inbound.idleTimeout <= 0 {
		inbound.idleTimeout = 5 * time.Minute
	}
	if options.Transport != nil && options.Transport.UDPPort != 0 && options.Transport.UDPPort != options.ListenPort {
		return nil, E.New("openfir: a separate transport.udp_port is not supported yet, use 0 or listen_port")
	}

	var routerEx adapter.ConnectionRouterEx = uot.NewRouter(router, logger)
	routerEx, err = mux.NewRouterWithOptions(routerEx, logger, common.PtrValueOrDefault(options.Multiplex))
	if err != nil {
		return nil, err
	}
	inbound.router = routerEx
	inbound.server = ofTransport.NewServer(ofTransport.ServerConfig{
		Users:         users,
		SessionConfig: openfirSessionConfig(transportOptions, logger),
		IdleTimeout:   inbound.idleTimeout,
	})
	inbound.listener = listener.New(listener.Options{
		Context:           ctx,
		Logger:            logger,
		Network:           []string{N.NetworkTCP},
		Listen:            options.ListenOptions,
		ConnectionHandler: inbound,
	})
	return inbound, nil
}

func (h *Inbound) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	if stage != adapter.StartStateStart {
		return nil
	}
	if h.tlsConfig != nil {
		if err := h.tlsConfig.Start(); err != nil {
			return err
		}
		scope.Add(h.tlsConfig.Close)
	}
	if h.transport.mode != "tcp" {
		udpConn, err := h.listener.ListenUDP()
		if err != nil {
			if h.transport.mode == "udp" {
				return E.Cause(err, "openfir: listen udp carrier")
			}
			h.logger.Warn("openfir: udp carrier unavailable, using tcp carriers only: ", err)
		} else if udpSocket, isUDP := udpConn.(*net.UDPConn); isUDP {
			h.server.RunUDP(udpSocket, h.listener.UDPAddr().Port)
			h.logger.Info("openfir: udp carrier started at ", udpSocket.LocalAddr().String())
		} else {
			_ = udpConn.Close()
			h.logger.Warn("openfir: unexpected udp socket type, using tcp carriers only")
		}
	}
	if err := h.listener.Start(); err != nil {
		_ = h.listener.Close()
		return err
	}
	scope.Add(h.listener.Close)
	scope.Add(h.server.Close)
	return nil
}

func (h *Inbound) Close() error {
	if h.listener != nil {
		_ = h.listener.Close()
	}
	if h.tlsConfig != nil {
		_ = h.tlsConfig.Close()
	}
	if h.server != nil {
		_ = h.server.Close()
	}
	return nil
}

func (h *Inbound) NewConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	tlsConn, err := tls.ServerHandshake(ctx, conn, h.tlsConfig)
	if err != nil {
		N.CloseOnHandshakeFailure(conn, onClose, err)
		h.logger.ErrorContext(ctx, E.Cause(err, "process connection from ", metadata.Source, ": TLS handshake"))
		return
	}
	connectionState := tlsConn.ConnectionState()
	if connectionState.NegotiatedProtocol != ofTransport.ALPNProtocol {
		N.CloseOnHandshakeFailure(tlsConn, onClose, E.New("openfir: unexpected ALPN: ", connectionState.NegotiatedProtocol))
		return
	}
	var kind [1]byte
	if _, err = io.ReadFull(tlsConn, kind[:]); err != nil {
		N.CloseOnHandshakeFailure(tlsConn, onClose, E.Cause(err, "read connection kind"))
		return
	}
	switch kind[0] {
	case ofTransport.ConnKindControl:
		h.handleControl(ctx, tlsConn, metadata, onClose)
	case ofTransport.ConnKindTCPData:
		h.handleLane(tlsConn, metadata)
	default:
		_ = tlsConn.Close()
	}
}

func (h *Inbound) handleControl(ctx context.Context, conn tls.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	if h.sessionCount.Load() >= h.maxSessions {
		_ = conn.Close()
		h.logger.WarnContext(ctx, "openfir: session limit reached, rejecting connection from ", metadata.Source)
		return
	}
	ekm, err := ofTransport.ExportKeyingMaterial(conn.ConnectionState())
	if err != nil {
		_ = conn.Close()
		h.logger.ErrorContext(ctx, E.Cause(err, "openfir: export keying material"))
		return
	}
	session, err := h.server.Accept(ctx, conn, ekm)
	if err != nil {
		h.logger.ErrorContext(ctx, E.Cause(err, "openfir: handshake"))
		return
	}
	h.sessionCount.Add(1)
	session.SetOnClose(func() {
		h.sessionCount.Add(-1)
	})
	network, destination, err := readDestination(session)
	if err != nil {
		_ = session.Close()
		h.logger.ErrorContext(ctx, E.Cause(err, "openfir: read destination"))
		return
	}
	if network != N.NetworkTCP {
		_ = session.Close()
		h.logger.ErrorContext(ctx, "openfir: unsupported network: ", network)
		return
	}
	metadata.Inbound = h.Tag()
	metadata.InboundType = h.Type()
	metadata.Destination = destination.Unwrap()
	h.logger.InfoContext(ctx, "inbound connection to ", metadata.Destination, " from ", metadata.Source)
	wrappedClose := func(it error) {
		_ = session.Close()
		if onClose != nil {
			onClose(it)
		}
	}
	h.router.RouteConnectionEx(ctx, session, metadata, wrappedClose)
}

func (h *Inbound) handleLane(conn tls.Conn, metadata adapter.InboundContext) {
	attach, err := ofTransport.ReadLaneAttach(conn)
	if err != nil {
		_ = conn.Close()
		h.logger.DebugContext(h.ctx, E.Cause(err, "openfir: read lane attach"))
		return
	}
	ekm, err := ofTransport.ExportKeyingMaterial(conn.ConnectionState())
	if err != nil {
		_ = conn.Close()
		h.logger.DebugContext(h.ctx, E.Cause(err, "openfir: export lane keying material"))
		return
	}
	if err = h.server.HandleLane(conn, ekm, attach); err != nil {
		h.logger.DebugContext(h.ctx, E.Cause(err, "openfir: attach lane from ", metadata.Source))
	}
}

package openfir

import (
	"context"
	"net"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/common/dialer"
	"github.com/sagernet/sing-box/common/mux"
	"github.com/sagernet/sing-box/common/tls"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	ofTransport "github.com/sagernet/sing-box/transport/openfir"
	"github.com/sagernet/sing/common"
	E "github.com/sagernet/sing/common/exceptions"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/common/uot"
)

func RegisterOutbound(registry *outbound.Registry) {
	outbound.Register[option.OpenFIROutboundOptions](registry, C.TypeOpenFIR, NewOutbound)
}

var _ adapter.OutboundWithMultiplex = (*Outbound)(nil)

type Outbound struct {
	outbound.Adapter
	logger          log.ContextLogger
	dialer          N.Dialer
	serverAddr      M.Socksaddr
	tlsConfig       tls.Config
	tlsDialer       tls.Dialer
	multiplexDialer *mux.Client
	uotClient       *uot.Client
	userName        string
	userKey         [32]byte
	transport       transportConfig
}

func NewOutbound(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, options option.OpenFIROutboundOptions) (adapter.Outbound, error) {
	if options.TLS == nil || !options.TLS.Enabled {
		return nil, E.New("openfir: tls is required")
	}
	userKey, err := ofTransport.ParseSecret(options.Secret)
	if err != nil {
		return nil, err
	}
	transportOptions, err := normalizeTransportOptions(common.PtrValueOrDefault(options.Transport))
	if err != nil {
		return nil, err
	}
	userName := options.Name
	if userName == "" {
		userName = "default"
	}

	tlsOptions := common.PtrValueOrDefault(options.TLS)
	if tlsOptions.MinVersion == "" {
		tlsOptions.MinVersion = "1.3"
	}
	if tlsOptions.MinVersion != "1.3" || tlsOptions.MaxVersion != "" && tlsOptions.MaxVersion != "1.3" {
		return nil, E.New("openfir: tls 1.3 is required")
	}
	if tlsOptions.UTLS != nil && tlsOptions.UTLS.Enabled {
		return nil, E.New("openfir: utls is not supported (exporter channel binding is required)")
	}
	if tlsOptions.Reality != nil && tlsOptions.Reality.Enabled {
		return nil, E.New("openfir: reality is not supported (exporter channel binding is required)")
	}
	if len(tlsOptions.ALPN) == 0 {
		tlsOptions.ALPN = append(tlsOptions.ALPN, ofTransport.ALPNProtocol)
	} else if !common.Contains(tlsOptions.ALPN, ofTransport.ALPNProtocol) {
		return nil, E.New("openfir: tls.alpn must contain ", ofTransport.ALPNProtocol)
	}

	outboundDialer, err := dialer.New(ctx, options.DialerOptions, options.ServerIsDomain())
	if err != nil {
		return nil, err
	}
	tlsConfig, err := tls.NewClientWithOptions(tls.ClientOptions{
		Context:       ctx,
		Logger:        logger,
		ServerAddress: options.Server,
		Options:       tlsOptions,
	})
	if err != nil {
		return nil, err
	}
	if tlsConfig == nil {
		return nil, E.New("openfir: tls is required")
	}
	outbound := &Outbound{
		Adapter:    outbound.NewAdapterWithDialerOptions(C.TypeOpenFIR, tag, []string{N.NetworkTCP, N.NetworkUDP}, options.DialerOptions),
		logger:     logger,
		dialer:     outboundDialer,
		serverAddr: options.ServerOptions.Build(),
		tlsConfig:  tlsConfig,
		tlsDialer:  tls.NewDialer(outboundDialer, tlsConfig),
		userName:   userName,
		userKey:    userKey,
		transport:  transportOptions,
	}
	outbound.multiplexDialer, err = mux.NewClientWithOptions((*openfirDialer)(outbound), logger, common.PtrValueOrDefault(options.Multiplex))
	if err != nil {
		return nil, err
	}
	outbound.uotClient = &uot.Client{
		Dialer:  (*openfirDialer)(outbound),
		Version: uot.Version,
	}
	return outbound, nil
}

func (h *Outbound) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	if stage != adapter.StartStateInitialize {
		return nil
	}
	if h.multiplexDialer != nil {
		scope.Add(h.multiplexDialer.Close)
	}
	return nil
}

func (h *Outbound) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	if h.multiplexDialer != nil {
		h.logger.InfoContext(ctx, "outbound multiplex connection to ", destination)
		return h.multiplexDialer.DialContext(ctx, network, destination)
	}
	if N.NetworkName(network) == N.NetworkUDP {
		h.logger.InfoContext(ctx, "outbound UoT packet connection to ", destination)
		return h.uotClient.DialContext(ctx, network, destination)
	}
	h.logger.InfoContext(ctx, "outbound connection to ", destination)
	return (*openfirDialer)(h).DialContext(ctx, network, destination)
}

func (h *Outbound) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	if h.multiplexDialer != nil {
		return h.multiplexDialer.ListenPacket(ctx, destination)
	}
	h.logger.InfoContext(ctx, "outbound UoT packet connection to ", destination)
	return h.uotClient.ListenPacket(ctx, destination)
}

func (h *Outbound) MultiplexEnabled() bool {
	return h.multiplexDialer != nil
}

type openfirDialer Outbound

func (h *openfirDialer) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	if N.NetworkName(network) != N.NetworkTCP {
		return nil, E.New("openfir: unsupported network: ", network)
	}
	ctx, metadata := adapter.ExtendContext(ctx)
	metadata.Outbound = h.Tag()
	metadata.Destination = destination

	controlConn, controlEKM, err := h.dialControl(ctx)
	if err != nil {
		return nil, err
	}
	session, err := ofTransport.Dial(ctx, ofTransport.DialConfig{
		ControlConn:   controlConn,
		ControlEKM:    controlEKM,
		UserKey:       h.userKey,
		UserName:      h.userName,
		TCPLanes:      h.transport.tcpLanes,
		SessionConfig: openfirSessionConfig(h.transport, h.logger),
		EnableUDP:     h.transport.mode != "tcp",
		DialUDP: func(ctx context.Context, remote M.Socksaddr) (net.Conn, error) {
			return h.dialer.DialContext(ctx, N.NetworkUDP, remote)
		},
		DialLane: func(ctx context.Context) (net.Conn, []byte, error) {
			laneConn, err := h.tlsDialer.DialTLSContext(ctx, h.serverAddr)
			if err != nil {
				return nil, nil, err
			}
			if laneConn.ConnectionState().NegotiatedProtocol != ofTransport.ALPNProtocol {
				_ = laneConn.Close()
				return nil, nil, E.New("openfir: lane did not negotiate ALPN ", ofTransport.ALPNProtocol)
			}
			laneEKM, err := ofTransport.ExportKeyingMaterial(laneConn.ConnectionState())
			if err != nil {
				_ = laneConn.Close()
				return nil, nil, err
			}
			return laneConn, laneEKM, nil
		},
	})
	if err != nil {
		_ = controlConn.Close()
		return nil, err
	}
	if err = writeDestination(session, network, destination); err != nil {
		_ = session.Close()
		return nil, err
	}
	return session, nil
}

func (h *openfirDialer) dialControl(ctx context.Context) (tls.Conn, []byte, error) {
	conn, err := h.tlsDialer.DialTLSContext(ctx, h.serverAddr)
	if err != nil {
		return nil, nil, E.Cause(err, "openfir: dial ", h.serverAddr)
	}
	if conn.ConnectionState().NegotiatedProtocol != ofTransport.ALPNProtocol {
		_ = conn.Close()
		return nil, nil, E.New("openfir: server did not negotiate ALPN ", ofTransport.ALPNProtocol)
	}
	if _, err = conn.Write([]byte{ofTransport.ConnKindControl}); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	ekm, err := ofTransport.ExportKeyingMaterial(conn.ConnectionState())
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, ekm, nil
}

func (h *openfirDialer) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	return nil, E.New("openfir: UDP is not supported yet")
}

// Ensure the dialer wrapper carries the outbound lifecycle interfaces.
var (
	_ N.Dialer = (*openfirDialer)(nil)
	_          = time.Second
)

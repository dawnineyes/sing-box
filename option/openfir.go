package option

import "github.com/sagernet/sing/common/json/badoption"

type OpenFIRInboundOptions struct {
	ListenOptions
	InboundTLSOptionsContainer
	Users       []OpenFIRUser            `json:"users,omitempty"`
	Transport   *OpenFIRTransportOptions `json:"transport,omitempty"`
	MaxSessions int                      `json:"max_sessions,omitempty"`
	IdleTimeout badoption.Duration       `json:"idle_timeout,omitempty"`
	Multiplex   *InboundMultiplexOptions `json:"multiplex,omitempty"`
}

type OpenFIRUser struct {
	Name   string `json:"name,omitempty"`
	Secret string `json:"secret"`
}

type OpenFIROutboundOptions struct {
	DialerOptions
	ServerOptions
	OutboundTLSOptionsContainer
	Name      string                    `json:"name,omitempty"`
	Secret    string                    `json:"secret"`
	Transport *OpenFIRTransportOptions  `json:"transport,omitempty"`
	Multiplex *OutboundMultiplexOptions `json:"multiplex,omitempty"`
}

type OpenFIRTransportOptions struct {
	Mode           string                `json:"mode,omitempty" enum:"auto,udp,tcp"`
	TCPLanes       int                   `json:"tcp_lanes,omitempty"`
	UDPPort        uint16                `json:"udp_port,omitempty"`
	BlockSize      int                   `json:"block_size,omitempty"`
	UDPMTU         int                   `json:"udp_mtu,omitempty"`
	FEC            *OpenFIRFECOptions    `json:"fec,omitempty"`
	Pacing         *OpenFIRPacingOptions `json:"pacing,omitempty"`
	UDPPeerBinding string                `json:"udp_peer_binding,omitempty" enum:"probe,control_ip"`
}

type OpenFIRFECOptions struct {
	Enabled    *bool `json:"enabled,omitempty"`
	DataShards int   `json:"data_shards,omitempty"`
	MaxParity  int   `json:"max_parity,omitempty"`
}

type OpenFIRPacingOptions struct {
	InitialMBps float64 `json:"initial_mbps,omitempty"`
	MaxMBps     float64 `json:"max_mbps,omitempty"`
}

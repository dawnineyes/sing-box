package openfir

import (
	"time"

	"github.com/sagernet/sing-box/option"
	E "github.com/sagernet/sing/common/exceptions"
)

const (
	headerVersion    byte = 0x01
	headerNetworkTCP byte = 0x01
	headerNetworkUDP byte = 0x02

	defaultTCPLanes      = 4
	maxTCPLanes          = 16
	defaultBlockSize     = 64 * 1024
	minBlockSize         = 4096
	maxBlockSize         = 256 * 1024
	defaultFlushInterval = 300 * time.Microsecond

	defaultUDPMTU = 1200
	minUDPMTU     = 1100
	maxUDPMTU     = 1400

	defaultFECDataShards  = 16
	defaultFECMaxParity   = 8
	defaultPacingInitMBps = 4.0
	defaultPacingMaxMBps  = 1000.0
)

type transportConfig struct {
	mode              string
	tcpLanes          int
	blockSize         int
	flushInterval     time.Duration
	udpMTU            int
	fecEnabled        bool
	fecDataShards     int
	fecMaxParity      int
	pacingInitialMBps float64
	pacingMaxMBps     float64
	udpPeerBinding    string
}

func normalizeTransportOptions(options option.OpenFIRTransportOptions) (transportConfig, error) {
	config := transportConfig{
		mode:              options.Mode,
		tcpLanes:          options.TCPLanes,
		blockSize:         options.BlockSize,
		flushInterval:     defaultFlushInterval,
		udpMTU:            options.UDPMTU,
		fecEnabled:        true,
		fecDataShards:     defaultFECDataShards,
		fecMaxParity:      defaultFECMaxParity,
		pacingInitialMBps: defaultPacingInitMBps,
		pacingMaxMBps:     defaultPacingMaxMBps,
		udpPeerBinding:    options.UDPPeerBinding,
	}
	if config.mode == "" {
		config.mode = "auto"
	}
	switch config.mode {
	case "auto", "udp", "tcp":
	default:
		return config, E.New("openfir: unknown transport mode: ", config.mode)
	}
	if config.tcpLanes == 0 {
		config.tcpLanes = defaultTCPLanes
	}
	if config.tcpLanes < 0 || config.tcpLanes > maxTCPLanes {
		return config, E.New("openfir: tcp_lanes must be between 0 and ", maxTCPLanes)
	}
	if config.blockSize == 0 {
		config.blockSize = defaultBlockSize
	}
	if config.blockSize < minBlockSize || config.blockSize > maxBlockSize {
		return config, E.New("openfir: block_size must be between ", minBlockSize, " and ", maxBlockSize)
	}
	if config.udpMTU == 0 {
		config.udpMTU = defaultUDPMTU
	}
	if config.udpMTU < minUDPMTU || config.udpMTU > maxUDPMTU {
		return config, E.New("openfir: udp_mtu must be between ", minUDPMTU, " and ", maxUDPMTU)
	}
	if options.FEC != nil {
		if options.FEC.Enabled != nil {
			config.fecEnabled = *options.FEC.Enabled
		}
		if options.FEC.DataShards != 0 {
			if options.FEC.DataShards < 4 || options.FEC.DataShards > 16 {
				return config, E.New("openfir: fec.data_shards must be between 4 and 16")
			}
			config.fecDataShards = options.FEC.DataShards
		}
		if options.FEC.MaxParity != 0 {
			if options.FEC.MaxParity < 0 || options.FEC.MaxParity > 16 {
				return config, E.New("openfir: fec.max_parity must be between 0 and 16")
			}
			config.fecMaxParity = options.FEC.MaxParity
		}
	}
	if options.Pacing != nil {
		if options.Pacing.InitialMBps < 0 || options.Pacing.MaxMBps < 0 {
			return config, E.New("openfir: pacing rates must not be negative")
		}
		if options.Pacing.InitialMBps > 0 {
			config.pacingInitialMBps = options.Pacing.InitialMBps
		}
		if options.Pacing.MaxMBps > 0 {
			config.pacingMaxMBps = options.Pacing.MaxMBps
		}
		if config.pacingInitialMBps > config.pacingMaxMBps {
			return config, E.New("openfir: pacing.initial_mbps must not exceed pacing.max_mbps")
		}
	}
	if config.udpPeerBinding == "" {
		config.udpPeerBinding = "probe"
	}
	switch config.udpPeerBinding {
	case "probe", "control_ip":
	default:
		return config, E.New("openfir: unknown udp_peer_binding: ", config.udpPeerBinding)
	}
	return config, nil
}

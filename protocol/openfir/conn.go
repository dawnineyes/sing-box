package openfir

import (
	"bytes"
	"errors"
	"io"
	"net"

	"github.com/sagernet/sing-box/log"
	ofTransport "github.com/sagernet/sing-box/transport/openfir"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

var (
	errUnsupportedNetwork = errors.New("openfir: unsupported network")
	errInvalidDestination = errors.New("openfir: invalid destination header")
)

// openfirSessionConfig maps wire-independent options to the transport session configuration.
func openfirSessionConfig(options transportConfig, logger log.ContextLogger) ofTransport.SessionConfig {
	return ofTransport.SessionConfig{
		Logger:            logger,
		UDPPeerBinding:    options.udpPeerBinding,
		BlockSize:         options.blockSize,
		FlushInterval:     options.flushInterval,
		PacingInitialMBps: options.pacingInitialMBps,
		PacingMaxMBps:     options.pacingMaxMBps,
		FECEnabled:        options.fecEnabled,
		FECDataShards:     options.fecDataShards,
		FECMaxParity:      options.fecMaxParity,
		UDPMTU:            options.udpMTU,
	}
}

// writeDestination writes the openfir/2 stream preface: [1B version][1B network][Socksaddr].
func writeDestination(conn net.Conn, network string, destination M.Socksaddr) error {
	var networkType byte
	switch N.NetworkName(network) {
	case N.NetworkTCP:
		networkType = headerNetworkTCP
	case N.NetworkUDP:
		networkType = headerNetworkUDP
	default:
		return errUnsupportedNetwork
	}
	var buffer bytes.Buffer
	buffer.WriteByte(headerVersion)
	buffer.WriteByte(networkType)
	err := M.SocksaddrSerializer.WriteAddrPort(&buffer, destination)
	if err != nil {
		return err
	}
	_, err = conn.Write(buffer.Bytes())
	return err
}

// readDestination reads the openfir/2 stream preface.
func readDestination(conn net.Conn) (string, M.Socksaddr, error) {
	var header [2]byte
	if _, err := io.ReadFull(conn, header[:]); err != nil {
		return "", M.Socksaddr{}, err
	}
	if header[0] != headerVersion {
		return "", M.Socksaddr{}, errInvalidDestination
	}
	destination, err := M.SocksaddrSerializer.ReadAddrPort(conn)
	if err != nil {
		return "", M.Socksaddr{}, err
	}
	var network string
	switch header[1] {
	case headerNetworkTCP:
		network = N.NetworkTCP
	case headerNetworkUDP:
		network = N.NetworkUDP
	default:
		return "", M.Socksaddr{}, errInvalidDestination
	}
	return network, destination, nil
}

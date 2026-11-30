package openfir

import (
	"bytes"
	"net"
	"testing"

	"github.com/sagernet/sing-box/option"
	M "github.com/sagernet/sing/common/metadata"
)

func TestNormalizeTransportDefaults(t *testing.T) {
	config, err := normalizeTransportOptions(option.OpenFIRTransportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if config.mode != "auto" || config.tcpLanes != 4 || config.blockSize != 65536 || config.udpMTU != 1200 {
		t.Fatalf("unexpected defaults: %+v", config)
	}
	if !config.fecEnabled || config.fecDataShards != 16 || config.fecMaxParity != 8 {
		t.Fatalf("unexpected fec defaults: %+v", config)
	}
	if config.pacingInitialMBps != 4 || config.pacingMaxMBps != 1000 {
		t.Fatalf("unexpected pacing defaults: %+v", config)
	}
	if config.udpPeerBinding != "probe" {
		t.Fatalf("unexpected peer binding default: %s", config.udpPeerBinding)
	}
}

func TestNormalizeTransportValidation(t *testing.T) {
	invalid := []option.OpenFIRTransportOptions{
		{Mode: "quic"},
		{TCPLanes: 99},
		{BlockSize: 1024},
		{UDPMTU: 900},
		{UDPPeerBinding: "any"},
		{FEC: &option.OpenFIRFECOptions{DataShards: 2}},
		{Pacing: &option.OpenFIRPacingOptions{InitialMBps: 100, MaxMBps: 10}},
	}
	for _, options := range invalid {
		if _, err := normalizeTransportOptions(options); err == nil {
			t.Fatalf("expected validation error for %+v", options)
		}
	}
}

func TestDestinationHeaderRoundTrip(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	destinations := []struct {
		network     string
		destination M.Socksaddr
	}{
		{"tcp", M.ParseSocksaddr("example.com:443")},
		{"tcp", M.ParseSocksaddr("127.0.0.1:8080")},
		{"tcp", M.ParseSocksaddr("[::1]:8443")},
		{"udp", M.ParseSocksaddr("1.1.1.1:53")},
	}
	writeErr := make(chan error, 1)
	go func() {
		for _, item := range destinations {
			if err := writeDestination(client, item.network, item.destination); err != nil {
				writeErr <- err
				return
			}
		}
		writeErr <- nil
	}()
	for _, expected := range destinations {
		network, destination, err := readDestination(server)
		if err != nil {
			t.Fatal(err)
		}
		if network != expected.network || destination.String() != expected.destination.String() {
			t.Fatalf("mismatch: got %s %s, want %s %s", network, destination, expected.network, expected.destination)
		}
	}
	if err := <-writeErr; err != nil {
		t.Fatal(err)
	}
}

func TestDestinationHeaderRejectsBadVersion(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	go func() {
		_, _ = client.Write([]byte{0xFF, headerNetworkTCP, 0x01, 0x01, 0x02, 0x03, 0x04})
	}()
	if _, _, err := readDestination(server); err == nil {
		t.Fatal("invalid version must be rejected")
	}
}

func TestWriteDestinationRejectsUnsupportedNetwork(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	if err := writeDestination(client, "icmp", M.ParseSocksaddr("1.1.1.1:0")); err == nil {
		t.Fatal("unsupported network must be rejected")
	}
}

var _ = bytes.Equal

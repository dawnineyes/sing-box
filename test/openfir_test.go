package main

import (
	"net/netip"
	"testing"

	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/json/badoption"
)

const openfirTestSecret = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

func openfirSelfOptions(certPem string, keyPem string, mode string, multiplex bool) option.Options {
	inboundMultiplex := (*option.InboundMultiplexOptions)(nil)
	outboundMultiplex := (*option.OutboundMultiplexOptions)(nil)
	if multiplex {
		inboundMultiplex = &option.InboundMultiplexOptions{Enabled: true}
		outboundMultiplex = &option.OutboundMultiplexOptions{Enabled: true}
	}
	return option.Options{
		Inbounds: []option.Inbound{
			{
				Type: C.TypeMixed,
				Tag:  "mixed-in",
				Options: &option.HTTPMixedInboundOptions{
					ListenOptions: option.ListenOptions{
						Listen:     common.Ptr(badoption.Addr(netip.IPv4Unspecified())),
						ListenPort: clientPort,
					},
				},
			},
			{
				Type: C.TypeOpenFIR,
				Tag:  "openfir-in",
				Options: &option.OpenFIRInboundOptions{
					ListenOptions: option.ListenOptions{
						Listen:     common.Ptr(badoption.Addr(netip.IPv4Unspecified())),
						ListenPort: serverPort,
					},
					Users: []option.OpenFIRUser{{
						Name:   "test",
						Secret: openfirTestSecret,
					}},
					Transport: &option.OpenFIRTransportOptions{
						Mode:     mode,
						TCPLanes: 2,
					},
					Multiplex: inboundMultiplex,
					InboundTLSOptionsContainer: option.InboundTLSOptionsContainer{
						TLS: &option.InboundTLSOptions{
							Enabled:         true,
							ServerName:      "example.org",
							CertificatePath: certPem,
							KeyPath:         keyPem,
							ALPN:            badoption.Listable[string]{"openfir/2"},
						},
					},
				},
			},
		},
		Outbounds: []option.Outbound{
			{
				Type: C.TypeDirect,
			},
			{
				Type: C.TypeOpenFIR,
				Tag:  "openfir-out",
				Options: &option.OpenFIROutboundOptions{
					ServerOptions: option.ServerOptions{
						Server:     "127.0.0.1",
						ServerPort: serverPort,
					},
					Name:   "test",
					Secret: openfirTestSecret,
					Transport: &option.OpenFIRTransportOptions{
						Mode:     mode,
						TCPLanes: 2,
					},
					Multiplex: outboundMultiplex,
					OutboundTLSOptionsContainer: option.OutboundTLSOptionsContainer{
						TLS: &option.OutboundTLSOptions{
							Enabled:         true,
							ServerName:      "example.org",
							CertificatePath: certPem,
							ALPN:            badoption.Listable[string]{"openfir/2"},
						},
					},
				},
			},
		},
		Route: &option.RouteOptions{
			Rules: []option.Rule{
				{
					Type: C.RuleTypeDefault,
					DefaultOptions: option.DefaultRule{
						RawDefaultRule: option.RawDefaultRule{
							Inbound: []string{"mixed-in"},
						},
						RuleAction: option.RuleAction{
							Action: C.RuleActionTypeRoute,
							RouteOptions: option.RouteActionOptions{
								Outbound: "openfir-out",
							},
						},
					},
				},
			},
		},
	}
}

func TestOpenFIRSelf(t *testing.T) {
	_, certPem, keyPem := createSelfSignedCertificate(t, "example.org")
	startInstance(t, openfirSelfOptions(certPem, keyPem, "auto", false))
	testSuitLargeUDP(t, clientPort, testPort)
}

func TestOpenFIRSelfMultiplex(t *testing.T) {
	_, certPem, keyPem := createSelfSignedCertificate(t, "example.org")
	startInstance(t, openfirSelfOptions(certPem, keyPem, "auto", true))
	testSuitLargeUDP(t, clientPort, testPort)
}

func TestOpenFIRTCPOnly(t *testing.T) {
	_, certPem, keyPem := createSelfSignedCertificate(t, "example.org")
	startInstance(t, openfirSelfOptions(certPem, keyPem, "tcp", false))
	testSuit(t, clientPort, testPort)
}

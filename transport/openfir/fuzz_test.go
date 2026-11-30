package openfir

import (
	"bytes"
	"testing"
)

func FuzzReadClientHello(f *testing.F) {
	f.Add([]byte{})
	f.Add(bytes.Repeat([]byte{0x01}, 7))
	hello := &ClientHello{Version: ProtocolVersion, Flags: CapabilityTCPLanes, UserName: "alice"}
	f.Add(hello.Marshal())
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = ReadClientHello(bytes.NewReader(data))
	})
}

func FuzzReadServerHello(f *testing.F) {
	serverHello := &ServerHello{Version: ProtocolVersion, Flags: CapabilityUDP, SessionID: 1, UDPPort: 443}
	f.Add(serverHello.MarshalResponse())
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = ReadServerHello(bytes.NewReader(data))
	})
}

func FuzzDecodeUDPSlice(f *testing.F) {
	f.Add([]byte{})
	f.Add(encodeUDPSlice(1, 0, 0, 1, 12345, []byte("payload")))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _, _, _, _, _, _ = decodeUDPSlice(data)
	})
}

func FuzzDecodeBlockRanges(f *testing.F) {
	f.Add(EncodeBlockRanges([]BlockRange{{Start: 1, Count: 2}}))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = DecodeBlockRanges(data)
	})
}

func FuzzDecodeFeedback(f *testing.F) {
	f.Add(Feedback{WireBytesDelivered: 1, NormGradient: 0.1, LossRatio: 0.2}.Encode())
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = DecodeFeedback(data)
	})
}

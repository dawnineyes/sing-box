package openfir

import (
	"context"
	"io"
	"math"
	"net"
	"testing"
	"time"
)

func TestBlockRangeCodec(t *testing.T) {
	ranges := []BlockRange{{Start: 1, Count: 3}, {Start: 10, Count: 1}, {Start: 100, Count: 250}}
	decoded, err := DecodeBlockRanges(EncodeBlockRanges(ranges))
	if err != nil {
		t.Fatal(err)
	}
	if len(decoded) != len(ranges) {
		t.Fatalf("range count mismatch: %d", len(decoded))
	}
	for index := range ranges {
		if decoded[index] != ranges[index] {
			t.Fatalf("range %d mismatch: %+v", index, decoded[index])
		}
	}
}

func TestSeqsToRanges(t *testing.T) {
	ranges := seqsToRanges([]uint32{5, 6, 7, 9, 12, 13})
	expected := []BlockRange{{Start: 5, Count: 3}, {Start: 9, Count: 1}, {Start: 12, Count: 2}}
	if len(ranges) != len(expected) {
		t.Fatalf("unexpected ranges: %+v", ranges)
	}
	for index := range expected {
		if ranges[index] != expected[index] {
			t.Fatalf("range %d mismatch: %+v", index, ranges[index])
		}
	}
}

func TestFeedbackCodec(t *testing.T) {
	feedback := Feedback{
		WireBytesDelivered: 1234567,
		NormGradient:       0.125,
		StandingQueueUs:    -4200,
		LossRatio:          0.03125,
		FECRecovered:       77,
	}
	decoded, err := DecodeFeedback(feedback.Encode())
	if err != nil {
		t.Fatal(err)
	}
	if decoded.WireBytesDelivered != feedback.WireBytesDelivered ||
		decoded.FECRecovered != feedback.FECRecovered ||
		math.Abs(decoded.NormGradient-feedback.NormGradient) > 1e-9 ||
		math.Abs(decoded.LossRatio-feedback.LossRatio) > 1e-9 ||
		decoded.StandingQueueUs != feedback.StandingQueueUs {
		t.Fatalf("feedback mismatch: %+v", decoded)
	}
}

func TestHalfCloseCodec(t *testing.T) {
	offset, err := DecodeHalfClose(EncodeHalfClose(1 << 40))
	if err != nil {
		t.Fatal(err)
	}
	if offset != 1<<40 {
		t.Fatalf("offset mismatch: %d", offset)
	}
	if _, err = DecodeHalfClose([]byte{0x00}); err == nil {
		t.Fatal("truncated half-close must be rejected")
	}
}

func TestUDPHeaderPeek(t *testing.T) {
	cipher, _ := testSessionCipher(t)
	wire, _ := cipher.Seal(nil, 0x03, []byte("payload"))
	flags, sessionID, seq, ok := PeekUDPHeader(wire)
	if !ok || flags != 0x03 || sessionID != 9 || seq != 1 {
		t.Fatalf("unexpected header: %d %d %d %v", flags, sessionID, seq, ok)
	}
	if _, _, _, ok = PeekUDPHeader([]byte("garbage")); ok {
		t.Fatal("garbage header must be rejected")
	}
}

func testSessionCipher(t *testing.T) (*SessionCipher, *SessionCipher) {
	t.Helper()
	clientPrivate, clientPublic, err := GenerateX25519()
	if err != nil {
		t.Fatal(err)
	}
	serverPrivate, serverPublic, err := GenerateX25519()
	if err != nil {
		t.Fatal(err)
	}
	clientKeys, err := DeriveSessionKeys(testUserKey, clientPrivate, serverPublic, 9)
	if err != nil {
		t.Fatal(err)
	}
	serverKeys, err := DeriveSessionKeys(testUserKey, serverPrivate, clientPublic, 9)
	if err != nil {
		t.Fatal(err)
	}
	clientCipher, err := NewSessionCipher(clientKeys, 9, true)
	if err != nil {
		t.Fatal(err)
	}
	serverCipher, err := NewSessionCipher(serverKeys, 9, false)
	if err != nil {
		t.Fatal(err)
	}
	return clientCipher, serverCipher
}

func TestIdleTimeout(t *testing.T) {
	server := NewServer(ServerConfig{
		Users:         map[string][32]byte{"default": testUserKey},
		SessionConfig: SessionConfig{BlockSize: 16 * 1024},
		IdleTimeout:   2 * time.Second,
	})
	clientControl, serverControl := net.Pipe()
	accepted := make(chan *Session, 1)
	go func() {
		session, err := server.Accept(context.Background(), serverControl, testEKM())
		if err == nil {
			accepted <- session
		}
	}()
	clientSession, err := Dial(context.Background(), DialConfig{
		ControlConn:   clientControl,
		ControlEKM:    testEKM(),
		UserKey:       testUserKey,
		UserName:      "default",
		TCPLanes:      1,
		SessionConfig: SessionConfig{BlockSize: 16 * 1024},
		DialLane: func(ctx context.Context) (net.Conn, []byte, error) {
			laneClient, laneServer := net.Pipe()
			go func() {
				var kind [1]byte
				if _, readErr := io.ReadFull(laneServer, kind[:]); readErr != nil {
					return
				}
				attach, readErr := ReadLaneAttach(laneServer)
				if readErr != nil {
					return
				}
				_ = server.HandleLane(laneServer, testEKM(), attach)
			}()
			return laneClient, testEKM(), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	serverSession := <-accepted
	defer server.Close()
	defer clientSession.Close()
	// Both sides stay silent: the server must reclaim the idle session.
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if serverSession.isClosed() {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("idle session was not closed")
}

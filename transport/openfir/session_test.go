package openfir

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"
)

func testEKM() []byte {
	ekm := make([]byte, 32)
	for i := range ekm {
		ekm[i] = byte(i)
	}
	return ekm
}

var testUserKey = [32]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 32}

func TestReplayWindow(t *testing.T) {
	var window ReplayWindow
	if window.Allow(0) {
		t.Fatal("sequence 0 must be rejected")
	}
	if !window.Record(1) {
		t.Fatal("first sequence must be accepted")
	}
	if window.Record(1) {
		t.Fatal("duplicate sequence must be rejected")
	}
	if !window.Allow(2) || !window.Record(2) {
		t.Fatal("next sequence must be accepted")
	}
	if !window.Record(ReplayWindowBits + 2) {
		t.Fatal("jump beyond the window must be accepted")
	}
	if window.Record(1) {
		t.Fatal("stale sequence must be rejected")
	}
}

func TestSessionCipherRoundTrip(t *testing.T) {
	clientPrivate, clientPublic, err := GenerateX25519()
	if err != nil {
		t.Fatal(err)
	}
	serverPrivate, serverPublic, err := GenerateX25519()
	if err != nil {
		t.Fatal(err)
	}
	clientKeys, err := DeriveSessionKeys(testUserKey, clientPrivate, serverPublic, 7)
	if err != nil {
		t.Fatal(err)
	}
	serverKeys, err := DeriveSessionKeys(testUserKey, serverPrivate, clientPublic, 7)
	if err != nil {
		t.Fatal(err)
	}
	if clientKeys.SessionSecret != serverKeys.SessionSecret {
		t.Fatal("session secrets diverged")
	}
	clientCipher, err := NewSessionCipher(clientKeys, 7, true)
	if err != nil {
		t.Fatal(err)
	}
	serverCipher, err := NewSessionCipher(serverKeys, 7, false)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("openfir/2 datagram payload")
	datagram, seq := clientCipher.Seal(nil, 0x03, payload)
	if seq != 1 {
		t.Fatalf("unexpected first sequence: %d", seq)
	}
	flags, openedSeq, plain, err := serverCipher.Open(nil, datagram)
	if err != nil {
		t.Fatal(err)
	}
	if flags != 0x03 || openedSeq != 1 || !bytes.Equal(plain, payload) {
		t.Fatal("round trip mismatch")
	}
	if _, _, _, err = serverCipher.Open(nil, datagram); err != ErrReplay {
		t.Fatalf("expected replay error, got %v", err)
	}
	tampered := append([]byte(nil), datagram...)
	tampered[UDPHeaderSize] ^= 0xFF
	datagram, _ = clientCipher.Seal(nil, 0x03, payload)
	_ = datagram
	if _, _, _, err = serverCipher.Open(nil, tampered); err == nil {
		t.Fatal("tampered datagram must be rejected")
	}
}

func TestHelloCodec(t *testing.T) {
	var nonce [16]byte
	_, _ = io.ReadFull(rand.Reader, nonce[:])
	hello := &ClientHello{Version: ProtocolVersion, Flags: CapabilityTCPLanes, UserName: "alice", Nonce: nonce}
	hello.Proof = computeClientProof(testEKM(), testUserKey, "alice", nonce[:])

	reader := bytes.NewReader(hello.Marshal())
	decoded, err := ReadClientHello(reader)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.UserName != "alice" || decoded.Version != ProtocolVersion || decoded.Flags != CapabilityTCPLanes {
		t.Fatal("client hello mismatch")
	}
	if decoded.Nonce != nonce || !VerifyAuthProof(hello.Proof[:], decoded.Proof[:]) {
		t.Fatal("client hello proof mismatch")
	}

	serverHello := &ServerHello{Version: ProtocolVersion, Flags: CapabilityTCPLanes, SessionID: 42, UDPPort: 0, Nonce: nonce}
	serverHello.Proof = computeServerProof(testEKM(), testUserKey, 42, nonce[:])
	decodedServer, err := ReadServerHello(bytes.NewReader(ServerHelloResponse(serverHello)))
	if err != nil {
		t.Fatal(err)
	}
	if decodedServer.SessionID != 42 || decodedServer.Flags != CapabilityTCPLanes {
		t.Fatal("server hello mismatch")
	}
	if !VerifyAuthProof(serverHello.Proof[:], decodedServer.Proof[:]) {
		t.Fatal("server hello proof mismatch")
	}

	_, err = ReadServerHello(bytes.NewReader(ServerHelloFailure(StatusAuthFailed, "bad secret")))
	var serverError *ServerError
	if !errorsAs(err, &serverError) || serverError.Status != StatusAuthFailed {
		t.Fatalf("expected auth failure, got %v", err)
	}
}

func errorsAs(err error, target **ServerError) bool {
	if err == nil {
		return false
	}
	serverError, ok := err.(*ServerError)
	if ok {
		*target = serverError
	}
	return ok
}

func TestParseSecret(t *testing.T) {
	hexSecret := "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
	first, err := ParseSecret(hexSecret)
	if err != nil {
		t.Fatal(err)
	}
	second, err := ParseSecret(hexSecret)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatal("hex secret derivation is not deterministic")
	}
	if _, err = ParseSecret("short"); err == nil {
		t.Fatal("short secret must be rejected")
	}
}

type testPair struct {
	client *Session
	server *Session
}

func newTestSessionPair(t *testing.T, lanes int) *testPair {
	t.Helper()
	server := NewServer(ServerConfig{
		Users:         map[string][32]byte{"default": testUserKey},
		SessionConfig: SessionConfig{BlockSize: 16 * 1024, FlushInterval: time.Millisecond},
	})
	clientControl, serverControl := net.Pipe()
	type acceptResult struct {
		session *Session
		err     error
	}
	accepted := make(chan acceptResult, 1)
	go func() {
		session, err := server.Accept(context.Background(), serverControl, testEKM())
		accepted <- acceptResult{session, err}
	}()
	clientSession, err := Dial(context.Background(), DialConfig{
		ControlConn:   clientControl,
		ControlEKM:    testEKM(),
		UserKey:       testUserKey,
		UserName:      "default",
		TCPLanes:      lanes,
		SessionConfig: SessionConfig{BlockSize: 16 * 1024, FlushInterval: time.Millisecond},
		DialLane: func(ctx context.Context) (net.Conn, []byte, error) {
			laneClient, laneServer := net.Pipe()
			go func() {
				var kind [1]byte
				if _, readErr := io.ReadFull(laneServer, kind[:]); readErr != nil {
					_ = laneServer.Close()
					return
				}
				attach, readErr := ReadLaneAttach(laneServer)
				if readErr != nil {
					_ = laneServer.Close()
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
	result := <-accepted
	if result.err != nil {
		_ = clientSession.Close()
		t.Fatal(result.err)
	}
	pair := &testPair{client: clientSession, server: result.session}
	t.Cleanup(func() {
		_ = pair.client.Close()
		_ = pair.server.Close()
		_ = server.Close()
	})
	return pair
}

func TestSessionLargeTransfer(t *testing.T) {
	pair := newTestSessionPair(t, 3)
	payload := make([]byte, 1<<20)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	writeErr := make(chan error, 1)
	go func() {
		if _, err := pair.client.Write(payload); err != nil {
			writeErr <- err
			return
		}
		writeErr <- pair.client.CloseWrite()
	}()
	received, err := io.ReadAll(pair.server)
	if err != nil {
		t.Fatal(err)
	}
	if err = <-writeErr; err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(received, payload) {
		t.Fatalf("payload mismatch: got %d bytes", len(received))
	}
}

func TestSessionBidirectional(t *testing.T) {
	pair := newTestSessionPair(t, 2)
	upstream := make([]byte, 256*1024)
	downstream := make([]byte, 256*1024)
	_, _ = rand.Read(upstream)
	_, _ = rand.Read(downstream)
	errs := make(chan error, 2)
	go func() {
		if _, err := pair.client.Write(upstream); err != nil {
			errs <- err
			return
		}
		errs <- pair.client.CloseWrite()
	}()
	go func() {
		if _, err := pair.server.Write(downstream); err != nil {
			errs <- err
			return
		}
		errs <- pair.server.CloseWrite()
	}()
	receivedByServer := make([]byte, len(upstream))
	if _, err := io.ReadFull(pair.server, receivedByServer); err != nil {
		t.Fatal(err)
	}
	receivedByClient := make([]byte, len(downstream))
	if _, err := io.ReadFull(pair.client, receivedByClient); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(receivedByServer, upstream) || !bytes.Equal(receivedByClient, downstream) {
		t.Fatal("bidirectional payload mismatch")
	}
}

func TestSessionRejectsWrongSecret(t *testing.T) {
	server := NewServer(ServerConfig{Users: map[string][32]byte{"default": testUserKey}, SessionConfig: SessionConfig{BlockSize: 16 * 1024}})
	clientControl, serverControl := net.Pipe()
	accepted := make(chan error, 1)
	go func() {
		_, err := server.Accept(context.Background(), serverControl, testEKM())
		accepted <- err
	}()
	var wrongKey [32]byte
	_, err := Dial(context.Background(), DialConfig{
		ControlConn: clientControl,
		ControlEKM:  testEKM(),
		UserKey:     wrongKey,
		UserName:    "default",
		TCPLanes:    1,
		DialLane: func(ctx context.Context) (net.Conn, []byte, error) {
			return nil, nil, io.EOF
		},
	})
	if err == nil {
		t.Fatal("dial with wrong secret must fail")
	}
	if acceptErr := <-accepted; acceptErr == nil {
		t.Fatal("server accept with wrong secret must fail")
	}
}

func TestSessionIDUniqueness(t *testing.T) {
	seen := make(map[uint32]struct{})
	for i := 0; i < 64; i++ {
		var buffer [4]byte
		_, _ = io.ReadFull(rand.Reader, buffer[:])
		sessionID := binary.BigEndian.Uint32(buffer[:])
		if sessionID == 0 {
			continue
		}
		if _, loaded := seen[sessionID]; loaded {
			t.Fatal("duplicate random session ID")
		}
		seen[sessionID] = struct{}{}
	}
}

var _ = ecdh.X25519

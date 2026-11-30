package openfir

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net"
	"testing"
	"time"

	M "github.com/sagernet/sing/common/metadata"
)

func newUDPTestPair(t *testing.T, lanes int, wrap func(net.Conn) net.Conn) *testPair {
	t.Helper()
	tcpListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tcpListener.Close() })
	udpConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(ServerConfig{
		Users:         map[string][32]byte{"default": testUserKey},
		SessionConfig: SessionConfig{BlockSize: 16 * 1024, FlushInterval: time.Millisecond},
	})
	server.RunUDP(udpConn, uint16(udpConn.LocalAddr().(*net.UDPAddr).Port))
	t.Cleanup(func() { _ = server.Close() })

	type acceptResult struct {
		session *Session
		err     error
	}
	accepted := make(chan acceptResult, 1)
	go func() {
		controlConn, acceptErr := tcpListener.Accept()
		if acceptErr != nil {
			accepted <- acceptResult{nil, acceptErr}
			return
		}
		go func() {
			session, sessionErr := server.Accept(context.Background(), controlConn, testEKM())
			accepted <- acceptResult{session, sessionErr}
		}()
		for i := 0; i < lanes; i++ {
			laneConn, laneErr := tcpListener.Accept()
			if laneErr != nil {
				return
			}
			go func(conn net.Conn) {
				var kind [1]byte
				if _, readErr := io.ReadFull(conn, kind[:]); readErr != nil {
					_ = conn.Close()
					return
				}
				attach, readErr := ReadLaneAttach(conn)
				if readErr != nil {
					_ = conn.Close()
					return
				}
				_ = server.HandleLane(conn, testEKM(), attach)
			}(laneConn)
		}
	}()

	controlConn, err := net.Dial("tcp", tcpListener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	clientSession, err := Dial(context.Background(), DialConfig{
		ControlConn:   controlConn,
		ControlEKM:    testEKM(),
		UserKey:       testUserKey,
		UserName:      "default",
		TCPLanes:      lanes,
		SessionConfig: SessionConfig{BlockSize: 16 * 1024, FlushInterval: time.Millisecond},
		EnableUDP:     true,
		DialLane: func(ctx context.Context) (net.Conn, []byte, error) {
			laneConn, dialErr := net.Dial("tcp", tcpListener.Addr().String())
			if dialErr != nil {
				return nil, nil, dialErr
			}
			return laneConn, testEKM(), nil
		},
		DialUDP: func(ctx context.Context, remote M.Socksaddr) (net.Conn, error) {
			conn, dialErr := net.Dial("udp", remote.String())
			if dialErr != nil {
				return nil, dialErr
			}
			if wrap != nil {
				return wrap(conn), nil
			}
			return conn, nil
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
		_ = tcpListener.Close()
	})
	return pair
}

func TestUDPCarrierActive(t *testing.T) {
	pair := newUDPTestPair(t, 1, nil)
	state := pair.client.currentUDP()
	if state == nil {
		t.Fatal("client udp carrier was not established")
	}
	if !state.active() {
		t.Fatal("client udp carrier is not active")
	}
	if pair.client.cipher == nil || pair.server.cipher == nil {
		t.Fatal("session ciphers are missing")
	}
}

func TestUDPCarrierLargeTransfer(t *testing.T) {
	pair := newUDPTestPair(t, 2, nil)
	payload := make([]byte, 768*1024)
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
		t.Fatalf("udp payload mismatch: got %d of %d bytes", len(received), len(payload))
	}
}

func TestUDPCarrierBidirectional(t *testing.T) {
	pair := newUDPTestPair(t, 1, nil)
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
	receivedUpstream := make([]byte, len(upstream))
	if _, err := io.ReadFull(pair.server, receivedUpstream); err != nil {
		t.Fatal(err)
	}
	receivedDownstream := make([]byte, len(downstream))
	if _, err := io.ReadFull(pair.client, receivedDownstream); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(receivedUpstream, upstream) || !bytes.Equal(receivedDownstream, downstream) {
		t.Fatal("udp bidirectional payload mismatch")
	}
}

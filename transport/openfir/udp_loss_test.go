package openfir

import (
	"bytes"
	"crypto/rand"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// lossyConn deterministically drops datagrams to exercise FEC/NACK and failover.
type lossyConn struct {
	net.Conn

	writeDropEvery int
	readDropEvery  int
	allowWrites    int
	allowReads     int

	access     sync.Mutex
	writeCount int
	readCount  int

	dropped atomic.Int64
}

func (c *lossyConn) Write(p []byte) (int, error) {
	c.access.Lock()
	c.writeCount++
	count := c.writeCount
	drop := c.writeDropEvery == 1 && count > c.allowWrites ||
		c.writeDropEvery > 1 && count > c.allowWrites && count%c.writeDropEvery == 0
	c.access.Unlock()
	if drop {
		c.dropped.Add(1)
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func (c *lossyConn) Read(p []byte) (int, error) {
	for {
		n, err := c.Conn.Read(p)
		if err != nil {
			return n, err
		}
		c.access.Lock()
		c.readCount++
		count := c.readCount
		drop := c.readDropEvery == 1 && count > c.allowReads ||
			c.readDropEvery > 1 && count > c.allowReads && count%c.readDropEvery == 0
		c.access.Unlock()
		if drop {
			c.dropped.Add(1)
			continue
		}
		return n, nil
	}
}

func TestUDPCarrierLossyTransfer(t *testing.T) {
	var wrapped *lossyConn
	pair := newUDPTestPair(t, 2, func(conn net.Conn) net.Conn {
		wrapped = &lossyConn{
			Conn:           conn,
			writeDropEvery: 7,
			readDropEvery:  9,
			allowWrites:    3,
			allowReads:     2,
		}
		return wrapped
	})
	payload := make([]byte, 512*1024)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		if _, err := pair.client.Write(payload); err != nil {
			done <- err
			return
		}
		done <- pair.client.CloseWrite()
	}()
	type readResult struct {
		data []byte
		err  error
	}
	readDone := make(chan readResult, 1)
	go func() {
		data, err := io.ReadAll(pair.server)
		readDone <- readResult{data, err}
	}()
	select {
	case result := <-readDone:
		if result.err != nil {
			t.Fatal(result.err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(result.data, payload) {
			t.Fatalf("lossy payload mismatch: got %d of %d bytes", len(result.data), len(payload))
		}
		if wrapped.dropped.Load() == 0 {
			t.Fatal("loss injection did not drop any datagram")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("lossy transfer timed out")
	}
}

func TestUDPCarrierBlackholeFailover(t *testing.T) {
	pair := newUDPTestPair(t, 2, func(conn net.Conn) net.Conn {
		return &lossyConn{
			Conn:           conn,
			writeDropEvery: 1,
			readDropEvery:  1,
			allowWrites:    3,
			allowReads:     2,
		}
	})
	state := pair.client.currentUDP()
	if state == nil || !state.active() {
		t.Fatal("udp carrier was not active before the blackhole")
	}
	payload := make([]byte, 256*1024)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		if _, err := pair.client.Write(payload); err != nil {
			done <- err
			return
		}
		done <- pair.client.CloseWrite()
	}()
	type readResult struct {
		data []byte
		err  error
	}
	readDone := make(chan readResult, 1)
	go func() {
		data, err := io.ReadAll(pair.server)
		readDone <- readResult{data, err}
	}()
	select {
	case result := <-readDone:
		if result.err != nil {
			t.Fatal(result.err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(result.data, payload) {
			t.Fatalf("failover payload mismatch: got %d of %d bytes", len(result.data), len(payload))
		}
		if !state.degraded.Load() {
			t.Fatal("udp carrier did not degrade after the blackhole")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("blackhole failover timed out")
	}
}

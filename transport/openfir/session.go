// SPDX-License-Identifier: Apache-2.0
// Ported to sing-box (GPLv3) from OpenFIR v2.0.0 (github.com/openfir/openfir), Apache-2.0.
// OpenFIR wire protocol profile "openfir/2" - session and reliable byte stream.

package openfir

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
)

const (
	blockHeaderSize    = 13 // streamOffset(8) + payloadLen(4) + flags(1)
	tcpFrameHeaderSize = 9  // blockSeq(4) + encoding(1) + wireLen(4)
	handshakeTimeout   = 10 * time.Second
)

// SessionConfig holds tunables shared by both peers.
type SessionConfig struct {
	BlockSize     int
	FlushInterval time.Duration
	MaxTxBuffer   int

	Logger logger.Logger

	UDPPeerBinding string

	PacingInitialMBps float64
	PacingMaxMBps     float64
	FECEnabled        bool
	FECDataShards     int
	FECMaxParity      int
	UDPMTU            int
}

func (c SessionConfig) normalized() SessionConfig {
	if c.BlockSize <= 0 {
		c.BlockSize = 64 * 1024
	}
	if c.BlockSize < 4096 {
		c.BlockSize = 4096
	}
	if c.BlockSize > 256*1024 {
		c.BlockSize = 256 * 1024
	}
	if c.FlushInterval <= 0 {
		c.FlushInterval = 200 * time.Microsecond
	}
	if c.MaxTxBuffer <= 0 {
		c.MaxTxBuffer = 8 * c.BlockSize
	}
	if c.PacingInitialMBps <= 0 {
		c.PacingInitialMBps = 4
	}
	if c.PacingMaxMBps <= 0 {
		c.PacingMaxMBps = 1000
	}
	if c.FECDataShards <= 0 {
		c.FECDataShards = 16
	}
	if c.FECMaxParity < 0 {
		c.FECMaxParity = 0
	}
	if c.FECMaxParity == 0 {
		c.FECMaxParity = 8
	}
	if c.UDPMTU <= 0 {
		c.UDPMTU = 1200
	}
	if c.UDPPeerBinding == "" {
		c.UDPPeerBinding = "probe"
	}
	return c
}

// Session is a reliable, ordered, full-duplex byte stream over OpenFIR carriers.
// It implements net.Conn.
type Session struct {
	sessionID   uint32
	keys        *SessionKeys
	config      SessionConfig
	control     *ControlChannel
	controlConn net.Conn
	isClient    bool

	cipher    *SessionCipher
	udpAccess sync.Mutex
	udp       *udpState

	lanesAccess sync.Mutex
	lanes       []net.Conn
	lanesCond   *sync.Cond
	laneIndex   uint32

	txAccess   sync.Mutex
	txCond     *sync.Cond
	txBuffer   []byte
	txOffset   uint64
	txSeq      uint32
	txClosed   bool
	txDeadline time.Time
	txTimer    *time.Timer

	rxAccess     sync.Mutex
	rxCond       *sync.Cond
	rxBlocks     map[uint64][]byte
	rxNext       uint64
	rxPending    []byte
	rxPendingAt  int
	rxClosed     bool
	rxHalfClosed bool
	rxEOFAt      uint64
	rxErr        error
	rxDeadline   time.Time
	rxTimer      *time.Timer

	closed    chan struct{}
	closeOnce sync.Once
	onClose   func()

	lastActive atomic.Int64

	writerOnce sync.Once
	readerOnce sync.Once
}

func newSession(controlConn net.Conn, sessionID uint32, keys *SessionKeys, isClient bool, config SessionConfig) *Session {
	session := &Session{
		sessionID:   sessionID,
		keys:        keys,
		config:      config.normalized(),
		controlConn: controlConn,
		control:     NewControlChannel(controlConn),
		isClient:    isClient,
		closed:      make(chan struct{}),
		rxBlocks:    make(map[uint64][]byte),
	}
	session.lanesCond = sync.NewCond(&session.lanesAccess)
	session.txCond = sync.NewCond(&session.txAccess)
	session.rxCond = sync.NewCond(&session.rxAccess)
	session.lastActive.Store(time.Now().UnixNano())
	return session
}

func (s *Session) touch() {
	s.lastActive.Store(time.Now().UnixNano())
}

// isClosed reports whether the session has been closed.
func (s *Session) isClosed() bool {
	select {
	case <-s.closed:
		return true
	default:
		return false
	}
}

// idleDuration reports how long the session has been inactive.
func (s *Session) idleDuration() time.Duration {
	return time.Duration(time.Now().UnixNano() - s.lastActive.Load())
}

// SessionID returns the session identifier assigned by the server.
func (s *Session) SessionID() uint32 {
	return s.sessionID
}

// SetOnClose registers a callback invoked once when the session is closed.
func (s *Session) SetOnClose(onClose func()) {
	s.onClose = onClose
}

func (s *Session) startControlReader() {
	s.readerOnce.Do(func() {
		go s.controlReadLoop()
	})
}

func (s *Session) startWriter() {
	s.writerOnce.Do(func() {
		go s.writeLoop()
	})
}

func (s *Session) attachLane(conn net.Conn) {
	s.lanesAccess.Lock()
	s.lanes = append(s.lanes, conn)
	s.lanesCond.Broadcast()
	s.lanesAccess.Unlock()
	go s.laneReadLoop(conn)
	s.startWriter()
}

func (s *Session) controlReadLoop() {
	for {
		messageType, body, err := s.control.Recv()
		if err == nil {
			s.touch()
		}
		if err != nil {
			s.setReadError(err)
			s.Close()
			return
		}
		switch messageType {
		case MsgPing:
			_ = s.control.Send(MsgPong, body)
		case MsgPong:
		case MsgHalfClose:
			streamOffset, decodeErr := DecodeHalfClose(body)
			if decodeErr != nil {
				streamOffset = 0
			}
			s.setRemoteHalfClose(streamOffset)
		case MsgGoAway:
			s.setRemoteHalfClose(0)
		case MsgError:
			s.setReadError(errors.New("openfir: peer error: " + string(body)))
			s.Close()
			return
		case MsgBlockAck:
			if udp := s.currentUDP(); udp != nil {
				udp.handleAck(body)
			}
		case MsgBlockNack:
			if udp := s.currentUDP(); udp != nil {
				udp.handleNack(body)
			}
		case MsgFeedback:
			if udp := s.currentUDP(); udp != nil {
				udp.handleFeedback(body)
			}
		case MsgWindowUpdate:
			// Receive window updates are reserved; TCP back-pressure and MaxTxBuffer bound the sender.
		case MsgRebind, MsgRekey:
			// Reserved in openfir/2 v1; ignore unknown reserved messages.
		default:
			// Unknown message types are ignored for forward compatibility.
		}
	}
}

func (s *Session) laneReadLoop(conn net.Conn) {
	header := make([]byte, tcpFrameHeaderSize)
	for {
		if _, err := io.ReadFull(conn, header); err != nil {
			s.setReadError(err)
			return
		}
		wireLength := binary.BigEndian.Uint32(header[5:9])
		if wireLength < blockHeaderSize || int(wireLength) > s.config.BlockSize+blockHeaderSize {
			s.setReadError(errors.New("openfir: invalid block frame length"))
			s.Close()
			return
		}
		payload := make([]byte, wireLength)
		if _, err := io.ReadFull(conn, payload); err != nil {
			s.setReadError(err)
			return
		}
		streamOffset := binary.BigEndian.Uint64(payload[0:8])
		payloadLength := binary.BigEndian.Uint32(payload[8:12])
		if int(payloadLength)+blockHeaderSize != len(payload) {
			s.setReadError(errors.New("openfir: malformed block header"))
			s.Close()
			return
		}
		s.onBlock(streamOffset, payload[blockHeaderSize:])
	}
}

func (s *Session) onBlock(streamOffset uint64, data []byte) {
	s.touch()
	s.rxAccess.Lock()
	defer s.rxAccess.Unlock()
	if s.rxClosed || s.rxErr != nil {
		return
	}
	if streamOffset < s.rxNext {
		skip := s.rxNext - streamOffset
		if skip >= uint64(len(data)) {
			return
		}
		data = data[skip:]
		streamOffset = s.rxNext
	}
	if existing, loaded := s.rxBlocks[streamOffset]; loaded && len(existing) >= len(data) {
		return
	}
	copied := append([]byte(nil), data...)
	s.rxBlocks[streamOffset] = copied
	for {
		next, loaded := s.rxBlocks[s.rxNext]
		if !loaded {
			break
		}
		delete(s.rxBlocks, s.rxNext)
		s.rxPending = append(s.rxPending, next...)
		s.rxNext += uint64(len(next))
	}
	if s.rxHalfClosed && s.rxNext >= s.rxEOFAt {
		s.rxClosed = true
	}
	s.rxCond.Broadcast()
}

// setRemoteHalfClose marks the peer as done sending. Incoming blocks are still accepted
// until every byte up to streamOffset has been delivered, because the control channel and
// the data lanes are independent TCP connections with no cross-connection ordering.
func (s *Session) setRemoteHalfClose(streamOffset uint64) {
	s.rxAccess.Lock()
	s.rxHalfClosed = true
	s.rxEOFAt = streamOffset
	if s.rxNext >= streamOffset {
		s.rxClosed = true
	}
	s.rxCond.Broadcast()
	s.rxAccess.Unlock()
}

func (s *Session) setReadError(err error) {
	s.rxAccess.Lock()
	if s.rxErr == nil {
		s.rxErr = err
	}
	s.rxCond.Broadcast()
	s.rxAccess.Unlock()
}

// Read implements net.Conn.
func (s *Session) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	s.rxAccess.Lock()
	defer s.rxAccess.Unlock()
	for {
		if s.rxPendingAt < len(s.rxPending) {
			s.touch()
			n := copy(p, s.rxPending[s.rxPendingAt:])
			s.rxPendingAt += n
			if s.rxPendingAt == len(s.rxPending) {
				s.rxPending = nil
				s.rxPendingAt = 0
			}
			return n, nil
		}
		if s.rxErr != nil {
			return 0, s.rxErr
		}
		if s.rxClosed {
			return 0, io.EOF
		}
		if !s.rxDeadline.IsZero() && !time.Now().Before(s.rxDeadline) {
			return 0, os.ErrDeadlineExceeded
		}
		s.rxCond.Wait()
	}
}

func (s *Session) writeLoop() {
	for {
		s.txAccess.Lock()
		for len(s.txBuffer) == 0 && !s.txClosed {
			s.txAccess.Unlock()
			select {
			case <-s.closed:
				return
			default:
			}
			s.txAccess.Lock()
			if len(s.txBuffer) == 0 && !s.txClosed {
				s.txCond.Wait()
			}
		}
		if s.txClosed && len(s.txBuffer) == 0 {
			finalOffset := s.txOffset
			s.txAccess.Unlock()
			// The half-close notification must be ordered after every queued block:
			// it is sent from the writer goroutine only once the TX buffer is drained.
			_ = s.control.Send(MsgHalfClose, EncodeHalfClose(finalOffset))
			return
		}
		if len(s.txBuffer) < s.config.BlockSize {
			s.txAccess.Unlock()
			select {
			case <-s.closed:
				return
			case <-time.After(s.config.FlushInterval):
			}
			s.txAccess.Lock()
		}
		chunkSize := len(s.txBuffer)
		if chunkSize > s.config.BlockSize {
			chunkSize = s.config.BlockSize
		}
		chunk := make([]byte, chunkSize)
		copy(chunk, s.txBuffer[:chunkSize])
		s.txBuffer = s.txBuffer[chunkSize:]
		if len(s.txBuffer) == 0 {
			s.txBuffer = nil
		}
		streamOffset := s.txOffset
		s.txOffset += uint64(chunkSize)
		blockSeq := s.txSeq
		s.txSeq++
		s.txCond.Broadcast()
		s.txAccess.Unlock()
		if err := s.sendBlock(blockSeq, streamOffset, chunk); err != nil {
			s.setReadError(err)
			s.Close()
			return
		}
	}
}

// sendBlock encodes one block payload and hands it to the active carrier.
func (s *Session) sendBlock(blockSeq uint32, streamOffset uint64, data []byte) error {
	payload := make([]byte, blockHeaderSize+len(data))
	binary.BigEndian.PutUint64(payload[0:8], streamOffset)
	binary.BigEndian.PutUint32(payload[8:12], uint32(len(data)))
	payload[12] = 0
	copy(payload[blockHeaderSize:], data)
	if udp := s.currentUDP(); udp != nil && udp.active() {
		if err := udp.sendBlockPayload(blockSeq, payload); err == nil {
			return nil
		}
		// UDP send failure: fall back to the reliable TCP lanes.
		udp.markDegraded()
	}
	return s.sendTCPPayload(blockSeq, payload)
}

// sendTCPPayload writes one block frame onto a TCP data lane.
func (s *Session) sendTCPPayload(blockSeq uint32, payload []byte) error {
	frame := make([]byte, tcpFrameHeaderSize+len(payload))
	binary.BigEndian.PutUint32(frame[0:4], blockSeq)
	frame[4] = 0
	binary.BigEndian.PutUint32(frame[5:9], uint32(len(payload)))
	copy(frame[tcpFrameHeaderSize:], payload)

	s.lanesAccess.Lock()
	for len(s.lanes) == 0 {
		s.lanesAccess.Unlock()
		select {
		case <-s.closed:
			return io.ErrClosedPipe
		case <-time.After(10 * time.Millisecond):
		}
		s.lanesAccess.Lock()
	}
	lane := s.lanes[int(s.laneIndex)%len(s.lanes)]
	s.laneIndex++
	s.lanesAccess.Unlock()
	_, err := lane.Write(frame)
	return err
}

// Write implements net.Conn.
func (s *Session) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	s.txAccess.Lock()
	for len(s.txBuffer) >= s.config.MaxTxBuffer && !s.txClosed {
		if !s.txDeadline.IsZero() && !time.Now().Before(s.txDeadline) {
			s.txAccess.Unlock()
			return 0, os.ErrDeadlineExceeded
		}
		s.txCond.Wait()
	}
	if s.txClosed {
		s.txAccess.Unlock()
		return 0, io.ErrClosedPipe
	}
	if !s.txDeadline.IsZero() && !time.Now().Before(s.txDeadline) {
		s.txAccess.Unlock()
		return 0, os.ErrDeadlineExceeded
	}
	s.touch()
	s.txBuffer = append(s.txBuffer, p...)
	s.txCond.Broadcast()
	s.txAccess.Unlock()
	return len(p), nil
}

// CloseWrite half-closes the sending direction of the session.
func (s *Session) CloseWrite() error {
	s.txAccess.Lock()
	if s.txClosed {
		s.txAccess.Unlock()
		return nil
	}
	s.txClosed = true
	s.txCond.Broadcast()
	s.txAccess.Unlock()
	return nil
}

// acceptUDPPeer applies the configured UDP peer binding policy for a new session probe.
func (s *Session) acceptUDPPeer(source *net.UDPAddr) bool {
	if s.config.UDPPeerBinding != "control_ip" {
		return true
	}
	controlAddress := M.SocksaddrFromNet(s.controlConn.RemoteAddr()).Addr
	if !controlAddress.IsValid() {
		return false
	}
	return controlAddress.Unmap() == M.SocksaddrFromNetIP(source.AddrPort()).Addr.Unmap()
}

// Close closes the session and all carriers.
func (s *Session) Close() error {
	s.closeOnce.Do(func() {
		close(s.closed)
		s.txAccess.Lock()
		s.txClosed = true
		s.txCond.Broadcast()
		s.txAccess.Unlock()
		s.rxAccess.Lock()
		s.rxClosed = true
		s.rxCond.Broadcast()
		s.rxAccess.Unlock()
		s.lanesAccess.Lock()
		lanes := s.lanes
		s.lanes = nil
		s.lanesCond.Broadcast()
		s.lanesAccess.Unlock()
		s.udpAccess.Lock()
		udp := s.udp
		s.udpAccess.Unlock()
		if udp != nil {
			udp.close()
		}
		for _, lane := range lanes {
			_ = lane.Close()
		}
		_ = s.control.Close()
		if s.onClose != nil {
			s.onClose()
		}
	})
	return nil
}

// SetDeadline implements net.Conn.
func (s *Session) SetDeadline(deadline time.Time) error {
	_ = s.SetReadDeadline(deadline)
	return s.SetWriteDeadline(deadline)
}

// SetReadDeadline implements net.Conn.
func (s *Session) SetReadDeadline(deadline time.Time) error {
	s.rxAccess.Lock()
	s.rxDeadline = deadline
	if s.rxTimer != nil {
		s.rxTimer.Stop()
		s.rxTimer = nil
	}
	if !deadline.IsZero() {
		s.rxTimer = time.AfterFunc(time.Until(deadline), func() {
			s.rxAccess.Lock()
			s.rxCond.Broadcast()
			s.rxAccess.Unlock()
		})
	}
	s.rxCond.Broadcast()
	s.rxAccess.Unlock()
	return nil
}

// SetWriteDeadline implements net.Conn.
func (s *Session) SetWriteDeadline(deadline time.Time) error {
	s.txAccess.Lock()
	s.txDeadline = deadline
	if s.txTimer != nil {
		s.txTimer.Stop()
		s.txTimer = nil
	}
	if !deadline.IsZero() {
		s.txTimer = time.AfterFunc(time.Until(deadline), func() {
			s.txAccess.Lock()
			s.txCond.Broadcast()
			s.txAccess.Unlock()
		})
	}
	s.txCond.Broadcast()
	s.txAccess.Unlock()
	return nil
}

// LocalAddr implements net.Conn.
func (s *Session) LocalAddr() net.Addr {
	return s.controlConn.LocalAddr()
}

// RemoteAddr implements net.Conn.
func (s *Session) RemoteAddr() net.Addr {
	return s.controlConn.RemoteAddr()
}

// DialConfig configures the client side of an openfir/2 session.
type DialConfig struct {
	ControlConn net.Conn
	ControlEKM  []byte
	UserKey     [32]byte
	UserName    string
	TCPLanes    int
	SessionConfig
	DialLane  func(ctx context.Context) (conn net.Conn, laneEKM []byte, err error)
	EnableUDP bool
	DialUDP   func(ctx context.Context, remote M.Socksaddr) (net.Conn, error)
}

// Dial establishes a client session over an already handshaked TLS control connection.
func Dial(ctx context.Context, config DialConfig) (*Session, error) {
	if config.UserName == "" {
		config.UserName = "default"
	}
	if len(config.UserName) > MaxUserNameLength {
		return nil, errors.New("openfir: user name too long")
	}
	if config.TCPLanes <= 0 {
		config.TCPLanes = 1
	}

	privateKey, publicKey, err := GenerateX25519()
	if err != nil {
		return nil, err
	}
	nonce, err := randomNonce()
	if err != nil {
		return nil, err
	}
	clientFlags := CapabilityTCPLanes
	if config.EnableUDP {
		clientFlags |= CapabilityUDP
	}
	clientHello := &ClientHello{
		Version:  ProtocolVersion,
		Flags:    clientFlags,
		UserName: config.UserName,
		Nonce:    nonce,
	}
	copy(clientHello.X25519[:], publicKey)
	clientHello.Proof = computeClientProof(config.ControlEKM, config.UserKey, config.UserName, nonce[:])

	_ = config.ControlConn.SetDeadline(time.Now().Add(handshakeTimeout))
	if _, err = config.ControlConn.Write(clientHello.Marshal()); err != nil {
		return nil, err
	}
	serverHello, err := ReadServerHello(config.ControlConn)
	if err != nil {
		return nil, err
	}
	if serverHello.Version != ProtocolVersion {
		return nil, &ServerError{Status: StatusVersionUnsupported}
	}
	if serverHello.Flags&CapabilityTCPLanes == 0 {
		return nil, errors.New("openfir: server does not support TCP lanes")
	}
	expectedProof := computeServerProof(config.ControlEKM, config.UserKey, serverHello.SessionID, serverHello.Nonce[:])
	if !VerifyAuthProof(expectedProof[:], serverHello.Proof[:]) {
		return nil, &ServerError{Status: StatusAuthFailed}
	}
	_ = config.ControlConn.SetDeadline(time.Time{})

	keys, err := DeriveSessionKeys(config.UserKey, privateKey, serverHello.X25519[:], serverHello.SessionID)
	if err != nil {
		return nil, err
	}
	session := newSession(config.ControlConn, serverHello.SessionID, keys, true, config.SessionConfig)
	if cipher, cipherErr := NewSessionCipher(keys, serverHello.SessionID, true); cipherErr == nil {
		session.cipher = cipher
	}
	session.startControlReader()

	for i := 0; i < config.TCPLanes; i++ {
		if config.DialLane == nil {
			break
		}
		laneConn, laneEKM, dialErr := config.DialLane(ctx)
		if dialErr != nil {
			continue
		}
		laneNonce, nonceErr := randomNonce()
		if nonceErr != nil {
			_ = laneConn.Close()
			continue
		}
		attach := &LaneAttach{
			SessionID: serverHello.SessionID,
			Nonce:     laneNonce,
			Proof:     computeLaneProof(laneEKM, keys.DataLaneKey, serverHello.SessionID, laneNonce[:]),
		}
		_ = laneConn.SetDeadline(time.Now().Add(handshakeTimeout))
		if _, writeErr := laneConn.Write(attach.Marshal()); writeErr != nil {
			_ = laneConn.Close()
			continue
		}
		var status [1]byte
		if _, readErr := io.ReadFull(laneConn, status[:]); readErr != nil || status[0] != StatusOK {
			_ = laneConn.Close()
			continue
		}
		_ = laneConn.SetDeadline(time.Time{})
		session.attachLane(laneConn)
	}
	session.lanesAccess.Lock()
	laneCount := len(session.lanes)
	session.lanesAccess.Unlock()
	if laneCount == 0 {
		_ = session.Close()
		return nil, errors.New("openfir: failed to establish any TCP data lane")
	}
	if serverHello.Flags&CapabilityUDP != 0 && serverHello.UDPPort != 0 && config.EnableUDP && config.DialUDP != nil {
		if udpErr := session.establishClientUDP(ctx, serverHello.UDPPort, config.DialUDP); udpErr != nil {
			// UDP is an optimisation: keep the TCP carriers on failure.
			_ = udpErr
		}
	}
	return session, nil
}

func (c SessionConfig) logDebug(args ...any) {
	if c.Logger != nil {
		c.Logger.Debug(append([]any{"openfir: "}, args...)...)
	}
}

func (c SessionConfig) logWarn(args ...any) {
	if c.Logger != nil {
		c.Logger.Warn(append([]any{"openfir: "}, args...)...)
	}
}

func (c SessionConfig) logInfo(args ...any) {
	if c.Logger != nil {
		c.Logger.Info(append([]any{"openfir: "}, args...)...)
	}
}

// ServerConfig configures the server side of openfir/2 sessions.
type ServerConfig struct {
	Users map[string][32]byte
	SessionConfig
	UDPPort     uint16
	IdleTimeout time.Duration
}

// Server accepts openfir/2 sessions and attaches incoming TCP data lanes.
type Server struct {
	config   ServerConfig
	access   sync.Mutex
	sessions map[uint32]*Session

	udpAccess sync.Mutex
	udpConn   *net.UDPConn
	udpClosed bool

	stop      chan struct{}
	closeOnce sync.Once
}

// NewServer creates a session server.
func NewServer(config ServerConfig) *Server {
	server := &Server{
		config:   config,
		sessions: make(map[uint32]*Session),
		stop:     make(chan struct{}),
	}
	if config.IdleTimeout > 0 {
		go server.idleLoop()
	}
	return server
}

func (s *Server) idleLoop() {
	interval := s.config.IdleTimeout / 4
	if interval < time.Second {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
			s.access.Lock()
			sessions := make([]*Session, 0, len(s.sessions))
			for _, session := range s.sessions {
				sessions = append(sessions, session)
			}
			s.access.Unlock()
			for _, session := range sessions {
				if session.idleDuration() > s.config.IdleTimeout {
					s.config.logInfo("closing idle session ", session.sessionID)
					_ = session.Close()
				}
			}
		}
	}
}

func (s *Server) removeSession(sessionID uint32) {
	s.access.Lock()
	delete(s.sessions, sessionID)
	s.access.Unlock()
}

func (s *Server) newSessionID() (uint32, error) {
	for i := 0; i < 16; i++ {
		var buffer [4]byte
		if _, err := io.ReadFull(rand.Reader, buffer[:]); err != nil {
			return 0, err
		}
		sessionID := binary.BigEndian.Uint32(buffer[:])
		if sessionID == 0 {
			continue
		}
		s.access.Lock()
		_, loaded := s.sessions[sessionID]
		if !loaded {
			s.access.Unlock()
			return sessionID, nil
		}
		s.access.Unlock()
	}
	return 0, errors.New("openfir: failed to allocate a session ID")
}

// Accept performs the server handshake on a TLS control connection.
func (s *Server) Accept(ctx context.Context, controlConn net.Conn, controlEKM []byte) (*Session, error) {
	_ = controlConn.SetDeadline(time.Now().Add(handshakeTimeout))
	clientHello, err := ReadClientHello(controlConn)
	if err != nil {
		var serverError *ServerError
		if errors.As(err, &serverError) {
			_, _ = controlConn.Write(ServerHelloFailure(serverError.Status, "openfir/2 required"))
		}
		_ = controlConn.Close()
		return nil, err
	}
	userKey, loaded := s.config.Users[clientHello.UserName]
	if !loaded {
		_, _ = controlConn.Write(ServerHelloFailure(StatusAuthFailed, ""))
		_ = controlConn.Close()
		return nil, &ServerError{Status: StatusAuthFailed}
	}
	expectedProof := computeClientProof(controlEKM, userKey, clientHello.UserName, clientHello.Nonce[:])
	if !VerifyAuthProof(expectedProof[:], clientHello.Proof[:]) {
		_, _ = controlConn.Write(ServerHelloFailure(StatusAuthFailed, ""))
		_ = controlConn.Close()
		return nil, &ServerError{Status: StatusAuthFailed}
	}

	privateKey, publicKey, err := GenerateX25519()
	if err != nil {
		_ = controlConn.Close()
		return nil, err
	}
	sessionID, err := s.newSessionID()
	if err != nil {
		_ = controlConn.Close()
		return nil, err
	}
	nonce, err := randomNonce()
	if err != nil {
		_ = controlConn.Close()
		return nil, err
	}
	serverCaps := clientHello.Flags & CapabilityTCPLanes
	udpPort := uint16(0)
	if clientHello.Flags&CapabilityUDP != 0 && s.config.UDPPort != 0 {
		serverCaps |= CapabilityUDP
		udpPort = s.config.UDPPort
	}
	serverHello := &ServerHello{
		Version:   ProtocolVersion,
		Flags:     serverCaps,
		SessionID: sessionID,
		UDPPort:   udpPort,
		Nonce:     nonce,
	}
	copy(serverHello.X25519[:], publicKey)
	serverHello.Proof = computeServerProof(controlEKM, userKey, sessionID, nonce[:])

	keys, err := DeriveSessionKeys(userKey, privateKey, clientHello.X25519[:], sessionID)
	if err != nil {
		_ = controlConn.Close()
		return nil, err
	}
	session := newSession(controlConn, sessionID, keys, false, s.config.SessionConfig)
	if cipher, cipherErr := NewSessionCipher(keys, sessionID, false); cipherErr == nil {
		session.cipher = cipher
	}
	session.SetOnClose(func() {
		s.removeSession(sessionID)
	})
	// Register the session before the ServerHello is sent so that data lanes the
	// client opens immediately afterwards can always be resolved.
	s.access.Lock()
	s.sessions[sessionID] = session
	s.access.Unlock()

	if _, err = controlConn.Write(ServerHelloResponse(serverHello)); err != nil {
		_ = session.Close()
		return nil, err
	}
	_ = controlConn.SetDeadline(time.Time{})
	session.startControlReader()
	return session, nil
}

// LookupSession returns a live session by ID.
func (s *Server) LookupSession(sessionID uint32) (*Session, bool) {
	s.access.Lock()
	defer s.access.Unlock()
	session, loaded := s.sessions[sessionID]
	return session, loaded
}

// HandleLane verifies and attaches an incoming TCP data lane.
func (s *Server) HandleLane(conn net.Conn, laneEKM []byte, attach *LaneAttach) error {
	session, loaded := s.LookupSession(attach.SessionID)
	if !loaded {
		_ = conn.Close()
		return ErrInvalidSession
	}
	expectedProof := computeLaneProof(laneEKM, session.keys.DataLaneKey, attach.SessionID, attach.Nonce[:])
	if !VerifyAuthProof(expectedProof[:], attach.Proof[:]) {
		_ = conn.Close()
		return &ServerError{Status: StatusAuthFailed}
	}
	if _, err := conn.Write([]byte{StatusOK}); err != nil {
		_ = conn.Close()
		return err
	}
	session.attachLane(conn)
	return nil
}

// RunUDP attaches the server UDP carrier socket and starts its read loop.
// The socket must be bound before any session can negotiate the UDP carrier.
func (s *Server) RunUDP(conn *net.UDPConn, port uint16) {
	s.udpAccess.Lock()
	s.udpConn = conn
	s.udpAccess.Unlock()
	s.access.Lock()
	s.config.UDPPort = port
	s.access.Unlock()
	go s.udpReadLoop(conn)
}

func (s *Server) udpReadLoop(conn *net.UDPConn) {
	buffer := make([]byte, 65536)
	for {
		n, addr, err := conn.ReadFromUDPAddrPort(buffer)
		if err != nil {
			s.udpAccess.Lock()
			closed := s.udpClosed
			s.udpAccess.Unlock()
			if closed || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		_, sessionID, _, ok := PeekUDPHeader(buffer[:n])
		if !ok {
			continue
		}
		session, loaded := s.LookupSession(sessionID)
		if !loaded {
			continue
		}
		session.handleUDPDatagram(buffer[:n], net.UDPAddrFromAddrPort(addr), conn)
	}
}

// UDPPort reports the negotiated UDP carrier port (0 when unavailable).
func (s *Server) UDPPort() uint16 {
	s.access.Lock()
	defer s.access.Unlock()
	return s.config.UDPPort
}

// Close closes all sessions managed by the server.
func (s *Server) Close() error {
	s.closeOnce.Do(func() {
		close(s.stop)
	})
	s.udpAccess.Lock()
	s.udpClosed = true
	if s.udpConn != nil {
		_ = s.udpConn.Close()
	}
	s.udpAccess.Unlock()
	s.access.Lock()
	sessions := s.sessions
	s.sessions = make(map[uint32]*Session)
	s.access.Unlock()
	for _, session := range sessions {
		_ = session.Close()
	}
	return nil
}

// SPDX-License-Identifier: Apache-2.0
// Ported to sing-box (GPLv3) from OpenFIR v2.0.0 (github.com/openfir/openfir), Apache-2.0.
// OpenFIR wire protocol profile "openfir/2" - UDP carrier with FEC and congestion control.

package openfir

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	M "github.com/sagernet/sing/common/metadata"

	"github.com/sagernet/sing-box/transport/openfir/cc"
	"github.com/sagernet/sing-box/transport/openfir/fec"
)

const (
	udpFlagProbe    byte = 0x01
	udpFlagProbeAck byte = 0x02
	udpFlagData     byte = 0x03
	udpFlagParity   byte = 0x04

	udpSliceHeaderSize = 17
	udpFECHeaderSize   = 7
	udpMaxSlicePayload = 1200
	udpMaxDatagramSize = 2048

	udpProbeAttempts = 3
	udpProbeTimeout  = 60 * time.Millisecond

	udpAckInterval      = 5 * time.Millisecond
	udpNackGrace        = 6 * time.Millisecond
	udpNackInterval     = 25 * time.Millisecond
	udpFeedbackInterval = 20 * time.Millisecond
	udpTickInterval     = 5 * time.Millisecond

	udpMaxInflightBlocks = 192
	udpFECGroupsPerBlock = 16
)

var (
	errUDPInactive = errors.New("openfir: udp carrier is not active")
	errUDPClosed   = errors.New("openfir: udp carrier is closed")
)

// carrierConn is the datagram socket abstraction used by the UDP carrier. The server owns a
// shared UDP socket (one per inbound) and demultiplexes by session ID, while the client uses a
// connected UDP socket created through the sing-box dialer so dialer options are honoured.
type carrierConn interface {
	readPacket(buffer []byte) (int, net.Addr, error)
	writePacket(buffer []byte, remote net.Addr) (int, error)
	SetReadDeadline(deadline time.Time) error
	Close() error
}

type serverCarrierConn struct {
	conn *net.UDPConn
}

func (c serverCarrierConn) readPacket(buffer []byte) (int, net.Addr, error) {
	n, address, err := c.conn.ReadFrom(buffer)
	return n, address, err
}

func (c serverCarrierConn) writePacket(buffer []byte, remote net.Addr) (int, error) {
	return c.conn.WriteTo(buffer, remote)
}

func (c serverCarrierConn) SetReadDeadline(deadline time.Time) error {
	return c.conn.SetReadDeadline(deadline)
}

func (c serverCarrierConn) Close() error {
	return c.conn.Close()
}

type clientCarrierConn struct {
	conn   net.Conn
	remote net.Addr
}

func (c clientCarrierConn) readPacket(buffer []byte) (int, net.Addr, error) {
	n, err := c.conn.Read(buffer)
	return n, c.remote, err
}

func (c clientCarrierConn) writePacket(buffer []byte, remote net.Addr) (int, error) {
	return c.conn.Write(buffer)
}

func (c clientCarrierConn) SetReadDeadline(deadline time.Time) error {
	return c.conn.SetReadDeadline(deadline)
}

func (c clientCarrierConn) Close() error {
	return c.conn.Close()
}

type txBlock struct {
	seq     uint32
	payload []byte
	sentAt  time.Time
	wire    int
	retried int
	tcpDone bool
}

type rxBlock struct {
	seq         uint32
	totalSlices uint16
	slices      [][]byte
	received    uint16
	firstAt     time.Time
	lastNack    time.Time
}

type udpState struct {
	session  *Session
	cipher   *SessionCipher
	conn     carrierConn
	remote   net.Addr
	isClient bool
	ownsConn bool

	controller *cc.Controller
	parity     *fec.AdaptiveController
	decoder    *fec.Decoder
	owd        *cc.NormalizedOWDTracker

	reachable atomic.Bool
	degraded  atomic.Bool

	access       sync.Mutex
	txBlocks     map[uint32]*txBlock
	nextSeq      uint32
	lastAckSent  time.Time
	lastNackSent time.Time

	rxAccess    sync.Mutex
	rxBlocks    map[uint32]*rxBlock
	completed   []uint32
	lossEwma    float64
	nackCount   uint64
	ackedBlocks uint64

	wireReceived atomic.Uint64
	fecRecovered atomic.Uint32

	feedbackAccess   sync.Mutex
	lastFeedbackWire uint64
	lastFeedbackAt   time.Time

	closeOnce sync.Once
	stopped   chan struct{}
}

func newUDPState(session *Session, cipher *SessionCipher, conn carrierConn, remote net.Addr, isClient bool) *udpState {
	config := session.config
	state := &udpState{
		session:    session,
		cipher:     cipher,
		conn:       conn,
		remote:     remote,
		isClient:   isClient,
		ownsConn:   isClient,
		controller: cc.NewController(config.PacingInitialMBps, 0.5, config.PacingMaxMBps),
		parity:     fec.NewAdaptiveController(config.FECDataShards, config.FECMaxParity),
		decoder:    fec.NewDecoder(512),
		owd:        cc.NewNormalizedOWDTracker(),
		txBlocks:   make(map[uint32]*txBlock),
		rxBlocks:   make(map[uint32]*rxBlock),
		stopped:    make(chan struct{}),
	}
	state.lastFeedbackAt = time.Now()
	return state
}

func (u *udpState) active() bool {
	return u.reachable.Load() && !u.degraded.Load()
}

// markDegraded permanently fails over to the reliable TCP lanes and re-sends every
// still-unacknowledged block over TCP, so a UDP blackhole cannot stall the stream.
func (u *udpState) markDegraded() {
	if u.degraded.Swap(true) {
		return
	}
	u.session.config.logWarn("udp carrier degraded, switching to tcp carriers")
	u.access.Lock()
	pending := make([]*txBlock, 0, len(u.txBlocks))
	for _, block := range u.txBlocks {
		pending = append(pending, block)
	}
	u.txBlocks = make(map[uint32]*txBlock)
	u.access.Unlock()
	for _, block := range pending {
		_ = u.session.sendTCPPayload(block.seq, block.payload)
	}
}

func (u *udpState) start() {
	if u.isClient {
		go u.readLoop()
	}
	go u.tickLoop()
	go u.feedbackLoop()
}

func (u *udpState) close() {
	u.closeOnce.Do(func() {
		close(u.stopped)
		// The server shares one UDP socket across all sessions; only the client owns its socket.
		if u.ownsConn {
			_ = u.conn.Close()
		}
	})
}

func (u *udpState) readLoop() {
	buffer := make([]byte, 65536)
	for {
		n, _, err := u.conn.readPacket(buffer)
		if err != nil {
			select {
			case <-u.stopped:
				return
			default:
			}
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		u.handleWire(buffer[:n])
	}
}

func (u *udpState) handleWire(wire []byte) {
	u.wireReceived.Add(uint64(len(wire)))
	flags, _, payload, err := u.cipher.Open(nil, wire)
	if err != nil {
		return
	}
	u.handlePayload(flags, payload)
}

func (u *udpState) handlePayload(flags byte, payload []byte) {
	switch flags {
	case udpFlagProbe:
		if !u.isClient {
			ack, _ := u.cipher.Seal(nil, udpFlagProbeAck, payload)
			_, _ = u.conn.writePacket(ack, u.remote)
		}
	case udpFlagProbeAck:
		// handled synchronously during probe
	case udpFlagData:
		sliceFrame, _, recovered, err := u.decoder.PushData(payload)
		if err != nil {
			return
		}
		if sliceFrame != nil {
			u.addSliceFrame(sliceFrame)
		}
		for _, frame := range recovered {
			u.fecRecovered.Add(1)
			u.addSliceFrame(frame)
		}
	case udpFlagParity:
		recovered, err := u.decoder.PushParity(payload)
		if err != nil {
			return
		}
		for _, frame := range recovered {
			u.fecRecovered.Add(1)
			u.addSliceFrame(frame)
		}
	}
}

func (u *udpState) addSliceFrame(frame []byte) {
	seq, _, sliceIdx, totalSlices, sendNano, data, ok := decodeUDPSlice(frame)
	if !ok {
		return
	}
	u.owd.Observe(sendNano, time.Now().UnixNano())
	u.rxAccess.Lock()
	block := u.rxBlocks[seq]
	if block == nil {
		block = &rxBlock{
			seq:         seq,
			totalSlices: totalSlices,
			slices:      make([][]byte, totalSlices),
			firstAt:     time.Now(),
		}
		u.rxBlocks[seq] = block
	}
	var complete bool
	if sliceIdx < block.totalSlices && block.slices[sliceIdx] == nil {
		block.slices[sliceIdx] = append([]byte(nil), data...)
		block.received++
	}
	if block.received == block.totalSlices {
		complete = true
		delete(u.rxBlocks, seq)
		u.completed = append(u.completed, seq)
		u.ackedBlocks++
	}
	u.rxAccess.Unlock()
	if complete {
		u.deliverBlock(block)
	}
}

func (u *udpState) deliverBlock(block *rxBlock) {
	payloadLength := 0
	for _, slice := range block.slices {
		payloadLength += len(slice)
	}
	payload := make([]byte, 0, payloadLength)
	for _, slice := range block.slices {
		payload = append(payload, slice...)
	}
	if len(payload) < blockHeaderSize {
		return
	}
	streamOffset := binary.BigEndian.Uint64(payload[0:8])
	dataLength := binary.BigEndian.Uint32(payload[8:12])
	if int(dataLength)+blockHeaderSize != len(payload) {
		return
	}
	u.session.onBlock(streamOffset, payload[blockHeaderSize:])
}

// establishClientUDP performs the UDP reachability probe and starts the client carrier.
func (s *Session) establishClientUDP(ctx context.Context, udpPort uint16, dialUDP func(ctx context.Context, remote M.Socksaddr) (net.Conn, error)) error {
	if s.cipher == nil {
		return ErrInvalidSession
	}
	remoteAddress := M.SocksaddrFromNet(s.controlConn.RemoteAddr())
	destination := M.SocksaddrFrom(remoteAddress.Addr, udpPort)
	udpConn, err := dialUDP(ctx, destination)
	if err != nil {
		return err
	}
	udpRemote := destination.UDPAddr()
	state := newUDPState(s, s.cipher, clientCarrierConn{conn: udpConn, remote: udpRemote}, udpRemote, true)
	if err = state.probe(); err != nil {
		_ = udpConn.Close()
		s.config.logDebug("udp probe failed, using tcp carriers only: ", err)
		return err
	}
	s.setUDP(state)
	state.start()
	s.config.logDebug("udp carrier established, initial rtt ", state.controller.SRTT().String())
	return nil
}

// handleUDPDatagram feeds one server-received datagram into the session carrier.
func (s *Session) handleUDPDatagram(wire []byte, source *net.UDPAddr, serverConn *net.UDPConn) {
	s.udpAccess.Lock()
	state := s.udp
	cipher := s.cipher
	s.udpAccess.Unlock()
	if cipher == nil {
		return
	}
	flags, _, payload, err := cipher.Open(nil, wire)
	if err != nil {
		return
	}
	if state == nil {
		if flags != udpFlagProbe {
			return
		}
		if !s.acceptUDPPeer(source) {
			s.config.logDebug("udp probe rejected by peer binding policy: ", source.String())
			return
		}
		state = newUDPState(s, cipher, serverCarrierConn{conn: serverConn}, source, false)
		state.reachable.Store(true)
		s.setUDP(state)
		state.start()
		s.config.logDebug("udp carrier peer bound: ", source.String())
		ack, _ := cipher.Seal(nil, udpFlagProbeAck, payload)
		_, _ = serverConn.WriteToUDPAddrPort(ack, source.AddrPort())
		return
	}
	if !state.peerMatches(source) {
		s.config.logDebug("udp peer mismatch for session ", s.sessionID, ": ", source.String())
		return
	}
	state.wireReceived.Add(uint64(len(wire)))
	state.handlePayload(flags, payload)
}

func (s *Session) setUDP(state *udpState) {
	s.udpAccess.Lock()
	s.udp = state
	s.udpAccess.Unlock()
}

func (s *Session) currentUDP() *udpState {
	s.udpAccess.Lock()
	defer s.udpAccess.Unlock()
	return s.udp
}

func (u *udpState) peerMatches(source net.Addr) bool {
	if u.remote == nil || source == nil {
		return false
	}
	return u.remote.String() == source.String()
}

func (u *udpState) probe() error {
	var token [8]byte
	if _, err := io.ReadFull(rand.Reader, token[:]); err != nil {
		return err
	}
	buffer := make([]byte, udpMaxDatagramSize)
	for attempt := 0; attempt < udpProbeAttempts; attempt++ {
		wire, _ := u.cipher.Seal(nil, udpFlagProbe, token[:])
		_ = u.conn.SetReadDeadline(time.Now().Add(udpProbeTimeout))
		if _, err := u.conn.writePacket(wire, u.remote); err != nil {
			u.session.config.logDebug("udp probe attempt write failed: ", err)
			continue
		}
		started := time.Now()
		n, _, err := u.conn.readPacket(buffer)
		if err != nil {
			u.session.config.logDebug("udp probe attempt read failed: ", err)
			continue
		}
		_ = u.conn.SetReadDeadline(time.Time{})
		flags, _, payload, err := u.cipher.Open(nil, buffer[:n])
		if err != nil {
			u.session.config.logDebug("udp probe attempt decrypt failed: ", err)
			continue
		}
		u.session.config.logDebug("udp probe response flags=", flags)
		if flags == udpFlagProbeAck && bytes.Equal(payload, token[:]) {
			u.reachable.Store(true)
			u.controller.ObserveRTT(time.Since(started))
			return nil
		}
	}
	_ = u.conn.SetReadDeadline(time.Time{})
	return errors.New("openfir: udp probe failed")
}

func (u *udpState) sendBlockPayload(blockSeq uint32, payload []byte) error {
	if !u.active() {
		return errUDPInactive
	}
	if len(payload) > udpMaxSlicePayload*255 {
		return errors.New("openfir: block too large for udp carrier")
	}
	u.access.Lock()
	u.txBlocks[blockSeq] = &txBlock{seq: blockSeq, payload: payload, sentAt: time.Now()}
	inflight := len(u.txBlocks)
	u.access.Unlock()
	for inflight >= udpMaxInflightBlocks || u.controller.Inflight() > u.controller.InflightLimit() {
		if !u.active() {
			u.dropBlock(blockSeq)
			return errUDPInactive
		}
		select {
		case <-u.stopped:
			u.dropBlock(blockSeq)
			return errUDPClosed
		case <-time.After(time.Millisecond):
		}
		u.access.Lock()
		inflight = len(u.txBlocks)
		u.access.Unlock()
	}
	if !u.active() {
		u.dropBlock(blockSeq)
		return errUDPInactive
	}
	return u.transmitBlock(blockSeq, payload)
}

func (u *udpState) transmitBlock(blockSeq uint32, payload []byte) error {
	mtu := u.session.config.UDPMTU
	if mtu <= 0 || mtu > udpMaxSlicePayload {
		mtu = udpMaxSlicePayload
	}
	sliceCount := (len(payload) + mtu - 1) / mtu
	if sliceCount == 0 || sliceCount > int(^uint16(0)) {
		return errors.New("openfir: invalid block size")
	}
	sendNano := time.Now().UnixNano()
	frames := make([][]byte, sliceCount)
	for index := 0; index < sliceCount; index++ {
		start := index * mtu
		end := start + mtu
		if end > len(payload) {
			end = len(payload)
		}
		frames[index] = encodeUDPSlice(blockSeq, 0, uint16(index), uint16(sliceCount), sendNano, payload[start:end])
	}

	dataShards := u.session.config.FECDataShards
	if dataShards <= 0 {
		dataShards = 16
	}
	wireTotal := 0
	for groupIndex := 0; groupIndex*dataShards < len(frames); groupIndex++ {
		groupStart := groupIndex * dataShards
		groupEnd := groupStart + dataShards
		if groupEnd > len(frames) {
			groupEnd = len(frames)
		}
		groupFrames := frames[groupStart:groupEnd]
		groupID := blockSeq*udpFECGroupsPerBlock + uint32(groupIndex)
		parityCount := 0
		if u.session.config.FECEnabled && len(groupFrames) >= 4 {
			parityCount = u.parity.ActiveParity()
		}
		parityFrames, err := fec.EncodeGroup(groupID, groupFrames, parityCount)
		if err != nil {
			return err
		}
		for index, frame := range groupFrames {
			wrapped := fec.WrapDataShard(groupID, len(groupFrames), parityCount, index, frame)
			sent, sendErr := u.sendDatagram(udpFlagData, wrapped)
			if sendErr != nil {
				return sendErr
			}
			wireTotal += sent
		}
		for index, frame := range parityFrames {
			_ = index
			sent, sendErr := u.sendDatagram(udpFlagParity, frame)
			if sendErr != nil {
				return sendErr
			}
			wireTotal += sent
		}
	}
	u.access.Lock()
	if block := u.txBlocks[blockSeq]; block != nil {
		block.wire = wireTotal
		block.sentAt = time.Now()
	}
	u.access.Unlock()
	u.controller.OnPacketSent(wireTotal)
	return nil
}

func (u *udpState) sendDatagram(flags byte, payload []byte) (int, error) {
	u.controller.WaitPace(len(payload))
	wire, _ := u.cipher.Seal(nil, flags, payload)
	if _, err := u.conn.writePacket(wire, u.remote); err != nil {
		return 0, err
	}
	return len(wire), nil
}

func (u *udpState) dropBlock(blockSeq uint32) {
	u.access.Lock()
	delete(u.txBlocks, blockSeq)
	u.access.Unlock()
}

func (u *udpState) retransmit(blockSeq uint32) {
	u.access.Lock()
	block := u.txBlocks[blockSeq]
	u.access.Unlock()
	if block == nil {
		return
	}
	block.retried++
	_ = u.transmitBlock(blockSeq, block.payload)
}

func (u *udpState) handleAck(body []byte) {
	ranges, err := decodeBlockRanges(body)
	if err != nil {
		return
	}
	now := time.Now()
	for _, blockRange := range ranges {
		for offset := uint32(0); offset < uint32(blockRange.Count); offset++ {
			blockSeq := blockRange.Start + offset
			u.access.Lock()
			block := u.txBlocks[blockSeq]
			if block != nil {
				delete(u.txBlocks, blockSeq)
				u.lastAckSent = now
				wire := block.wire
				u.access.Unlock()
				u.controller.OnBytesAckedOrLost(wire)
				continue
			}
			u.access.Unlock()
		}
	}
}

func (u *udpState) handleNack(body []byte) {
	ranges, err := decodeBlockRanges(body)
	if err != nil {
		return
	}
	cooldown := u.controller.RetransmitCooldown()
	now := time.Now()
	retransmitted := 0
	for _, blockRange := range ranges {
		for offset := uint32(0); offset < uint32(blockRange.Count); offset++ {
			blockSeq := blockRange.Start + offset
			u.access.Lock()
			block := u.txBlocks[blockSeq]
			if block == nil || now.Sub(block.sentAt) < cooldown {
				u.access.Unlock()
				continue
			}
			u.access.Unlock()
			u.retransmit(blockSeq)
			retransmitted++
		}
	}
	if retransmitted > 0 {
		u.rxAccess.Lock()
		u.nackCount += uint64(retransmitted)
		total := u.nackCount + u.ackedBlocks
		if total > 0 {
			u.lossEwma = u.lossEwma*0.8 + (float64(u.nackCount)/float64(total))*0.2
		}
		loss := u.lossEwma
		u.rxAccess.Unlock()
		u.parity.ObserveLoss(loss)
	}
}

func (u *udpState) handleFeedback(body []byte) {
	feedback, err := DecodeFeedback(body)
	if err != nil {
		return
	}
	u.controller.UpdateFromTelemetry(0, feedback.NormGradient, feedback.StandingQueueUs, feedback.LossRatio)
	u.parity.ObserveLoss(feedback.LossRatio)
	u.access.Lock()
	pending := len(u.txBlocks)
	u.access.Unlock()
	if feedback.LossRatio > 0.35 && pending > 8 {
		u.markDegraded()
	}
}

func (u *udpState) tickLoop() {
	ticker := time.NewTicker(udpTickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-u.stopped:
			return
		case <-ticker.C:
			u.flushAcks()
			u.scanMissing()
			u.sweepStalled()
		}
	}
}

func (u *udpState) flushAcks() {
	u.rxAccess.Lock()
	if len(u.completed) == 0 {
		u.rxAccess.Unlock()
		return
	}
	completed := u.completed
	u.completed = nil
	u.lastAckSent = time.Now()
	u.rxAccess.Unlock()
	ranges := seqsToRanges(completed)
	_ = u.session.control.Send(MsgBlockAck, encodeBlockRanges(ranges))
}

func (u *udpState) scanMissing() {
	now := time.Now()
	u.rxAccess.Lock()
	var missing []uint32
	for seq, block := range u.rxBlocks {
		if now.Sub(block.firstAt) < udpNackGrace {
			continue
		}
		if !block.lastNack.IsZero() && now.Sub(block.lastNack) < udpNackInterval {
			continue
		}
		block.lastNack = now
		missing = append(missing, seq)
		if len(missing) >= 64 {
			break
		}
	}
	u.rxAccess.Unlock()
	if len(missing) == 0 {
		return
	}
	_ = u.session.control.Send(MsgBlockNack, encodeBlockRanges(seqsToRanges(missing)))
}

func (u *udpState) sweepStalled() {
	timeout := 4 * u.controller.SRTT()
	if timeout < 350*time.Millisecond {
		timeout = 350 * time.Millisecond
	}
	now := time.Now()
	var stalled []uint32
	u.access.Lock()
	for seq, block := range u.txBlocks {
		if now.Sub(block.sentAt) > timeout {
			stalled = append(stalled, seq)
			if len(stalled) >= 32 {
				break
			}
		}
	}
	u.access.Unlock()
	if len(stalled) == 0 {
		return
	}
	if !u.degraded.Load() {
		// A stalled UDP flow (blackhole / hard QoS) switches to the reliable TCP lanes;
		// markDegraded re-sends the unacknowledged blocks over TCP.
		u.markDegraded()
	}
}

func (u *udpState) feedbackLoop() {
	ticker := time.NewTicker(udpFeedbackInterval)
	defer ticker.Stop()
	for {
		select {
		case <-u.stopped:
			return
		case <-ticker.C:
			u.sendFeedback()
		}
	}
}

func (u *udpState) sendFeedback() {
	u.feedbackAccess.Lock()
	now := time.Now()
	wire := u.wireReceived.Load()
	elapsed := now.Sub(u.lastFeedbackAt)
	if elapsed <= 0 {
		u.feedbackAccess.Unlock()
		return
	}
	deliveryBps := float64(wire-u.lastFeedbackWire) * 8 / elapsed.Seconds()
	u.lastFeedbackWire = wire
	u.lastFeedbackAt = now
	u.feedbackAccess.Unlock()

	gradient, standingQueue := u.owd.Snapshot()
	u.rxAccess.Lock()
	loss := u.lossEwma
	u.rxAccess.Unlock()
	u.controller.UpdateFromTelemetry(deliveryBps, gradient, standingQueue, loss)
	feedback := Feedback{
		WireBytesDelivered: wire,
		NormGradient:       gradient,
		StandingQueueUs:    standingQueue,
		LossRatio:          loss,
		FECRecovered:       u.fecRecovered.Load(),
	}
	_ = u.session.control.Send(MsgFeedback, feedback.Encode())
}

func seqsToRanges(seqs []uint32) []BlockRange {
	if len(seqs) == 0 {
		return nil
	}
	sorted := make([]uint32, len(seqs))
	copy(sorted, seqs)
	sortUint32(sorted)
	var ranges []BlockRange
	start := sorted[0]
	count := uint16(1)
	for _, seq := range sorted[1:] {
		if seq == start+uint32(count) && count < ^uint16(0) {
			count++
			continue
		}
		ranges = append(ranges, BlockRange{Start: start, Count: count})
		start = seq
		count = 1
	}
	ranges = append(ranges, BlockRange{Start: start, Count: count})
	return ranges
}

func sortUint32(values []uint32) {
	for i := 1; i < len(values); i++ {
		value := values[i]
		j := i - 1
		for j >= 0 && values[j] > value {
			values[j+1] = values[j]
			j--
		}
		values[j+1] = value
	}
}

func encodeBlockRanges(ranges []BlockRange) []byte {
	return EncodeBlockRanges(ranges)
}

func decodeBlockRanges(body []byte) ([]BlockRange, error) {
	return DecodeBlockRanges(body)
}

func encodeUDPSlice(blockSeq uint32, encoding byte, sliceIdx, totalSlices uint16, sendNano int64, data []byte) []byte {
	frame := make([]byte, udpSliceHeaderSize+len(data))
	binary.BigEndian.PutUint32(frame[0:4], blockSeq)
	frame[4] = encoding
	binary.BigEndian.PutUint16(frame[5:7], sliceIdx)
	binary.BigEndian.PutUint16(frame[7:9], totalSlices)
	binary.BigEndian.PutUint64(frame[9:17], uint64(sendNano))
	copy(frame[17:], data)
	return frame
}

func decodeUDPSlice(frame []byte) (blockSeq uint32, encoding byte, sliceIdx, totalSlices uint16, sendNano int64, data []byte, ok bool) {
	if len(frame) < udpSliceHeaderSize {
		return
	}
	blockSeq = binary.BigEndian.Uint32(frame[0:4])
	encoding = frame[4]
	sliceIdx = binary.BigEndian.Uint16(frame[5:7])
	totalSlices = binary.BigEndian.Uint16(frame[7:9])
	sendNano = int64(binary.BigEndian.Uint64(frame[9:17]))
	data = frame[17:]
	if totalSlices == 0 || sliceIdx >= totalSlices {
		return 0, 0, 0, 0, 0, nil, false
	}
	return blockSeq, encoding, sliceIdx, totalSlices, sendNano, data, true
}

// SPDX-License-Identifier: Apache-2.0
// Ported to sing-box (GPLv3) from OpenFIR v2.0.0 (github.com/openfir/openfir), Apache-2.0.
// OpenFIR wire protocol profile "openfir/2" - control channel.

package openfir

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"sync"
)

// Control message types of the openfir/2 tunnel profile.
const (
	MsgPing byte = 0x01
	MsgPong byte = 0x02

	MsgBlockAck     byte = 0x20
	MsgBlockNack    byte = 0x21
	MsgFeedback     byte = 0x22
	MsgWindowUpdate byte = 0x23
	MsgHalfClose    byte = 0x24
	MsgGoAway       byte = 0x25
	MsgError        byte = 0x26
	MsgRebind       byte = 0x27
	MsgRekey        byte = 0x28
)

// Error codes carried by MsgError.
const (
	ErrorProtocol    byte = 0x01
	ErrorInternal    byte = 0x02
	ErrorUnsupported byte = 0x03
	ErrorTimeout     byte = 0x04
)

// ControlChannel is the framed, thread-safe control channel of a session.
// Frame format: [1B type][4B big-endian length][body].
type ControlChannel struct {
	reader  io.Reader
	writer  io.Writer
	closer  io.Closer
	writeMu sync.Mutex
}

// NewControlChannel wraps a duplex connection as a control channel.
func NewControlChannel(conn io.ReadWriteCloser) *ControlChannel {
	return &ControlChannel{
		reader: conn,
		writer: conn,
		closer: conn,
	}
}

// Send writes one control message.
func (c *ControlChannel) Send(messageType byte, body []byte) error {
	if len(body) > MaxControlMessageSize {
		return errors.New("openfir: control message too large")
	}
	var header [5]byte
	header[0] = messageType
	binary.BigEndian.PutUint32(header[1:5], uint32(len(body)))
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if _, err := c.writer.Write(header[:]); err != nil {
		return err
	}
	if len(body) > 0 {
		_, err := c.writer.Write(body)
		return err
	}
	return nil
}

// Recv reads one control message.
func (c *ControlChannel) Recv() (byte, []byte, error) {
	var header [5]byte
	if _, err := io.ReadFull(c.reader, header[:]); err != nil {
		return 0, nil, err
	}
	length := binary.BigEndian.Uint32(header[1:5])
	if length > MaxControlMessageSize {
		return 0, nil, errors.New("openfir: control message exceeds size limit")
	}
	var body []byte
	if length > 0 {
		body = make([]byte, length)
		if _, err := io.ReadFull(c.reader, body); err != nil {
			return 0, nil, err
		}
	}
	return header[0], body, nil
}

// Close closes the underlying connection.
func (c *ControlChannel) Close() error {
	if c.closer == nil {
		return nil
	}
	return c.closer.Close()
}

// BlockRange identifies a run of consecutive blocks.
type BlockRange struct {
	Start uint32
	Count uint16
}

// EncodeBlockRanges encodes a block range list.
func EncodeBlockRanges(ranges []BlockRange) []byte {
	body := make([]byte, 2+len(ranges)*6)
	binary.BigEndian.PutUint16(body[0:2], uint16(len(ranges)))
	offset := 2
	for _, blockRange := range ranges {
		binary.BigEndian.PutUint32(body[offset:offset+4], blockRange.Start)
		binary.BigEndian.PutUint16(body[offset+4:offset+6], blockRange.Count)
		offset += 6
	}
	return body
}

// DecodeBlockRanges decodes a block range list.
func DecodeBlockRanges(body []byte) ([]BlockRange, error) {
	if len(body) < 2 {
		return nil, errors.New("openfir: malformed block range list")
	}
	count := int(binary.BigEndian.Uint16(body[0:2]))
	if len(body) < 2+count*6 {
		return nil, errors.New("openfir: truncated block range list")
	}
	ranges := make([]BlockRange, count)
	offset := 2
	for i := 0; i < count; i++ {
		ranges[i] = BlockRange{
			Start: binary.BigEndian.Uint32(body[offset : offset+4]),
			Count: binary.BigEndian.Uint16(body[offset+4 : offset+6]),
		}
		offset += 6
	}
	return ranges, nil
}

// Feedback is the UDP carrier congestion-control feedback message body.
type Feedback struct {
	WireBytesDelivered uint64
	NormGradient       float64
	StandingQueueUs    int64
	LossRatio          float64
	FECRecovered       uint32
}

// Encode serializes feedback (40 bytes, layout preserved from OpenFIR v2).
func (f Feedback) Encode() []byte {
	body := make([]byte, 40)
	binary.BigEndian.PutUint64(body[0:8], f.WireBytesDelivered)
	binary.BigEndian.PutUint64(body[8:16], math.Float64bits(f.NormGradient))
	binary.BigEndian.PutUint64(body[16:24], uint64(f.StandingQueueUs))
	binary.BigEndian.PutUint64(body[24:32], math.Float64bits(f.LossRatio))
	binary.BigEndian.PutUint32(body[32:36], f.FECRecovered)
	return body
}

// DecodeFeedback parses a feedback message body.
func DecodeFeedback(body []byte) (Feedback, error) {
	if len(body) < 40 {
		return Feedback{}, errors.New("openfir: malformed feedback")
	}
	return Feedback{
		WireBytesDelivered: binary.BigEndian.Uint64(body[0:8]),
		NormGradient:       math.Float64frombits(binary.BigEndian.Uint64(body[8:16])),
		StandingQueueUs:    int64(binary.BigEndian.Uint64(body[16:24])),
		LossRatio:          math.Float64frombits(binary.BigEndian.Uint64(body[24:32])),
		FECRecovered:       binary.BigEndian.Uint32(body[32:36]),
	}, nil
}

// EncodeWindowUpdate encodes a receive-window credit update.
func EncodeWindowUpdate(credit uint32) []byte {
	body := make([]byte, 4)
	binary.BigEndian.PutUint32(body, credit)
	return body
}

// DecodeWindowUpdate parses a receive-window credit update.
func DecodeWindowUpdate(body []byte) (uint32, error) {
	if len(body) < 4 {
		return 0, errors.New("openfir: malformed window update")
	}
	return binary.BigEndian.Uint32(body), nil
}

// EncodeHalfClose encodes a half-close notification carrying the final stream offset,
// which allows the peer to distinguish "all data delivered" from "control arrived first".
func EncodeHalfClose(streamOffset uint64) []byte {
	body := make([]byte, 9)
	body[0] = 0x00
	binary.BigEndian.PutUint64(body[1:9], streamOffset)
	return body
}

// DecodeHalfClose parses a half-close notification.
func DecodeHalfClose(body []byte) (uint64, error) {
	if len(body) < 9 {
		return 0, errors.New("openfir: malformed half-close")
	}
	return binary.BigEndian.Uint64(body[1:9]), nil
}

// EncodeGoAway encodes a graceful shutdown message.
func EncodeGoAway(reason string) []byte {
	reasonBytes := []byte(reason)
	if len(reasonBytes) > 200 {
		reasonBytes = reasonBytes[:200]
	}
	body := make([]byte, 3+len(reasonBytes))
	body[0] = 0x00
	binary.BigEndian.PutUint16(body[1:3], uint16(len(reasonBytes)))
	copy(body[3:], reasonBytes)
	return body
}

// EncodeErrorMessage encodes a fatal error message.
func EncodeErrorMessage(code byte, message string) []byte {
	messageBytes := []byte(message)
	if len(messageBytes) > 512 {
		messageBytes = messageBytes[:512]
	}
	body := make([]byte, 3+len(messageBytes))
	body[0] = code
	binary.BigEndian.PutUint16(body[1:3], uint16(len(messageBytes)))
	copy(body[3:], messageBytes)
	return body
}

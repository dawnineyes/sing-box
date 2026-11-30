// SPDX-License-Identifier: Apache-2.0
// Ported to sing-box (GPLv3) from OpenFIR v2.0.0 (github.com/openfir/openfir), Apache-2.0.
// OpenFIR wire protocol profile "openfir/2" - handshake.

package openfir

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	// Connection kinds carried in the first byte of every new TLS connection.
	ConnKindControl byte = 0x01
	ConnKindTCPData byte = 0x02

	// ServerHello status codes.
	StatusOK                 byte = 0x00
	StatusAuthFailed         byte = 0x01
	StatusReserved           byte = 0x02
	StatusVersionUnsupported byte = 0x03
	StatusBusy               byte = 0x04
	StatusALPNMismatch       byte = 0x05
)

const (
	// Capability flags.
	CapabilityUDP         byte = 1 << 0
	CapabilityTCPLanes    byte = 1 << 1
	CapabilityDatagram    byte = 1 << 2
	CapabilityRekey       byte = 1 << 3
	CapabilityFEC         byte = 1 << 4
	CapabilityCompression byte = 1 << 5
)

const (
	ClientHelloFixedSize = 87 // magic(4) + version(1) + flags(1) + nameLen(1) + nonce(16) + x25519(32) + proof(32)
	ServerHelloSize      = 93 // magic(4) + status(1) + version(1) + flags(1) + sid(4) + udpPort(2) + nonce(16) + x25519(32) + proof(32)
	LaneAttachSize       = 53 // kind(1) + sid(4) + nonce(16) + proof(32)
	MaxUserNameLength    = 255
)

// ServerError is a well-formed ServerHello failure status.
type ServerError struct {
	Status byte
	Reason string
}

func (e *ServerError) Error() string {
	var statusName string
	switch e.Status {
	case StatusAuthFailed:
		statusName = "authentication failed"
	case StatusVersionUnsupported:
		statusName = "unsupported protocol version"
	case StatusBusy:
		statusName = "server busy"
	case StatusALPNMismatch:
		statusName = "ALPN mismatch"
	default:
		statusName = fmt.Sprintf("status 0x%02x", e.Status)
	}
	if e.Reason != "" {
		return "openfir: server rejected handshake: " + statusName + ": " + e.Reason
	}
	return "openfir: server rejected handshake: " + statusName
}

// ClientHello is the first message sent by the client after the TLS handshake.
type ClientHello struct {
	Version  byte
	Flags    byte
	UserName string
	Nonce    [16]byte
	X25519   [32]byte
	Proof    [32]byte
}

// ServerHello is the server response carrying the session ID and server ephemeral key.
type ServerHello struct {
	Version   byte
	Flags     byte
	SessionID uint32
	UDPPort   uint16
	Nonce     [16]byte
	X25519    [32]byte
	Proof     [32]byte
}

// MarshalClientHello serializes a ClientHello.
func (h *ClientHello) Marshal() []byte {
	nameBytes := []byte(h.UserName)
	buffer := make([]byte, ClientHelloFixedSize+len(nameBytes))
	copy(buffer[0:4], UDPMagic[:])
	buffer[4] = h.Version
	buffer[5] = h.Flags
	buffer[6] = byte(len(nameBytes))
	copy(buffer[7:7+len(nameBytes)], nameBytes)
	offset := 7 + len(nameBytes)
	copy(buffer[offset:offset+16], h.Nonce[:])
	copy(buffer[offset+16:offset+48], h.X25519[:])
	copy(buffer[offset+48:offset+80], h.Proof[:])
	return buffer
}

// ReadClientHello reads and validates a ClientHello from the control connection.
func ReadClientHello(reader io.Reader) (*ClientHello, error) {
	header := make([]byte, 7)
	if _, err := io.ReadFull(reader, header); err != nil {
		return nil, err
	}
	for i := 0; i < 4; i++ {
		if header[i] != UDPMagic[i] {
			return nil, errors.New("openfir: invalid handshake magic")
		}
	}
	if header[4] != ProtocolVersion {
		return nil, &ServerError{Status: StatusVersionUnsupported}
	}
	hello := &ClientHello{Version: header[4], Flags: header[5]}
	nameLength := int(header[6])
	if nameLength > 0 {
		nameBytes := make([]byte, nameLength)
		if _, err := io.ReadFull(reader, nameBytes); err != nil {
			return nil, err
		}
		hello.UserName = string(nameBytes)
	}
	tail := make([]byte, 16+32+32)
	if _, err := io.ReadFull(reader, tail); err != nil {
		return nil, err
	}
	copy(hello.Nonce[:], tail[0:16])
	copy(hello.X25519[:], tail[16:48])
	copy(hello.Proof[:], tail[48:80])
	return hello, nil
}

// MarshalResponse serializes a successful ServerHello payload.
func (h *ServerHello) MarshalResponse() []byte {
	return ServerHelloResponse(h)
}

// ServerHelloResponse builds a successful ServerHello payload.
func ServerHelloResponse(hello *ServerHello) []byte {
	buffer := make([]byte, ServerHelloSize)
	copy(buffer[0:4], UDPMagic[:])
	buffer[4] = StatusOK
	buffer[5] = hello.Version
	buffer[6] = hello.Flags
	binary.BigEndian.PutUint32(buffer[7:11], hello.SessionID)
	binary.BigEndian.PutUint16(buffer[11:13], hello.UDPPort)
	copy(buffer[13:29], hello.Nonce[:])
	copy(buffer[29:61], hello.X25519[:])
	copy(buffer[61:93], hello.Proof[:])
	return buffer
}

// ServerHelloFailure builds a failure response (magic + status + reason).
func ServerHelloFailure(status byte, reason string) []byte {
	reasonBytes := []byte(reason)
	trimmed := reasonBytes
	if len(trimmed) > 200 {
		trimmed = trimmed[:200]
	}
	buffer := make([]byte, 6+len(trimmed))
	copy(buffer[0:4], UDPMagic[:])
	buffer[4] = status
	buffer[5] = byte(len(trimmed))
	copy(buffer[6:], trimmed)
	return buffer
}

// ReadServerHello reads and validates the ServerHello response.
func ReadServerHello(reader io.Reader) (*ServerHello, error) {
	header := make([]byte, 5)
	if _, err := io.ReadFull(reader, header); err != nil {
		return nil, err
	}
	for i := 0; i < 4; i++ {
		if header[i] != UDPMagic[i] {
			return nil, errors.New("openfir: invalid handshake magic")
		}
	}
	status := header[4]
	if status != StatusOK {
		serverError := &ServerError{Status: status}
		var reasonLength [1]byte
		if _, err := io.ReadFull(reader, reasonLength[:]); err == nil && reasonLength[0] > 0 {
			reasonBytes := make([]byte, reasonLength[0])
			if _, err := io.ReadFull(reader, reasonBytes); err == nil {
				serverError.Reason = string(reasonBytes)
			}
		}
		return nil, serverError
	}
	body := make([]byte, ServerHelloSize-5)
	if _, err := io.ReadFull(reader, body); err != nil {
		return nil, err
	}
	hello := &ServerHello{
		Version:   body[0],
		Flags:     body[1],
		SessionID: binary.BigEndian.Uint32(body[2:6]),
		UDPPort:   binary.BigEndian.Uint16(body[6:8]),
	}
	copy(hello.Nonce[:], body[8:24])
	copy(hello.X25519[:], body[24:56])
	copy(hello.Proof[:], body[56:88])
	if hello.SessionID == 0 {
		return nil, errors.New("openfir: server returned an invalid session ID")
	}
	return hello, nil
}

// LaneAttach is the client message that binds an additional TLS lane to a session.
type LaneAttach struct {
	SessionID uint32
	Nonce     [16]byte
	Proof     [32]byte
}

// Marshal serializes a LaneAttach.
func (a *LaneAttach) Marshal() []byte {
	buffer := make([]byte, LaneAttachSize)
	buffer[0] = ConnKindTCPData
	binary.BigEndian.PutUint32(buffer[1:5], a.SessionID)
	copy(buffer[5:21], a.Nonce[:])
	copy(buffer[21:53], a.Proof[:])
	return buffer
}

// ReadLaneAttach reads a LaneAttach after the first kind byte was already consumed.
func ReadLaneAttach(reader io.Reader) (*LaneAttach, error) {
	body := make([]byte, LaneAttachSize-1)
	if _, err := io.ReadFull(reader, body); err != nil {
		return nil, err
	}
	attach := &LaneAttach{SessionID: binary.BigEndian.Uint32(body[0:4])}
	copy(attach.Nonce[:], body[4:20])
	copy(attach.Proof[:], body[20:52])
	if attach.SessionID == 0 {
		return nil, errors.New("openfir: invalid lane session ID")
	}
	return attach, nil
}

// randomNonce returns a fresh 16-byte nonce.
func randomNonce() ([16]byte, error) {
	var nonce [16]byte
	_, err := io.ReadFull(rand.Reader, nonce[:])
	return nonce, err
}

func computeClientProof(controlEKM []byte, userKey [32]byte, userName string, nonce []byte) [32]byte {
	return ComputeAuthProof(controlEKM, userKey, authLabelClient, nonce, []byte(userName))
}

func computeServerProof(controlEKM []byte, userKey [32]byte, sessionID uint32, nonce []byte) [32]byte {
	var sid [4]byte
	binary.BigEndian.PutUint32(sid[:], sessionID)
	return ComputeAuthProof(controlEKM, userKey, authLabelServer, nonce, sid[:])
}

func computeLaneProof(laneEKM []byte, laneKey [32]byte, sessionID uint32, nonce []byte) [32]byte {
	var sid [4]byte
	binary.BigEndian.PutUint32(sid[:], sessionID)
	mac := hmac.New(sha256.New, laneKey[:])
	mac.Write([]byte(authLabelDataLane))
	mac.Write(sid[:])
	mac.Write(laneEKM)
	mac.Write(nonce)
	var out [32]byte
	copy(out[:], mac.Sum(nil))
	return out
}

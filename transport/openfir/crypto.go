// SPDX-License-Identifier: Apache-2.0
// Ported to sing-box (GPLv3) from OpenFIR v2.0.0 (github.com/openfir/openfir), Apache-2.0.
// OpenFIR wire protocol profile "openfir/2" - cryptographic primitives.

package openfir

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/crypto/argon2"
)

const (
	// ALPNProtocol is the TLS ALPN protocol name of the openfir/2 tunnel profile.
	ALPNProtocol = "openfir/2"

	// ProtocolVersion is the openfir/2 handshake version.
	ProtocolVersion byte = 0x02

	// UDPHeaderSize is the cleartext AAD header size of an openfir/2 UDP datagram:
	// [4B Magic "OF2"][1B Flags][4B SessionID][8B MonotonicSeq]
	UDPHeaderSize = 17

	// AEADTagSize is the AES-256-GCM tag size.
	AEADTagSize = 16

	// UDPOverhead is the fixed per-datagram overhead before the encrypted payload.
	UDPOverhead = UDPHeaderSize + AEADTagSize

	// ReplayWindowWords is the number of 64-bit words of the anti-replay bitmap.
	ReplayWindowWords = 256

	// ReplayWindowBits is the anti-replay window size in packets (16,384).
	ReplayWindowBits = ReplayWindowWords * 64

	// MaxControlMessageSize is the maximum accepted control message body size.
	MaxControlMessageSize = 64 * 1024
)

var (
	UDPMagic = [4]byte{'O', 'F', '2', 0x02}

	ErrInvalidSecret  = errors.New("openfir: invalid secret")
	ErrInvalidPacket  = errors.New("openfir: invalid or unauthenticated UDP packet")
	ErrReplay         = errors.New("openfir: replayed UDP packet")
	ErrInvalidSession = errors.New("openfir: invalid session")
)

// Auth role strings and HKDF info labels are part of the wire specification and must not change.
const (
	authLabelClient   = "OpenFIR-v2-Auth-client"
	authLabelServer   = "OpenFIR-v2-Auth-server"
	authLabelDataLane = "OpenFIR-v2-DataLane"
	authLabelLaneKey  = "OpenFIR-v2-DataLane-Auth"

	infoSessionSecret = "OpenFIR-v2-Session-Secret"
	infoUDPC2SKey     = "OpenFIR-v2-UDP-C2S-Key"
	infoUDPS2CKey     = "OpenFIR-v2-UDP-S2C-Key"
	infoUDPC2SSalt    = "OpenFIR-v2-UDP-C2S-Salt"
	infoUDPS2CSalt    = "OpenFIR-v2-UDP-S2C-Salt"
	infoUDPC2SNonce   = "OpenFIR-v2-UDP-C2S-Nonce"
	infoUDPS2CNonce   = "OpenFIR-v2-UDP-S2C-Nonce"

	exporterLabel = "EXPORTER-OpenFIR-v2-ChannelBind"
)

// ParseSecret derives a 256-bit user key from a configured secret string:
//   - at least 32 hex characters (a 64-hex (256-bit) key is recommended)
//   - "pass:<passphrase>" stretched with Argon2id (32 MiB, t=2, p=2)
func ParseSecret(raw string) (key [32]byte, err error) {
	secret := strings.TrimSpace(raw)
	if secret == "" {
		return key, ErrInvalidSecret
	}
	if strings.HasPrefix(strings.ToLower(secret), "pass:") {
		passphrase := secret[len("pass:"):]
		if len(passphrase) < 8 {
			return key, errors.New("openfir: passphrase must be at least 8 characters")
		}
		// TODO(openfir/2): support a per-deployment random Argon2id salt encoded in the
		// secret string. The current fixed salt matches OpenFIR v2 and is documented as
		// a known limitation (PLAN.md, weakness W1).
		salt := sha256.Sum256([]byte("OpenFIR-v2.0-Argon2id-MasterSalt"))
		derived := argon2.IDKey([]byte(passphrase), salt[:], 2, 32*1024, 2, 32)
		copy(key[:], derived)
		return key, nil
	}
	decoded, decodeErr := hex.DecodeString(secret)
	if decodeErr != nil || len(decoded) < 16 {
		return key, errors.New("openfir: secret must be at least 32 hex characters, or use pass:<passphrase>")
	}
	return HKDFSHA256(decoded, []byte("OpenFIR-v2.0-Hex-Salt"), []byte("OpenFIR-v2.0-UserKey")), nil
}

// GenerateSecretHex returns a fresh 256-bit secret encoded as 64 hex characters.
func GenerateSecretHex() (string, error) {
	var buffer [32]byte
	if _, err := io.ReadFull(rand.Reader, buffer[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer[:]), nil
}

// HKDFSHA256 is a single-block HKDF-SHA256 (RFC 5869) returning 32 bytes.
func HKDFSHA256(ikm, salt, info []byte) [32]byte {
	if len(salt) == 0 {
		salt = make([]byte, sha256.Size)
	}
	extractor := hmac.New(sha256.New, salt)
	extractor.Write(ikm)
	pseudoRandomKey := extractor.Sum(nil)

	expander := hmac.New(sha256.New, pseudoRandomKey)
	expander.Write(info)
	expander.Write([]byte{0x01})
	var out [32]byte
	copy(out[:], expander.Sum(nil))
	return out
}

// ExportKeyingMaterial returns the TLS 1.3 exporter value bound into the handshake proof.
func ExportKeyingMaterial(connectionState tls.ConnectionState) ([]byte, error) {
	return connectionState.ExportKeyingMaterial(exporterLabel, nil, 32)
}

// ComputeAuthProof binds the user key to the live TLS session and a role/nonce pair.
func ComputeAuthProof(ekm []byte, userKey [32]byte, role string, nonce []byte, extra ...[]byte) [32]byte {
	mac := hmac.New(sha256.New, userKey[:])
	mac.Write([]byte(role))
	mac.Write(ekm)
	mac.Write(nonce)
	for _, chunk := range extra {
		mac.Write(chunk)
	}
	var out [32]byte
	copy(out[:], mac.Sum(nil))
	return out
}

// VerifyAuthProof compares an expected auth proof in constant time.
func VerifyAuthProof(expected, got []byte) bool {
	if len(expected) != 32 || len(got) != 32 {
		return false
	}
	return subtle.ConstantTimeCompare(expected, got) == 1
}

// GenerateX25519 returns a fresh ephemeral X25519 key pair for session forward secrecy.
func GenerateX25519() (*ecdh.PrivateKey, []byte, error) {
	privateKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	return privateKey, privateKey.PublicKey().Bytes(), nil
}

// SessionKeys holds the derived secrets of one openfir/2 session.
type SessionKeys struct {
	SessionSecret [32]byte
	DataLaneKey   [32]byte
}

// DeriveSessionKeys derives the session secret and the data-lane authentication key.
func DeriveSessionKeys(userKey [32]byte, localPrivate *ecdh.PrivateKey, peerPublic []byte, sessionID uint32) (*SessionKeys, error) {
	peerKey, err := ecdh.X25519().NewPublicKey(peerPublic)
	if err != nil {
		return nil, errors.New("openfir: invalid peer x25519 public key")
	}
	shared, err := localPrivate.ECDH(peerKey)
	if err != nil {
		return nil, errors.New("openfir: x25519 ecdh failed")
	}
	ikm := make([]byte, 32+len(shared))
	copy(ikm[:32], userKey[:])
	copy(ikm[32:], shared)
	var salt [4]byte
	binary.BigEndian.PutUint32(salt[:], sessionID)
	keys := &SessionKeys{}
	keys.SessionSecret = HKDFSHA256(ikm, salt[:], []byte(infoSessionSecret))
	keys.DataLaneKey = HKDFSHA256(keys.SessionSecret[:], nil, []byte(authLabelLaneKey))
	return keys, nil
}

// ReplayWindow is a 16,384 packet sliding anti-replay window.
type ReplayWindow struct {
	access      sync.Mutex
	initialized bool
	highest     uint64
	bitmap      [ReplayWindowWords]uint64
}

// Allow reports whether a sequence number could be accepted, without recording it.
func (w *ReplayWindow) Allow(seq uint64) bool {
	if seq == 0 {
		return false
	}
	w.access.Lock()
	defer w.access.Unlock()
	if !w.initialized || seq > w.highest {
		return true
	}
	diff := w.highest - seq
	if diff >= ReplayWindowBits {
		return false
	}
	return w.bitmap[diff/64]&(uint64(1)<<(diff%64)) == 0
}

// Record marks a sequence number as seen; it reports false for duplicates.
func (w *ReplayWindow) Record(seq uint64) bool {
	if seq == 0 {
		return false
	}
	w.access.Lock()
	defer w.access.Unlock()
	if !w.initialized {
		w.initialized = true
		w.highest = seq
		w.bitmap[0] = 1
		return true
	}
	if seq > w.highest {
		shift := seq - w.highest
		if shift >= ReplayWindowBits {
			w.bitmap = [ReplayWindowWords]uint64{}
		} else {
			words := shift / 64
			bits := shift % 64
			if bits == 0 {
				for i := ReplayWindowWords - 1; i >= int(words); i-- {
					w.bitmap[i] = w.bitmap[i-int(words)]
				}
			} else {
				for i := ReplayWindowWords - 1; i > int(words); i-- {
					w.bitmap[i] = w.bitmap[i-int(words)]<<bits | w.bitmap[i-int(words)-1]>>(64-bits)
				}
				w.bitmap[words] = w.bitmap[0] << bits
			}
			for i := 0; i < int(words); i++ {
				w.bitmap[i] = 0
			}
		}
		w.bitmap[0] |= 1
		w.highest = seq
		return true
	}
	diff := w.highest - seq
	if diff >= ReplayWindowBits {
		return false
	}
	wordIndex := diff / 64
	mask := uint64(1) << (diff % 64)
	if w.bitmap[wordIndex]&mask != 0 {
		return false
	}
	w.bitmap[wordIndex] |= mask
	return true
}

// SessionCipher provides per-direction AES-256-GCM for the openfir/2 UDP carrier.
type SessionCipher struct {
	SessionID uint32

	txAEAD cipher.AEAD
	rxAEAD cipher.AEAD
	txSalt [4]byte
	rxSalt [4]byte
	txSeq  atomic.Uint64
	replay ReplayWindow
}

// NewSessionCipher derives the directional UDP keys of an established session.
func NewSessionCipher(keys *SessionKeys, sessionID uint32, isClient bool) (*SessionCipher, error) {
	var salt [4]byte
	binary.BigEndian.PutUint32(salt[:], sessionID)

	c2sKey := HKDFSHA256(keys.SessionSecret[:], salt[:], []byte(infoUDPC2SKey))
	s2cKey := HKDFSHA256(keys.SessionSecret[:], salt[:], []byte(infoUDPS2CKey))
	c2sNonce := HKDFSHA256(keys.SessionSecret[:], salt[:], []byte(infoUDPC2SNonce))
	s2cNonce := HKDFSHA256(keys.SessionSecret[:], salt[:], []byte(infoUDPS2CNonce))

	txKey, rxKey := s2cKey, c2sKey
	txNonce, rxNonce := s2cNonce, c2sNonce
	if isClient {
		txKey, rxKey = c2sKey, s2cKey
		txNonce, rxNonce = c2sNonce, s2cNonce
	}

	txBlock, err := aes.NewCipher(txKey[:])
	if err != nil {
		return nil, err
	}
	txAEAD, err := cipher.NewGCM(txBlock)
	if err != nil {
		return nil, err
	}
	rxBlock, err := aes.NewCipher(rxKey[:])
	if err != nil {
		return nil, err
	}
	rxAEAD, err := cipher.NewGCM(rxBlock)
	if err != nil {
		return nil, err
	}

	sessionCipher := &SessionCipher{
		SessionID: sessionID,
		txAEAD:    txAEAD,
		rxAEAD:    rxAEAD,
	}
	copy(sessionCipher.txSalt[:], txNonce[:4])
	copy(sessionCipher.rxSalt[:], rxNonce[:4])
	return sessionCipher, nil
}

// PeekUDPHeader parses the cleartext openfir/2 UDP header without authentication.
func PeekUDPHeader(wire []byte) (flags byte, sessionID uint32, seq uint64, ok bool) {
	if len(wire) < UDPOverhead+1 {
		return 0, 0, 0, false
	}
	if wire[0] != UDPMagic[0] || wire[1] != UDPMagic[1] || wire[2] != UDPMagic[2] || wire[3] != UDPMagic[3] {
		return 0, 0, 0, false
	}
	flags = wire[4]
	sessionID = binary.BigEndian.Uint32(wire[5:9])
	seq = binary.BigEndian.Uint64(wire[9:17])
	if sessionID == 0 || seq == 0 {
		return 0, 0, 0, false
	}
	return flags, sessionID, seq, true
}

// Seal encrypts a payload into one openfir/2 UDP datagram.
func (s *SessionCipher) Seal(dst []byte, flags byte, payload []byte) ([]byte, uint64) {
	seq := s.txSeq.Add(1)
	totalLen := UDPHeaderSize + len(payload) + AEADTagSize
	var out []byte
	if cap(dst) >= totalLen {
		out = dst[:UDPHeaderSize]
	} else {
		out = make([]byte, UDPHeaderSize, totalLen)
	}
	copy(out[0:4], UDPMagic[:])
	out[4] = flags
	binary.BigEndian.PutUint32(out[5:9], s.SessionID)
	binary.BigEndian.PutUint64(out[9:17], seq)

	var nonce [12]byte
	copy(nonce[0:4], s.txSalt[:])
	binary.BigEndian.PutUint64(nonce[4:12], seq)

	return s.txAEAD.Seal(out, nonce[:], payload, out[0:UDPHeaderSize]), seq
}

// Open authenticates and decrypts one openfir/2 UDP datagram.
func (s *SessionCipher) Open(dst, wire []byte) (flags byte, seq uint64, plain []byte, err error) {
	var sessionID uint32
	var ok bool
	flags, sessionID, seq, ok = PeekUDPHeader(wire)
	if !ok || sessionID != s.SessionID {
		return 0, 0, nil, ErrInvalidPacket
	}
	if !s.replay.Allow(seq) {
		return 0, 0, nil, ErrReplay
	}

	var nonce [12]byte
	copy(nonce[0:4], s.rxSalt[:])
	binary.BigEndian.PutUint64(nonce[4:12], seq)

	plain, err = s.rxAEAD.Open(dst, nonce[:], wire[UDPHeaderSize:], wire[0:UDPHeaderSize])
	if err != nil {
		return 0, 0, nil, ErrInvalidPacket
	}
	if !s.replay.Record(seq) {
		return 0, 0, nil, ErrReplay
	}
	return flags, seq, plain, nil
}

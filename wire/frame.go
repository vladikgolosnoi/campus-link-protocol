// Package wire defines the binary packet format for Campus Link Protocol.
package wire

import (
	"encoding/binary"
	"errors"
	"fmt"
	"time"
)

const (
	Version            = 10
	HeaderSize         = 48
	MaxPayload         = 1200 // Leaves room for IP/UDP and AEAD overhead without fragmentation.
	AuthTagSize        = 16
	MaxDatagram        = HeaderSize + MaxPayload + AuthTagSize
	PacketsPerKeyEpoch = uint64(1 << 20)
	magic              = "CL10"
)

const (
	FlagAudioPCM     uint16 = 1 << 0 // Reserved for the prototype's initial PCM profile.
	FlagAudioOpus    uint16 = 1 << 1
	FlagVideoJPEG    uint16 = 1 << 2 // JPEG intra frames; best-effort, no retransmission.
	FlagVideoVP8     uint16 = 1 << 3 // Inter-predicted VP8 frames; keyframes recover loss.
	FlagPingNominate uint16 = 1 << 0 // TypePing: controlling peer nominates this candidate pair.
)

type Type uint8

const (
	TypeHandshake Type = iota + 1
	TypeAudio
	TypeData
	TypeAck
	TypePing
	TypePong
	TypeClose
	TypeAudioFeedback
	TypeVideo
	TypeVideoFeedback
	TypeDataAbort
	TypeDataChannel
	TypeTransportFeedback
)

var (
	ErrMalformed         = errors.New("malformed CLP packet")
	ErrVersion           = errors.New("unsupported CLP version")
	ErrOversize          = errors.New("CLP payload exceeds datagram limit")
	ErrKeyEpochExhausted = errors.New("CLP key epoch exhausted; establish a new session")
)

// Header is authenticated as AEAD additional data. Timestamp is a monotonic
// nanosecond tick from the sender, not wall-clock time.
type Header struct {
	Type      Type
	Flags     uint16
	SessionID [16]byte
	Sequence  uint64
	Timestamp uint64
	Length    uint16
	KeyEpoch  uint32
}

type Frame struct {
	Header  Header
	Payload []byte
}

func NewHeader(kind Type, flags uint16, sessionID [16]byte, seq uint64, started time.Time, payloadLen int) (Header, error) {
	if payloadLen < 0 || payloadLen > MaxPayload {
		return Header{}, ErrOversize
	}
	epoch, epochErr := KeyEpochForSequence(seq)
	if epochErr != nil {
		return Header{}, epochErr
	}
	if kind < TypeHandshake || kind > TypeTransportFeedback || !validFlags(kind, flags) {
		return Header{}, ErrMalformed
	}
	return Header{
		Type: kind, Flags: flags, SessionID: sessionID, Sequence: seq,
		Timestamp: uint64(time.Since(started).Nanoseconds()), Length: uint16(payloadLen), KeyEpoch: epoch,
	}, nil
}

// KeyEpochForSequence assigns a deterministic directional key epoch to a
// packet sequence. Sequence zero is reserved and never emitted by clients.
func KeyEpochForSequence(seq uint64) (uint32, error) {
	if seq == 0 {
		return 0, ErrMalformed
	}
	epoch := (seq - 1) / PacketsPerKeyEpoch
	if epoch > uint64(^uint32(0)) {
		return 0, ErrKeyEpochExhausted
	}
	return uint32(epoch), nil
}

func (h Header) MarshalBinary() ([]byte, error) {
	epoch, epochErr := KeyEpochForSequence(h.Sequence)
	if epochErr != nil || h.KeyEpoch != epoch || h.Type < TypeHandshake || h.Type > TypeTransportFeedback || !validFlags(h.Type, h.Flags) || int(h.Length) > MaxPayload {
		return nil, ErrMalformed
	}
	b := make([]byte, HeaderSize)
	copy(b[:4], magic)
	b[4] = Version
	b[5] = byte(h.Type)
	binary.BigEndian.PutUint16(b[6:8], h.Flags)
	copy(b[8:24], h.SessionID[:])
	binary.BigEndian.PutUint64(b[24:32], h.Sequence)
	binary.BigEndian.PutUint64(b[32:40], h.Timestamp)
	binary.BigEndian.PutUint16(b[40:42], h.Length)
	binary.BigEndian.PutUint32(b[42:46], h.KeyEpoch)
	// 46:48 is reserved and must remain zero in CLP/10.
	return b, nil
}

func ParseHeader(b []byte) (Header, error) {
	if len(b) < HeaderSize || string(b[:4]) != magic {
		return Header{}, ErrMalformed
	}
	if b[4] != Version {
		return Header{}, fmt.Errorf("%w: %d", ErrVersion, b[4])
	}
	if b[46] != 0 || b[47] != 0 {
		return Header{}, ErrMalformed
	}
	h := Header{
		Type: Type(b[5]), Flags: binary.BigEndian.Uint16(b[6:8]),
		Sequence: binary.BigEndian.Uint64(b[24:32]), Timestamp: binary.BigEndian.Uint64(b[32:40]),
		Length: binary.BigEndian.Uint16(b[40:42]), KeyEpoch: binary.BigEndian.Uint32(b[42:46]),
	}
	copy(h.SessionID[:], b[8:24])
	epoch, epochErr := KeyEpochForSequence(h.Sequence)
	if epochErr != nil || h.KeyEpoch != epoch || h.Type < TypeHandshake || h.Type > TypeTransportFeedback || !validFlags(h.Type, h.Flags) || int(h.Length) > MaxPayload {
		return Header{}, ErrMalformed
	}
	return h, nil
}

// validFlags makes reserved bits fail closed at the wire boundary. This keeps
// future protocol extensions from being mistaken for currently defined media
// or control behavior by an older CLP implementation.
func validFlags(kind Type, flags uint16) bool {
	switch kind {
	case TypeAudio:
		return flags == FlagAudioPCM || flags == FlagAudioOpus
	case TypeVideo:
		return flags == FlagVideoJPEG || flags == FlagVideoVP8
	case TypePing:
		return flags&^FlagPingNominate == 0
	case TypeDataAbort:
		return flags <= uint16(DataUnreliableOrdered)
	default:
		return flags == 0
	}
}

func (f Frame) MarshalBinary() ([]byte, error) {
	if len(f.Payload) != int(f.Header.Length) {
		return nil, ErrMalformed
	}
	h, err := f.Header.MarshalBinary()
	if err != nil {
		return nil, err
	}
	return append(h, f.Payload...), nil
}

func Parse(b []byte) (Frame, error) {
	if len(b) > MaxDatagram {
		return Frame{}, ErrOversize
	}
	h, err := ParseHeader(b)
	if err != nil {
		return Frame{}, err
	}
	if len(b) != HeaderSize+int(h.Length) {
		return Frame{}, ErrMalformed
	}
	return Frame{Header: h, Payload: append([]byte(nil), b[HeaderSize:]...)}, nil
}

func IsAudioPCM(h Header) bool { return h.Type == TypeAudio && h.Flags&FlagAudioPCM != 0 }

func IsAudioOpus(h Header) bool { return h.Type == TypeAudio && h.Flags&FlagAudioOpus != 0 }

func IsVideoJPEG(h Header) bool { return h.Type == TypeVideo && h.Flags&FlagVideoJPEG != 0 }

func IsVideoVP8(h Header) bool { return h.Type == TypeVideo && h.Flags&FlagVideoVP8 != 0 }

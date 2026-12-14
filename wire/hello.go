package wire

import (
	"encoding/binary"
	"errors"
)

// Hello describes the media and data profile that must be shared before a
// CLP session starts carrying application traffic.
type Hello struct {
	AudioCodec          uint8
	SampleRate          uint16
	Channels            uint8
	FrameDurationMS     uint8
	ReliableOrderedData bool
	AudioFeedback       bool
	AudioInBandFEC      bool
	VideoJPEG           bool
	VideoVP8            bool
}

const (
	AudioOpus16k = 2
	AudioOpus48k = 3
)

var ErrHello = errors.New("unsupported or malformed CLP session profile")

func (h Hello) MarshalBinary() ([]byte, error) {
	if !validAudioProfile(h.AudioCodec, h.SampleRate) || h.Channels != 1 || h.FrameDurationMS != 20 {
		return nil, ErrHello
	}
	b := make([]byte, 12)
	copy(b[:4], "CLPH")
	b[4] = Version
	b[5] = h.AudioCodec
	binary.BigEndian.PutUint16(b[6:8], h.SampleRate)
	b[8] = h.Channels
	b[9] = h.FrameDurationMS
	if h.ReliableOrderedData {
		b[10] = 1
	}
	if h.AudioFeedback {
		b[10] |= 2
	}
	if h.VideoJPEG {
		b[10] |= 4
	}
	if h.AudioInBandFEC {
		b[10] |= 8
	}
	if h.VideoVP8 {
		b[10] |= 16
	}
	return b, nil
}

func ParseHello(b []byte) (Hello, error) {
	if len(b) != 12 || string(b[:4]) != "CLPH" || b[4] != Version || b[11] != 0 || b[10]&^byte(31) != 0 {
		return Hello{}, ErrHello
	}
	h := Hello{
		AudioCodec: b[5], SampleRate: binary.BigEndian.Uint16(b[6:8]),
		Channels: b[8], FrameDurationMS: b[9], ReliableOrderedData: b[10]&1 != 0, AudioFeedback: b[10]&2 != 0, VideoJPEG: b[10]&4 != 0, AudioInBandFEC: b[10]&8 != 0, VideoVP8: b[10]&16 != 0,
	}
	if !validAudioProfile(h.AudioCodec, h.SampleRate) || h.Channels != 1 || h.FrameDurationMS != 20 {
		return Hello{}, ErrHello
	}
	return h, nil
}

func validAudioProfile(codec uint8, sampleRate uint16) bool {
	return (codec == AudioOpus16k && sampleRate == 16000) || (codec == AudioOpus48k && sampleRate == 48000)
}

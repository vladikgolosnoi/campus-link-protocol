package audio

import (
	"encoding/binary"
	"errors"

	opus "github.com/skrashevich/go-opus"
)

const (
	opusFrameSamples = 320 // Legacy 20 ms at 16 kHz, mono.
	opusPCMBytes     = opusFrameSamples * 2
	opusMaxPacket    = 1200
)

type OpusProfile uint8

const (
	OpusWideband16k OpusProfile = iota + 1
	OpusFullband48k
)

func (p OpusProfile) SampleRate() int {
	switch p {
	case OpusWideband16k:
		return 16000
	case OpusFullband48k:
		return 48000
	default:
		return 0
	}
}

func (p OpusProfile) FrameSamples() int { return p.SampleRate() / 50 }
func (p OpusProfile) InBandFEC() bool   { return p == OpusWideband16k }

var ErrOpusFrame = errors.New("invalid CLP Opus frame")

// OpusEncoder encodes one 20 ms mono frame in the negotiated Opus profile.
type OpusEncoder struct {
	codec   *opus.Encoder
	profile OpusProfile
}

func NewOpusEncoder() (*OpusEncoder, error) {
	return NewOpusEncoderForProfile(OpusWideband16k)
}

func NewOpusEncoderForProfile(profile OpusProfile) (*OpusEncoder, error) {
	if profile.SampleRate() == 0 {
		return nil, ErrOpusFrame
	}
	bitrate := 24000
	if profile == OpusFullband48k {
		bitrate = 64000
	}
	codec, err := opus.NewEncoder(
		opus.WithSampleRate(48000),
		opus.WithChannels(1),
		opus.WithBitrate(bitrate),
		opus.WithComplexity(5),
		opus.WithApplication(opus.ApplicationVoIP),
		opus.WithVBR(true),
		opus.WithConstrainedVBR(true),
		opus.WithInBandFEC(profile.InBandFEC()),
	)
	if err != nil {
		return nil, err
	}
	if profile == OpusWideband16k {
		if err := codec.SetLossRate(5); err != nil {
			return nil, err
		}
	}
	return &OpusEncoder{codec: codec, profile: profile}, nil
}

func (e *OpusEncoder) EncodePCM16LE(pcm []byte) ([]byte, error) {
	if e == nil || e.codec == nil || len(pcm) != e.profile.FrameSamples()*2 {
		return nil, ErrOpusFrame
	}
	packet := make([]byte, opusMaxPacket)
	if e.profile == OpusFullband48k {
		n, err := e.codec.Encode(pcm, packet)
		if err != nil {
			return nil, err
		}
		return packet[:n], nil
	}
	samples := make([]int16, e.profile.FrameSamples())
	for i := range samples {
		samples[i] = int16(binary.LittleEndian.Uint16(pcm[2*i:]))
	}
	n, err := e.codec.EncodeSILK(samples, opus.BandwidthWideband, packet)
	if err != nil {
		return nil, err
	}
	return packet[:n], nil
}

func (e *OpusEncoder) SetBitrate(bps int) error {
	if e == nil || e.codec == nil {
		return ErrOpusFrame
	}
	return e.codec.SetBitrate(bps)
}

// SetLossRate hints the expected packet loss percentage to Opus so it can
// spend bits on more resilient encoding when the network is lossy.
func (e *OpusEncoder) SetLossRate(percent int) error {
	if e == nil || e.codec == nil || percent < 0 || percent > 100 {
		return ErrOpusFrame
	}
	return e.codec.SetLossRate(percent)
}

func (e *OpusEncoder) SetInBandFEC(enabled bool) error {
	if e == nil || e.codec == nil {
		return ErrOpusFrame
	}
	return e.codec.SetInBandFEC(enabled)
}

// OpusDecoder decodes one 20 ms mono packet to PCM16LE.
type OpusDecoder struct {
	codec   opus.Decoder
	profile OpusProfile
}

func NewOpusDecoder() (*OpusDecoder, error) {
	return NewOpusDecoderForProfile(OpusWideband16k)
}

func NewOpusDecoderForProfile(profile OpusProfile) (*OpusDecoder, error) {
	if profile.SampleRate() == 0 {
		return nil, ErrOpusFrame
	}
	codec, err := opus.NewDecoderWithOutput(profile.SampleRate(), 1)
	if err != nil {
		return nil, err
	}
	return &OpusDecoder{codec: codec, profile: profile}, nil
}

func (d *OpusDecoder) Decode(packet []byte) ([]byte, error) {
	return d.decode(packet, false)
}

// DecodeFEC reconstructs the missing 20 ms frame immediately before packet
// from its in-band Opus redundancy, falling back to PLC if none is present.
func (d *OpusDecoder) DecodeFEC(packet []byte) ([]byte, error) {
	return d.decode(packet, true)
}

func (d *OpusDecoder) decode(packet []byte, fec bool) ([]byte, error) {
	if d == nil || len(packet) == 0 || len(packet) > opusMaxPacket {
		return nil, ErrOpusFrame
	}
	samples := make([]int16, d.profile.FrameSamples())
	var n int
	var err error
	if fec {
		n, err = d.codec.DecodeToInt16FEC(packet, samples)
	} else {
		n, err = d.codec.DecodeToInt16(packet, samples)
	}
	if err != nil {
		return nil, err
	}
	if n != d.profile.FrameSamples() {
		return nil, ErrOpusFrame
	}
	pcm := make([]byte, len(samples)*2)
	for i, sample := range samples {
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(sample))
	}
	return pcm, nil
}

// Conceal returns one decoder-generated packet-loss concealment frame.
func (d *OpusDecoder) Conceal() ([]byte, error) {
	if d == nil {
		return nil, ErrOpusFrame
	}
	if d.profile.SampleRate() == 0 {
		return nil, ErrOpusFrame
	}
	samples := make([]int16, d.profile.FrameSamples())
	if err := d.codec.DecodePLC(samples); err != nil {
		return nil, err
	}
	pcm := make([]byte, len(samples)*2)
	for i, sample := range samples {
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(sample))
	}
	return pcm, nil
}

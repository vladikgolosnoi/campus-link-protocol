package audio

import (
	"encoding/binary"
	"math"
	"testing"
)

func TestOpus16kVoiceRoundTripAndConcealment(t *testing.T) {
	encoder, err := NewOpusEncoder()
	if err != nil {
		t.Fatal(err)
	}
	decoder, err := NewOpusDecoder()
	if err != nil {
		t.Fatal(err)
	}

	pcm := make([]byte, opusPCMBytes)
	for i := 0; i < opusFrameSamples; i++ {
		// A quiet deterministic 440 Hz tone at 16 kHz.
		sample := int16(2500 * math.Sin(2*math.Pi*440*float64(i)/16000))
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(sample))
	}
	packet, err := encoder.EncodePCM16LE(pcm)
	if err != nil {
		t.Fatal(err)
	}
	if len(packet) == 0 || len(packet) >= len(pcm) {
		t.Fatalf("Opus packet size %d did not compress the %d-byte PCM frame", len(packet), len(pcm))
	}
	decoded, err := decoder.Decode(packet)
	if err != nil {
		t.Fatal(err)
	}
	if len(decoded) != opusPCMBytes {
		t.Fatalf("decoded frame size = %d, want %d", len(decoded), opusPCMBytes)
	}
	concealed, err := decoder.Conceal()
	if err != nil {
		t.Fatal(err)
	}
	if len(concealed) != opusPCMBytes {
		t.Fatalf("concealed frame size = %d, want %d", len(concealed), opusPCMBytes)
	}
}

func TestOpus48kFullbandProfileRoundTrip(t *testing.T) {
	encoder, err := NewOpusEncoderForProfile(OpusFullband48k)
	if err != nil {
		t.Fatal(err)
	}
	decoder, err := NewOpusDecoderForProfile(OpusFullband48k)
	if err != nil {
		t.Fatal(err)
	}
	pcm := make([]byte, OpusFullband48k.FrameSamples()*2)
	for i := 0; i < OpusFullband48k.FrameSamples(); i++ {
		sample := int16(4000 * math.Sin(2*math.Pi*1000*float64(i)/float64(OpusFullband48k.SampleRate())))
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(sample))
	}
	packet, err := encoder.EncodePCM16LE(pcm)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decoder.Decode(packet)
	if err != nil {
		t.Fatal(err)
	}
	wantPCMBytes := OpusFullband48k.FrameSamples() * 2
	if len(decoded) != wantPCMBytes {
		t.Fatalf("decoded 48 kHz frame size = %d, want %d", len(decoded), wantPCMBytes)
	}
	if _, err := NewOpusEncoderForProfile(0); err == nil {
		t.Fatal("accepted an unknown Opus profile")
	}
}

func TestOpusEncoderAcceptsBoundedLossEstimate(t *testing.T) {
	encoder, err := NewOpusEncoder()
	if err != nil {
		t.Fatal(err)
	}
	for _, percent := range []int{0, 6, 25, 100} {
		if err := encoder.SetLossRate(percent); err != nil {
			t.Errorf("SetLossRate(%d): %v", percent, err)
		}
	}
	if err := encoder.SetLossRate(101); err == nil {
		t.Fatal("SetLossRate(101) unexpectedly succeeded")
	}
}

func TestOpusRuntimeBitrateControlsTheSILKEncoder(t *testing.T) {
	encoder, err := NewOpusEncoder()
	if err != nil {
		t.Fatal(err)
	}
	pcm := make([]byte, opusPCMBytes)
	for i := 0; i < opusFrameSamples; i++ {
		sample := int16(9000*math.Sin(2*math.Pi*440*float64(i)/16000) + 2500*math.Sin(2*math.Pi*1700*float64(i)/16000))
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(sample))
	}
	averagePacketSize := func(bitrate int) float64 {
		if err := encoder.SetBitrate(bitrate); err != nil {
			t.Fatal(err)
		}
		var bytes int
		const frames = 20
		for i := 0; i < frames; i++ {
			packet, err := encoder.EncodePCM16LE(pcm)
			if err != nil {
				t.Fatal(err)
			}
			if i >= 5 {
				bytes += len(packet)
			}
		}
		return float64(bytes) / (frames - 5)
	}
	low := averagePacketSize(8000)
	high := averagePacketSize(40000)
	if high <= low*1.5 {
		t.Fatalf("runtime SILK bitrate change had little effect: 8 kbit/s avg %.1f bytes, 40 kbit/s avg %.1f bytes", low, high)
	}
}

func TestOpusInBandFECRecoversTheFrameBeforeTheReceivedPacket(t *testing.T) {
	encoder, err := NewOpusEncoder()
	if err != nil {
		t.Fatal(err)
	}
	if err := encoder.SetLossRate(0); err != nil {
		t.Fatal(err)
	}
	packets := make([][]byte, 3)
	for frame := range packets {
		if frame == 1 {
			if err := encoder.SetLossRate(30); err != nil {
				t.Fatal(err)
			}
		}
		pcm := make([]byte, opusPCMBytes)
		for i := 0; i < opusFrameSamples; i++ {
			sample := int16(7000 * math.Sin(2*math.Pi*440*float64(frame*opusFrameSamples+i)/16000))
			binary.LittleEndian.PutUint16(pcm[2*i:], uint16(sample))
		}
		packets[frame], err = encoder.EncodePCM16LE(pcm)
		if err != nil {
			t.Fatalf("encode frame %d: %v", frame, err)
		}
	}

	reference, err := NewOpusDecoder()
	if err != nil {
		t.Fatal(err)
	}
	referenceFrames := make([][]byte, len(packets))
	for i, packet := range packets {
		referenceFrames[i], err = reference.Decode(packet)
		if err != nil {
			t.Fatalf("decode reference frame %d: %v", i, err)
		}
	}

	recovery, err := NewOpusDecoder()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := recovery.Decode(packets[0]); err != nil {
		t.Fatal(err)
	}
	recovered, err := recovery.DecodeFEC(packets[2])
	if err != nil {
		t.Fatalf("decode FEC frame: %v", err)
	}
	if _, err := recovery.Decode(packets[2]); err != nil {
		t.Fatalf("decode current frame after FEC: %v", err)
	}
	if len(recovered) != opusPCMBytes {
		t.Fatalf("recovered frame length = %d, want %d", len(recovered), opusPCMBytes)
	}
	var errorSum uint64
	for i := 0; i < len(recovered); i += 2 {
		got := int16(binary.LittleEndian.Uint16(recovered[i:]))
		want := int16(binary.LittleEndian.Uint16(referenceFrames[1][i:]))
		delta := int(got) - int(want)
		if delta < 0 {
			delta = -delta
		}
		errorSum += uint64(delta)
	}
	meanAbsoluteError := errorSum / opusFrameSamples
	t.Logf("mean absolute error of in-band FEC reconstruction: %d PCM units", meanAbsoluteError)
	if meanAbsoluteError > 12000 {
		t.Fatalf("in-band FEC output did not approximate the missing frame: mean absolute error %d", meanAbsoluteError)
	}
}

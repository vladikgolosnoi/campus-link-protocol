package wire

import "testing"

func TestHelloRoundTripAndRejectIncompatibleProfile(t *testing.T) {
	want := Hello{AudioCodec: AudioOpus16k, SampleRate: 16000, Channels: 1, FrameDurationMS: 20, ReliableOrderedData: true, AudioFeedback: true, AudioInBandFEC: true, VideoJPEG: true, VideoVP8: true}
	b, err := want.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseHello(b)
	if err != nil || got != want {
		t.Fatalf("ParseHello() = %#v, %v; want %#v", got, err, want)
	}
	b[6] = 0x1f // 8000 Hz is not in this client's supported profile.
	b[7] = 0x40
	if _, err := ParseHello(b); err == nil {
		t.Fatal("accepted an incompatible sample rate")
	}
	fullband := Hello{AudioCodec: AudioOpus48k, SampleRate: 48000, Channels: 1, FrameDurationMS: 20, ReliableOrderedData: true, AudioFeedback: true, AudioInBandFEC: true}
	fullbandBytes, err := fullband.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ParseHello(fullbandBytes); err != nil || got != fullband {
		t.Fatalf("fullband ParseHello() = %#v, %v; want %#v", got, err, fullband)
	}
	fullband.AudioCodec = AudioOpus16k // 16 kHz codec ID cannot claim 48 kHz.
	if _, err := fullband.MarshalBinary(); err == nil {
		t.Fatal("accepted a mismatched codec/sample-rate pair")
	}
}

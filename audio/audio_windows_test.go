//go:build windows

package audio

import (
	"context"
	"os"
	"testing"
	"time"
	"unsafe"
)

func TestWaveDeviceCapabilityStructureSizes(t *testing.T) {
	if got := unsafe.Sizeof(waveInCaps{}); got != 80 {
		t.Fatalf("WAVEINCAPSW size = %d, want 80", got)
	}
	if got := unsafe.Sizeof(waveOutCaps{}); got != 84 {
		t.Fatalf("WAVEOUTCAPSW size = %d, want 84", got)
	}
}

func TestSelectedOutputDevicesOpenAtCLPProfiles(t *testing.T) {
	if os.Getenv("CLP_TEST_AUDIO_DEVICES") != "1" {
		t.Skip("set CLP_TEST_AUDIO_DEVICES=1 to open local output devices without playing audio")
	}
	devices, err := Devices()
	if err != nil {
		t.Fatal(err)
	}
	for _, device := range devices {
		if device.Direction != "output" || device.Index < 0 {
			continue
		}
		for _, sampleRate := range []int{16000, 48000} {
			player, err := NewPlayerAtSampleRate(device.Index, sampleRate)
			if err != nil {
				t.Errorf("open output device %d (%s) at %d Hz: %v", device.Index, device.Name, sampleRate, err)
				continue
			}
			if err := player.Close(); err != nil {
				t.Errorf("close output device %d (%s) at %d Hz: %v", device.Index, device.Name, sampleRate, err)
			}
		}
	}
}

func TestSelectedMicrophoneCapturesBothCLPProfiles(t *testing.T) {
	if os.Getenv("CLP_TEST_AUDIO_CAPTURE") != "1" {
		t.Skip("set CLP_TEST_AUDIO_CAPTURE=1 to capture one local microphone frame per profile")
	}
	for _, sampleRate := range []int{16000, 48000} {
		name := "16kHz"
		if sampleRate == 48000 {
			name = "48kHz"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			frames := make(chan []byte, 1)
			errCh := make(chan error, 1)
			go func() { errCh <- CaptureAtSampleRate(ctx, frames, -1, sampleRate) }()
			select {
			case frame := <-frames:
				if want := sampleRate / 50 * 2; len(frame) != want {
					t.Fatalf("captured %d bytes at %d Hz, want %d", len(frame), sampleRate, want)
				}
			case err := <-errCh:
				if err == nil {
					t.Fatal("capture stopped before returning a frame")
				}
				t.Fatalf("capture at %d Hz: %v", sampleRate, err)
			case <-time.After(3 * time.Second):
				t.Fatalf("no microphone frame arrived at %d Hz", sampleRate)
			}
			cancel()
			select {
			case err := <-errCh:
				if err != nil {
					t.Fatalf("stop capture at %d Hz: %v", sampleRate, err)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("capture at %d Hz did not stop after cancellation", sampleRate)
			}
		})
	}
}

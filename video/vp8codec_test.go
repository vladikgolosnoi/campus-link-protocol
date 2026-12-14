package video

import (
	"image"
	"image/color"
	"testing"
)

func TestVP8EncoderDecoderKeyAndInterFrames(t *testing.T) {
	var encoder VP8Encoder
	decoder := NewVP8Decoder()
	for i := 0; i < 4; i++ {
		img := image.NewRGBA(image.Rect(0, 0, 160, 90))
		for y := 0; y < 90; y++ {
			for x := 0; x < 160; x++ {
				img.SetRGBA(x, y, color.RGBA{R: uint8(x + i*7), G: uint8(y * 2), B: uint8(x / 2), A: 255})
			}
		}
		frame, width, height, err := encoder.Encode(img, false)
		if err != nil {
			t.Fatalf("encode frame %d: %v", i, err)
		}
		if len(frame) == 0 || width != 160 || height != 90 {
			t.Fatalf("frame %d has size %d and dimensions %dx%d", i, len(frame), width, height)
		}
		isKeyFrame := frame[0]&1 == 0
		if isKeyFrame != (i == 0) {
			t.Fatalf("frame %d keyframe=%v", i, isKeyFrame)
		}
		decoded, err := decoder.Decode(frame)
		if err != nil {
			t.Fatalf("decode frame %d: %v", i, err)
		}
		if decoded == nil || decoded.Bounds().Dx() != 160 || decoded.Bounds().Dy() != 90 {
			t.Fatalf("frame %d decoded to %v", i, decoded)
		}
	}
}

func TestVP8EncoderResetsPredictionState(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 64, 48))
	var encoder VP8Encoder
	if _, _, _, err := encoder.Encode(img, false); err != nil {
		t.Fatal(err)
	}
	encoder.Reset()
	frame, _, _, err := encoder.Encode(img, false)
	if err != nil {
		t.Fatal(err)
	}
	if frame[0]&1 != 0 {
		t.Fatal("first frame after reset was not a VP8 keyframe")
	}
}

func TestVP8EncoderChangesResolutionWithKeyframe(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 320, 180))
	var encoder VP8Encoder
	decoder := NewVP8Decoder()
	first, width, height, err := encoder.EncodeWithProfile(img, false, 160, 90, 40)
	if err != nil || width != 160 || height != 90 || first[0]&1 != 0 {
		t.Fatalf("low-bandwidth frame = %dx%d key=%v err=%v", width, height, len(first) != 0 && first[0]&1 == 0, err)
	}
	if got, err := decoder.Decode(first); err != nil || got.Bounds().Dx() != 160 || got.Bounds().Dy() != 90 {
		t.Fatalf("decode low-bandwidth frame: dimensions=%v err=%v", got.Bounds(), err)
	}
	second, width, height, err := encoder.EncodeWithProfile(img, false, 240, 135, 55)
	if err != nil || width != 238 || height != 134 || second[0]&1 != 0 {
		t.Fatalf("recovered frame = %dx%d key=%v err=%v", width, height, len(second) != 0 && second[0]&1 == 0, err)
	}
	if got, err := decoder.Decode(second); err != nil || got.Bounds().Dx() != 238 || got.Bounds().Dy() != 134 {
		t.Fatalf("decode changed-resolution keyframe: dimensions=%v err=%v", got.Bounds(), err)
	}
}

func TestVP8StreamDecoderReordersAndRecoversAtKeyFrame(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 64, 48))
	var encoder VP8Encoder
	frames := make([][]byte, 4)
	for i := range frames {
		img.SetRGBA(i, i, color.RGBA{R: uint8(i * 30), A: 255})
		frame, _, _, err := encoder.Encode(img, i == 3)
		if err != nil {
			t.Fatal(err)
		}
		frames[i] = append([]byte(nil), frame...)
	}
	var stream VP8StreamDecoder
	if got, ok, err := stream.Push(0, frames[0]); err != nil || !ok || got == nil {
		t.Fatalf("keyframe 0: got=%v ok=%v err=%v", got, ok, err)
	}
	if got, ok, err := stream.Push(2, frames[2]); err != nil || ok || got != nil {
		t.Fatalf("out-of-order inter frame was rendered early: got=%v ok=%v err=%v", got, ok, err)
	}
	if got, ok, err := stream.Push(1, frames[1]); err != nil || !ok || got == nil {
		t.Fatalf("reordered frames did not decode through frame 2: got=%v ok=%v err=%v", got, ok, err)
	}
	// Frame 3 is a keyframe; it can reset the reference chain after any gap.
	if got, ok, err := stream.Push(8, frames[3]); err != nil || !ok || got == nil {
		t.Fatalf("recovery keyframe: got=%v ok=%v err=%v", got, ok, err)
	}
}

package video

import (
	"bytes"
	"image/jpeg"
	"testing"

	"github.com/shibukawa/hwcamera"
)

func TestCameraFrameJPEG(t *testing.T) {
	const width, height = 16, 12
	pixels := make([]byte, width*height*4)
	for i := 0; i < len(pixels); i += 4 {
		pixels[i], pixels[i+1], pixels[i+2], pixels[i+3] = 45, 130, 220, 255
	}
	frame := &hwcamera.Frame{
		Width: width, Height: height, Format: hwcamera.RGBA,
		Planes: [][]byte{pixels}, Strides: []int{width * 4},
	}
	encoded, gotWidth, gotHeight, err := cameraFrameJPEG(frame)
	if err != nil {
		t.Fatal(err)
	}
	if gotWidth != width || gotHeight != height {
		t.Fatalf("camera frame dimensions = %dx%d, want %dx%d", gotWidth, gotHeight, width, height)
	}
	decoded, err := jpeg.Decode(bytes.NewReader(encoded))
	if err != nil {
		t.Fatalf("camera frame is not a JPEG: %v", err)
	}
	if decoded.Bounds().Dx() != width || decoded.Bounds().Dy() != height {
		t.Fatalf("decoded dimensions = %v, want %dx%d", decoded.Bounds(), width, height)
	}
}

func TestCameraFrameJPEGRejectsInvalidPlane(t *testing.T) {
	frame := &hwcamera.Frame{
		Width: 16, Height: 12, Format: hwcamera.RGBA,
		Planes: [][]byte{make([]byte, 12)}, Strides: []int{64},
	}
	if _, _, _, err := cameraFrameJPEG(frame); err == nil {
		t.Fatal("cameraFrameJPEG() accepted a truncated pixel plane")
	}
}

package video

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/jpeg"

	"github.com/kbinani/screenshot"
)

const (
	screenWidthMax  = 960
	screenHeightMax = 540
	videoFrameMax   = 55 << 10
)

var ErrScreenCapture = errors.New("screen capture unavailable")

// CaptureScreenJPEG captures only the primary display and bounds the encoded
// frame for low-rate P2P relay paths. Sharing is opt-in in the CLI.
func CaptureScreenJPEG() ([]byte, uint16, uint16, error) {
	img, err := CaptureScreenImage()
	if err != nil {
		return nil, 0, 0, err
	}
	return EncodeJPEGBounded(img)
}

func CaptureScreenImage() (image.Image, error) {
	if screenshot.NumActiveDisplays() == 0 {
		return nil, ErrScreenCapture
	}
	bounds := screenshot.GetDisplayBounds(0)
	img, err := screenshot.CaptureRect(bounds)
	if err != nil {
		return nil, err
	}
	scaled, _, _, err := ScaleImageBounded(img, screenWidthMax, screenHeightMax)
	return scaled, err
}

func EncodeJPEGBounded(img image.Image) ([]byte, uint16, uint16, error) {
	small, width, height, err := ScaleImageBounded(img, screenWidthMax, screenHeightMax)
	if err != nil {
		return nil, 0, 0, err
	}
	for _, quality := range []int{45, 35, 25, 18} {
		var out bytes.Buffer
		if err := jpeg.Encode(&out, small, &jpeg.Options{Quality: quality}); err != nil {
			return nil, 0, 0, err
		}
		if out.Len() <= videoFrameMax {
			return out.Bytes(), uint16(width), uint16(height), nil
		}
	}
	return nil, 0, 0, errors.New("JPEG screen frame exceeds 55 KiB at minimum quality")
}

func ScaleImageBounded(img image.Image, maxWidth, maxHeight int) (*image.RGBA, int, int, error) {
	if img == nil {
		return nil, 0, 0, ErrScreenCapture
	}
	width, height := img.Bounds().Dx(), img.Bounds().Dy()
	if width <= 0 || height <= 0 || maxWidth <= 0 || maxHeight <= 0 {
		return nil, 0, 0, ErrScreenCapture
	}
	scale := 1.0
	if width > maxWidth {
		scale = float64(maxWidth) / float64(width)
	}
	if sh := float64(maxHeight) / float64(height); sh < scale {
		scale = sh
	}
	width, height = max(1, int(float64(width)*scale)), max(1, int(float64(height)*scale))
	small := image.NewRGBA(image.Rect(0, 0, width, height))
	source := img.Bounds()
	for y := 0; y < height; y++ {
		sy := source.Min.Y + y*source.Dy()/height
		for x := 0; x < width; x++ {
			sx := source.Min.X + x*source.Dx()/width
			small.Set(x, y, img.At(sx, sy))
		}
	}
	return small, width, height, nil
}

// TestPatternJPEG creates a synthetic animated frame without accessing the
// camera or desktop. It is intended for transport and viewer diagnostics.
func TestPatternJPEG(frameID uint32) ([]byte, uint16, uint16, error) {
	img := TestPatternImage(frameID)
	return EncodeJPEGBounded(img)
}

func TestPatternImage(frameID uint32) image.Image {
	const width, height = 640, 360
	colors := [8][3]uint8{{235, 235, 235}, {235, 235, 16}, {16, 235, 235}, {16, 235, 16}, {235, 16, 235}, {235, 16, 16}, {16, 16, 235}, {16, 16, 16}}
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			bar := min(7, x*8/width)
			if y > height*3/4 {
				bar = min(7, (x+int(frameID%8)*width/8)*8/width)
			}
			c := colors[bar]
			img.SetRGBA(x, y, color.RGBA{R: c[0], G: c[1], B: c[2], A: 255})
		}
	}
	marker := int(frameID % uint32(width))
	for y := 0; y < height; y++ {
		for dx := -2; dx <= 2; dx++ {
			x := marker + dx
			if x >= 0 && x < width {
				img.SetRGBA(x, y, color.RGBA{R: 255, G: 255, B: 255, A: 255})
			}
		}
	}
	return img
}

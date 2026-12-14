package video

import (
	"errors"
	"image"
	"image/color"

	"github.com/gen2brain/vpx/vp8"
)

const (
	vp8MaxWidth          = 640
	vp8MaxHeight         = 360
	vp8KeyFramePeriod    = 30
	vp8FrameAreaLimit    = vp8MaxWidth * vp8MaxHeight
	vp8PendingBytesLimit = 4 << 20
)

var ErrVP8Frame = errors.New("invalid CLP VP8 frame")

// VP8Encoder keeps prediction state between frames. Call Encode with forceKey
// after a receiver reports loss or when beginning a new stream.
type VP8Encoder struct {
	codec       vp8.Encoder
	width       int
	height      int
	frameNumber uint32
}

func (e *VP8Encoder) Encode(img image.Image, forceKey bool) ([]byte, uint16, uint16, error) {
	return e.EncodeWithProfile(img, forceKey, vp8MaxWidth, vp8MaxHeight, 65)
}

// EncodeWithProfile bounds resolution and quantizer quality for the current
// path estimate. A dimension change starts a new keyframe reference chain.
func (e *VP8Encoder) EncodeWithProfile(img image.Image, forceKey bool, maxWidth, maxHeight, quality int) ([]byte, uint16, uint16, error) {
	maxWidth, maxHeight = clampVP8Dimensions(maxWidth, maxHeight)
	quality = max(20, min(80, quality))
	picture, err := imageToI420(img, maxWidth, maxHeight)
	if err != nil {
		return nil, 0, 0, err
	}
	key := forceKey || e.frameNumber == 0 || picture.Width != e.width || picture.Height != e.height || e.frameNumber%vp8KeyFramePeriod == 0
	var frame []byte
	if key {
		frame, err = e.codec.Encode(picture, vp8.EncodeOptions{Quality: quality, Method: 6, Threads: 1})
	} else {
		frame, err = e.codec.EncodeInter(picture, vp8.EncodeOptions{Quality: quality, Method: 6, Threads: 1})
	}
	if err != nil {
		return nil, 0, 0, err
	}
	e.width, e.height = picture.Width, picture.Height
	e.frameNumber++
	return frame, uint16(picture.Width), uint16(picture.Height), nil
}

func clampVP8Dimensions(width, height int) (int, int) {
	width = max(2, min(vp8MaxWidth, width)) &^ 1
	height = max(2, min(vp8MaxHeight, height)) &^ 1
	return width, height
}

func (e *VP8Encoder) Reset() {
	*e = VP8Encoder{}
}

type VP8Decoder struct {
	codec vp8.Decoder
}

// VP8StreamDecoder orders completed frames and discards dependent frames until
// it can re-synchronize at a keyframe after packet loss.
type VP8StreamDecoder struct {
	codec        VP8Decoder
	initialized  bool
	next         uint32
	pending      map[uint32][]byte
	pendingBytes int
}

func (s *VP8StreamDecoder) Push(frameID uint32, frame []byte) (image.Image, bool, error) {
	if len(frame) == 0 || len(frame) > 2<<20 {
		return nil, false, ErrVP8Frame
	}
	keyframe := frame[0]&1 == 0
	if keyframe {
		if s.initialized && frameID < s.next {
			return nil, false, nil
		}
		s.codec.Reset()
		s.pending = make(map[uint32][]byte)
		s.pendingBytes = 0
		s.initialized = true
		s.next = frameID
	}
	if !s.initialized || frameID < s.next {
		return nil, false, nil
	}
	if frameID > s.next {
		if _, duplicate := s.pending[frameID]; duplicate {
			return nil, false, nil
		}
		if len(s.pending) < vp8KeyFramePeriod && len(frame) <= vp8PendingBytesLimit-s.pendingBytes {
			s.pending[frameID] = append([]byte(nil), frame...)
			s.pendingBytes += len(frame)
		}
		return nil, false, nil
	}
	var latest image.Image
	for {
		decoded, err := s.codec.Decode(frame)
		if err != nil {
			s.codec.Reset()
			s.pending = make(map[uint32][]byte)
			s.pendingBytes = 0
			s.initialized = false
			return nil, false, err
		}
		if decoded != nil {
			latest = decoded
		}
		s.next++
		var exists bool
		frame, exists = s.pending[s.next]
		if !exists {
			delete(s.pending, s.next)
			break
		}
		delete(s.pending, s.next)
		s.pendingBytes -= len(frame)
	}
	return latest, latest != nil, nil
}

func (s *VP8StreamDecoder) Reset() {
	*s = VP8StreamDecoder{}
}

func NewVP8Decoder() *VP8Decoder {
	return &VP8Decoder{codec: vp8.Decoder{FrameSizeLimit: vp8FrameAreaLimit, Threads: 1}}
}

func (d *VP8Decoder) Reset() {
	if d != nil {
		d.codec = vp8.Decoder{FrameSizeLimit: vp8FrameAreaLimit, Threads: 1}
	}
}

func (d *VP8Decoder) Decode(frame []byte) (image.Image, error) {
	if d == nil || len(frame) == 0 || len(frame) > 2<<20 {
		return nil, ErrVP8Frame
	}
	picture, err := d.codec.DecodeFrame(frame)
	if err != nil {
		return nil, err
	}
	if picture == nil { // Valid VP8 frames may update references without display.
		return nil, nil
	}
	if picture.Width <= 0 || picture.Height <= 0 || picture.Width > vp8MaxWidth || picture.Height > vp8MaxHeight || picture.Width*picture.Height > vp8FrameAreaLimit {
		return nil, ErrVP8Frame
	}
	out := image.NewRGBA(image.Rect(0, 0, picture.Width, picture.Height))
	for y := 0; y < picture.Height; y++ {
		for x := 0; x < picture.Width; x++ {
			c := color.YCbCr{Y: picture.Y[y*picture.YStride+x], Cb: picture.U[(y/2)*picture.UVStride+x/2], Cr: picture.V[(y/2)*picture.UVStride+x/2]}
			out.SetRGBA(x, y, color.RGBAModel.Convert(c).(color.RGBA))
		}
	}
	return out, nil
}

func imageToI420(src image.Image, maxWidth, maxHeight int) (*vp8.Picture, error) {
	if src == nil {
		return nil, ErrVP8Frame
	}
	bounds := src.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	if width <= 0 || height <= 0 {
		return nil, ErrVP8Frame
	}
	scale := 1.0
	if float64(maxWidth)/float64(width) < scale {
		scale = float64(maxWidth) / float64(width)
	}
	if float64(maxHeight)/float64(height) < scale {
		scale = float64(maxHeight) / float64(height)
	}
	width, height = max(2, int(float64(width)*scale)), max(2, int(float64(height)*scale))
	width &^= 1
	height &^= 1
	yPlane := make([]byte, width*height)
	uvStride := width / 2
	uPlane, vPlane := make([]byte, uvStride*(height/2)), make([]byte, uvStride*(height/2))
	for y := 0; y < height; y++ {
		sy := bounds.Min.Y + y*bounds.Dy()/height
		for x := 0; x < width; x++ {
			sx := bounds.Min.X + x*bounds.Dx()/width
			r, g, b, _ := src.At(sx, sy).RGBA()
			yv, _, _ := color.RGBToYCbCr(uint8(r>>8), uint8(g>>8), uint8(b>>8))
			yPlane[y*width+x] = yv
		}
	}
	for y := 0; y < height; y += 2 {
		sy0 := bounds.Min.Y + y*bounds.Dy()/height
		sy1 := bounds.Min.Y + (y+1)*bounds.Dy()/height
		for x := 0; x < width; x += 2 {
			sx0 := bounds.Min.X + x*bounds.Dx()/width
			sx1 := bounds.Min.X + (x+1)*bounds.Dx()/width
			var cb, cr uint32
			for _, sy := range [...]int{sy0, sy1} {
				for _, sx := range [...]int{sx0, sx1} {
					r, g, b, _ := src.At(sx, sy).RGBA()
					_, u, v := color.RGBToYCbCr(uint8(r>>8), uint8(g>>8), uint8(b>>8))
					cb += uint32(u)
					cr += uint32(v)
				}
			}
			index := (y/2)*uvStride + x/2
			uPlane[index], vPlane[index] = uint8(cb/4), uint8(cr/4)
		}
	}
	return &vp8.Picture{Y: yPlane, U: uPlane, V: vPlane, YStride: width, UVStride: uvStride, Width: width, Height: height}, nil
}

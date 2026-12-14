package video

import (
	"bytes"
	"errors"
	"image/jpeg"
)

var ErrJPEGFrame = errors.New("invalid CLP JPEG frame")

func ValidateJPEGFrame(data []byte, width, height uint16) error {
	if len(data) == 0 || len(data) > 2<<20 || width == 0 || height == 0 || width > 1280 || height > 720 {
		return ErrJPEGFrame
	}
	config, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil || config.Width != int(width) || config.Height != int(height) {
		return ErrJPEGFrame
	}
	return nil
}

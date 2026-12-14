package video

import (
	"context"
	"errors"
	"fmt"
	"image"
	"sync"
	"time"

	"github.com/shibukawa/hwcamera"
)

var ErrCameraCapture = errors.New("camera capture unavailable")

type Camera struct {
	ID      string
	Name    string
	Backend string
}

type CameraFrame struct {
	Image  image.Image
	Width  uint16
	Height uint16
}

// Cameras lists devices exposed by the current operating system's native
// camera API. On Windows this uses Media Foundation, including modern UVC
// cameras that are not exposed through legacy Video for Windows.
func Cameras() ([]Camera, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	devices, err := hwcamera.Devices(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Camera, 0, len(devices))
	for _, device := range devices {
		out = append(out, Camera{ID: device.ID, Name: device.Name, Backend: device.Backend})
	}
	return out, nil
}

// CameraCapture continuously drains the native camera and retains only the
// newest bounded RGB frame so slow relay paths do not build a capture queue.
type CameraCapture struct {
	camera   *hwcamera.Camera
	ctx      context.Context
	cancel   context.CancelFunc
	frames   chan CameraFrame
	errs     chan error
	done     chan struct{}
	once     sync.Once
	closeErr error
}

func OpenCamera(parent context.Context, id string) (*CameraCapture, error) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	device, err := hwcamera.Open(ctx, id,
		hwcamera.WithSize(screenWidthMax, screenHeightMax),
		hwcamera.WithFrameRate(15),
		hwcamera.WithFormat(hwcamera.RGBA),
	)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("%w: %v", ErrCameraCapture, err)
	}
	capture := &CameraCapture{
		camera: device,
		ctx:    ctx,
		cancel: cancel,
		frames: make(chan CameraFrame, 1),
		errs:   make(chan error, 1),
		done:   make(chan struct{}),
	}
	go capture.readLoop()
	return capture, nil
}

func (c *CameraCapture) readLoop() {
	defer close(c.done)
	defer close(c.frames)
	var lastEncoded time.Time
	for {
		frame, err := c.camera.Read(c.ctx)
		if err != nil {
			if c.ctx.Err() == nil {
				select {
				case c.errs <- fmt.Errorf("read camera frame: %w", err):
				default:
				}
			}
			return
		}
		if time.Since(lastEncoded) < 66*time.Millisecond {
			frame.Release()
			continue
		}
		img, width, height, encodeErr := cameraFrameImage(frame)
		frame.Release()
		if encodeErr != nil {
			select {
			case c.errs <- encodeErr:
			default:
			}
			return
		}
		lastEncoded = time.Now()
		latest := CameraFrame{Image: img, Width: width, Height: height}
		select {
		case c.frames <- latest:
		default:
			select {
			case <-c.frames:
			default:
			}
			select {
			case c.frames <- latest:
			default:
			}
		}
	}
}

func cameraFrameJPEG(frame *hwcamera.Frame) ([]byte, uint16, uint16, error) {
	img, _, _, err := cameraFrameImage(frame)
	if err != nil {
		return nil, 0, 0, err
	}
	data, gotWidth, gotHeight, err := EncodeJPEGBounded(img)
	if err != nil {
		return nil, 0, 0, err
	}
	return data, gotWidth, gotHeight, nil
}

func cameraFrameImage(frame *hwcamera.Frame) (image.Image, uint16, uint16, error) {
	if frame == nil || frame.Format != hwcamera.RGBA || frame.Width <= 0 || frame.Height <= 0 || frame.Width > 4096 || frame.Height > 2160 || len(frame.Planes) == 0 || len(frame.Strides) == 0 {
		return nil, 0, 0, ErrCameraCapture
	}
	stride := frame.Strides[0]
	if stride < frame.Width*4 || stride > len(frame.Planes[0]) || frame.Height > len(frame.Planes[0])/stride {
		return nil, 0, 0, ErrCameraCapture
	}
	img := &image.RGBA{
		Pix:    frame.Planes[0],
		Stride: stride,
		Rect:   image.Rect(0, 0, frame.Width, frame.Height),
	}
	scaled, width, height, err := ScaleImageBounded(img, screenWidthMax, screenHeightMax)
	if err != nil {
		return nil, 0, 0, err
	}
	return scaled, uint16(width), uint16(height), nil
}

// Latest returns the newest encoded camera frame without blocking. Intermediate
// frames are intentionally discarded when the sender is slower than capture.
func (c *CameraCapture) Latest() (CameraFrame, bool) {
	select {
	case frame, ok := <-c.frames:
		return frame, ok
	default:
		return CameraFrame{}, false
	}
}

func (c *CameraCapture) Name() string { return c.camera.Info().Name }

func (c *CameraCapture) Err() error {
	select {
	case err := <-c.errs:
		return err
	default:
		return nil
	}
}

func (c *CameraCapture) Close() error {
	c.once.Do(func() {
		c.cancel()
		<-c.done
		c.closeErr = c.camera.Close()
	})
	return c.closeErr
}

//go:build windows

package video

import (
	"bytes"
	"errors"
	"image"
	"image/jpeg"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"github.com/lxn/win"
	"golang.org/x/sys/windows"
)

const (
	wmDestroy = 2
	wmPaint   = 15
	srccopy   = 0x00CC0020
	biRGB     = 0
)

var (
	viewerMu      sync.Mutex
	activeViewer  *RemoteViewer
	className, _  = syscall.UTF16PtrFromString("CLPRemoteVideoWindow")
	stretchDIBits = windows.NewLazySystemDLL("gdi32.dll").NewProc("StretchDIBits")
	loadCursor    = windows.NewLazySystemDLL("user32.dll").NewProc("LoadCursorW")
)

type RemoteViewer struct {
	mu     sync.RWMutex
	hwnd   win.HWND
	width  int
	height int
	bgra   []byte
}

func NewRemoteViewer(title string) (*RemoteViewer, error) {
	v := &RemoteViewer{}
	ready := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		viewerMu.Lock()
		activeViewer = v
		viewerMu.Unlock()
		instance := win.GetModuleHandle(nil)
		cursor, _, _ := loadCursor.Call(0, uintptr(win.IDC_ARROW))
		wc := win.WNDCLASSEX{CbSize: uint32(unsafe.Sizeof(win.WNDCLASSEX{})), Style: win.CS_HREDRAW | win.CS_VREDRAW, LpfnWndProc: windows.NewCallback(remoteViewerProc), HInstance: instance, HCursor: win.HCURSOR(cursor), HbrBackground: win.COLOR_WINDOW + 1, LpszClassName: className}
		if win.RegisterClassEx(&wc) == 0 {
			ready <- errors.New("register CLP video window class failed")
			return
		}
		titlePtr, err := syscall.UTF16PtrFromString(title)
		if err != nil {
			ready <- err
			return
		}
		hwnd := win.CreateWindowEx(0, className, titlePtr, win.WS_OVERLAPPEDWINDOW, win.CW_USEDEFAULT, win.CW_USEDEFAULT, 980, 600, 0, 0, instance, nil)
		if hwnd == 0 {
			ready <- errors.New("create CLP video window failed")
			return
		}
		v.mu.Lock()
		v.hwnd = hwnd
		v.mu.Unlock()
		win.ShowWindow(hwnd, win.SW_SHOW)
		win.UpdateWindow(hwnd)
		ready <- nil
		var msg win.MSG
		for win.GetMessage(&msg, 0, 0, 0) > 0 {
			win.TranslateMessage(&msg)
			win.DispatchMessage(&msg)
		}
		viewerMu.Lock()
		if activeViewer == v {
			activeViewer = nil
		}
		viewerMu.Unlock()
	}()
	if err := <-ready; err != nil {
		return nil, err
	}
	return v, nil
}

func (v *RemoteViewer) UpdateJPEG(data []byte, width, height uint16) error {
	if v == nil {
		return errors.New("invalid CLP video dimensions")
	}
	if err := ValidateJPEGFrame(data, width, height); err != nil {
		return err
	}
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return err
	}
	return v.UpdateImage(img)
}

func (v *RemoteViewer) UpdateImage(img image.Image) error {
	if v == nil || img == nil {
		return errors.New("invalid CLP video image")
	}
	bounds := img.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	if width <= 0 || height <= 0 || width > 1280 || height > 720 {
		return errors.New("invalid CLP video dimensions")
	}
	bgra := make([]byte, int(width)*int(height)*4)
	for y := 0; y < int(height); y++ {
		for x := 0; x < int(width); x++ {
			r, g, b, a := img.At(bounds.Min.X+x, bounds.Min.Y+y).RGBA()
			i := (y*int(width) + x) * 4
			bgra[i], bgra[i+1], bgra[i+2], bgra[i+3] = byte(b>>8), byte(g>>8), byte(r>>8), byte(a>>8)
		}
	}
	v.mu.Lock()
	v.width, v.height, v.bgra = int(width), int(height), bgra
	hwnd := v.hwnd
	v.mu.Unlock()
	if hwnd != 0 {
		win.InvalidateRect(hwnd, nil, false)
	}
	return nil
}

func (v *RemoteViewer) Close() {
	if v == nil {
		return
	}
	v.mu.RLock()
	hwnd := v.hwnd
	v.mu.RUnlock()
	if hwnd != 0 {
		win.PostMessage(hwnd, win.WM_CLOSE, 0, 0)
	}
}

func remoteViewerProc(hwnd win.HWND, message uint32, wParam, lParam uintptr) uintptr {
	viewerMu.Lock()
	v := activeViewer
	viewerMu.Unlock()
	if v == nil {
		return win.DefWindowProc(hwnd, message, wParam, lParam)
	}
	switch message {
	case wmPaint:
		var ps win.PAINTSTRUCT
		dc := win.BeginPaint(hwnd, &ps)
		v.mu.RLock()
		width, height, pixels := v.width, v.height, v.bgra
		if width > 0 && height > 0 && len(pixels) == width*height*4 {
			info := win.BITMAPINFO{BmiHeader: win.BITMAPINFOHEADER{BiSize: uint32(unsafe.Sizeof(win.BITMAPINFOHEADER{})), BiWidth: int32(width), BiHeight: -int32(height), BiPlanes: 1, BiBitCount: 32, BiCompression: biRGB, BiSizeImage: uint32(len(pixels))}}
			var rect win.RECT
			win.GetClientRect(hwnd, &rect)
			stretchDIBits.Call(uintptr(dc), 0, 0, uintptr(rect.Right), uintptr(rect.Bottom), 0, 0, uintptr(width), uintptr(height), uintptr(unsafe.Pointer(&pixels[0])), uintptr(unsafe.Pointer(&info)), win.DIB_RGB_COLORS, srccopy)
		}
		v.mu.RUnlock()
		win.EndPaint(hwnd, &ps)
		return 0
	case wmDestroy:
		v.mu.Lock()
		v.hwnd = 0
		v.mu.Unlock()
		win.PostQuitMessage(0)
		return 0
	}
	return win.DefWindowProc(hwnd, message, wParam, lParam)
}

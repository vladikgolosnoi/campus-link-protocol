//go:build windows

package audio

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"
)

const (
	formatPCM       = 1
	waveMapper      = ^uint32(0)
	callbackNull    = 0
	headerDone      = 1
	frameRate       = 16000
	frameSamples    = 320 // 20 ms at 16 kHz.
	frameBytes      = frameSamples * 2
	waveHeaderBytes = unsafe.Sizeof(waveHeader{})
)

type waveFormat struct {
	FormatTag      uint16
	Channels       uint16
	SamplesPerSec  uint32
	AvgBytesPerSec uint32
	BlockAlign     uint16
	BitsPerSample  uint16
	ExtraSize      uint16
}

type waveHeader struct {
	Data          uintptr
	BufferLength  uint32
	BytesRecorded uint32
	User          uintptr
	Flags         uint32
	Loops         uint32
	Next          uintptr
	Reserved      uintptr
}

type waveInCaps struct {
	ManufacturerID uint16
	ProductID      uint16
	DriverVersion  uint32
	ProductName    [32]uint16
	Formats        uint32
	Channels       uint16
	Reserved       uint16
}

type waveOutCaps struct {
	ManufacturerID uint16
	ProductID      uint16
	DriverVersion  uint32
	ProductName    [32]uint16
	Formats        uint32
	Channels       uint16
	Reserved       uint16
	Support        uint32
}

type Device struct {
	Direction string
	Index     int
	Name      string
	Channels  int
}

var (
	winmm             = syscall.NewLazyDLL("winmm.dll")
	waveInOpenProc    = winmm.NewProc("waveInOpen")
	waveInCountProc   = winmm.NewProc("waveInGetNumDevs")
	waveInCapsProc    = winmm.NewProc("waveInGetDevCapsW")
	waveInPrepareProc = winmm.NewProc("waveInPrepareHeader")
	waveInAddProc     = winmm.NewProc("waveInAddBuffer")
	waveInStartProc   = winmm.NewProc("waveInStart")
	waveInStopProc    = winmm.NewProc("waveInStop")
	waveInResetProc   = winmm.NewProc("waveInReset")
	waveInCloseProc   = winmm.NewProc("waveInClose")
	waveInUnprepProc  = winmm.NewProc("waveInUnprepareHeader")
	waveOutOpenProc   = winmm.NewProc("waveOutOpen")
	waveOutCountProc  = winmm.NewProc("waveOutGetNumDevs")
	waveOutCapsProc   = winmm.NewProc("waveOutGetDevCapsW")
	waveOutPrepProc   = winmm.NewProc("waveOutPrepareHeader")
	waveOutWriteProc  = winmm.NewProc("waveOutWrite")
	waveOutResetProc  = winmm.NewProc("waveOutReset")
	waveOutCloseProc  = winmm.NewProc("waveOutClose")
	waveOutUnprepProc = winmm.NewProc("waveOutUnprepareHeader")
)

var ErrDevice = errors.New("Windows audio device error")

func pcmFormat() waveFormat {
	return pcmFormatAt(frameRate)
}

func pcmFormatAt(sampleRate int) waveFormat {
	return waveFormat{FormatTag: formatPCM, Channels: 1, SamplesPerSec: uint32(sampleRate),
		AvgBytesPerSec: uint32(sampleRate * 2), BlockAlign: 2, BitsPerSample: 16}
}

func result(name string, r uintptr) error {
	if r == 0 {
		return nil
	}
	return errors.Join(ErrDevice, errors.New(name+" returned MMRESULT "+syscall.Errno(r).Error()))
}

func deviceName(raw [32]uint16) string {
	end := 0
	for end < len(raw) && raw[end] != 0 {
		end++
	}
	return strings.TrimSpace(string(utf16.Decode(raw[:end])))
}

// Devices returns the Windows default mapper and all enumerated input/output
// devices. The mapper entry uses index -1.
func Devices() ([]Device, error) {
	devices := []Device{{Direction: "input", Index: -1, Name: "Windows default input"}, {Direction: "output", Index: -1, Name: "Windows default output"}}
	inputCount, _, _ := waveInCountProc.Call()
	for i := uintptr(0); i < inputCount; i++ {
		var caps waveInCaps
		r, _, _ := waveInCapsProc.Call(i, uintptr(unsafe.Pointer(&caps)), unsafe.Sizeof(caps))
		if err := result("waveInGetDevCapsW", r); err != nil {
			return nil, fmt.Errorf("input device %d, capability size %d: %w", i, unsafe.Sizeof(caps), err)
		}
		devices = append(devices, Device{Direction: "input", Index: int(i), Name: deviceName(caps.ProductName), Channels: int(caps.Channels)})
	}
	outputCount, _, _ := waveOutCountProc.Call()
	for i := uintptr(0); i < outputCount; i++ {
		var caps waveOutCaps
		r, _, _ := waveOutCapsProc.Call(i, uintptr(unsafe.Pointer(&caps)), unsafe.Sizeof(caps))
		if err := result("waveOutGetDevCapsW", r); err != nil {
			return nil, fmt.Errorf("output device %d, capability size %d: %w", i, unsafe.Sizeof(caps), err)
		}
		devices = append(devices, Device{Direction: "output", Index: int(i), Name: deviceName(caps.ProductName), Channels: int(caps.Channels)})
	}
	return devices, nil
}

// Capture sends 20 ms mono signed PCM frames from the selected Windows input.
func Capture(ctx context.Context, frames chan<- []byte, deviceIndex int) error {
	return CaptureAtSampleRate(ctx, frames, deviceIndex, frameRate)
}

// CaptureAtSampleRate sends 20 ms mono signed PCM frames at a supported rate.
func CaptureAtSampleRate(ctx context.Context, frames chan<- []byte, deviceIndex, sampleRate int) error {
	if deviceIndex < -1 {
		return errors.New("input device index must be -1 or a non-negative device ID")
	}
	if sampleRate != 16000 && sampleRate != 48000 {
		return errors.New("audio sample rate must be 16000 or 48000 Hz")
	}
	format := pcmFormatAt(sampleRate)
	frameBytes := sampleRate / 50 * 2
	var device uintptr
	deviceID := uintptr(waveMapper)
	if deviceIndex >= 0 {
		deviceID = uintptr(deviceIndex)
	}
	r, _, _ := waveInOpenProc.Call(uintptr(unsafe.Pointer(&device)), deviceID, uintptr(unsafe.Pointer(&format)), 0, 0, callbackNull)
	if err := result("waveInOpen", r); err != nil {
		return err
	}
	const captureBuffers = 4
	type captureSlot struct {
		data     []byte
		hdr      *waveHeader
		pin      runtime.Pinner
		prepared bool
	}
	slots := make([]captureSlot, captureBuffers)
	defer func() {
		waveInResetProc.Call(device)
		waveInStopProc.Call(device)
		for i := range slots {
			if slots[i].prepared {
				waveInUnprepProc.Call(device, uintptr(unsafe.Pointer(slots[i].hdr)), waveHeaderBytes)
			}
			runtime.KeepAlive(slots[i].data)
			runtime.KeepAlive(slots[i].hdr)
			slots[i].pin.Unpin()
		}
		waveInCloseProc.Call(device)
	}()
	for i := range slots {
		slot := &slots[i]
		slot.data = make([]byte, frameBytes)
		slot.hdr = &waveHeader{Data: uintptr(unsafe.Pointer(&slot.data[0])), BufferLength: uint32(frameBytes)}
		slot.pin.Pin(&slot.data[0])
		slot.pin.Pin(slot.hdr)
		r, _, _ = waveInPrepareProc.Call(device, uintptr(unsafe.Pointer(slot.hdr)), waveHeaderBytes)
		if err := result("waveInPrepareHeader", r); err != nil {
			return err
		}
		slot.prepared = true
		r, _, _ = waveInAddProc.Call(device, uintptr(unsafe.Pointer(slot.hdr)), waveHeaderBytes)
		if err := result("waveInAddBuffer", r); err != nil {
			return err
		}
	}
	r, _, _ = waveInStartProc.Call(device)
	if err := result("waveInStart", r); err != nil {
		return err
	}
	index := 0
	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		slot := &slots[index]
		if slot.hdr.Flags&headerDone == 0 {
			time.Sleep(time.Millisecond)
			continue
		}
		count := int(slot.hdr.BytesRecorded)
		if count > len(slot.data) {
			count = len(slot.data)
		}
		frame := make([]byte, frameBytes)
		copy(frame, slot.data[:count])
		slot.hdr.BytesRecorded = 0
		r, _, _ = waveInAddProc.Call(device, uintptr(unsafe.Pointer(slot.hdr)), waveHeaderBytes)
		if err := result("waveInAddBuffer", r); err != nil {
			return err
		}
		index = (index + 1) % captureBuffers
		select {
		case frames <- frame:
		case <-ctx.Done():
			return nil
		}
	}
}

// Player keeps several prepared waveOut buffers queued so a scheduler pause
// between 20 ms frames does not create an audible gap.
type playbackSlot struct {
	data     []byte
	hdr      *waveHeader
	pin      runtime.Pinner
	prepared bool
	inFlight bool
}

type Player struct {
	device    uintptr
	frameSize int
	slots     [4]playbackSlot
	next      int
	primed    bool
}

func NewPlayer(deviceIndex int) (*Player, error) {
	return NewPlayerAtSampleRate(deviceIndex, frameRate)
}

func NewPlayerAtSampleRate(deviceIndex, sampleRate int) (*Player, error) {
	if deviceIndex < -1 {
		return nil, errors.New("output device index must be -1 or a non-negative device ID")
	}
	if sampleRate != 16000 && sampleRate != 48000 {
		return nil, errors.New("audio sample rate must be 16000 or 48000 Hz")
	}
	format := pcmFormatAt(sampleRate)
	var device uintptr
	deviceID := uintptr(waveMapper)
	if deviceIndex >= 0 {
		deviceID = uintptr(deviceIndex)
	}
	r, _, _ := waveOutOpenProc.Call(uintptr(unsafe.Pointer(&device)), deviceID, uintptr(unsafe.Pointer(&format)), 0, 0, callbackNull)
	if err := result("waveOutOpen", r); err != nil {
		return nil, err
	}
	return &Player{device: device, frameSize: sampleRate / 50 * 2}, nil
}

func (p *Player) Play(frame []byte) error {
	if len(frame) != p.frameSize {
		return errors.New("invalid PCM frame")
	}
	slot := &p.slots[p.next]
	if slot.data == nil {
		slot.data = make([]byte, p.frameSize)
		slot.hdr = &waveHeader{Data: uintptr(unsafe.Pointer(&slot.data[0])), BufferLength: uint32(p.frameSize)}
		slot.pin.Pin(&slot.data[0])
		slot.pin.Pin(slot.hdr)
	}
	if slot.inFlight {
		for slot.hdr.Flags&headerDone == 0 {
			time.Sleep(time.Millisecond)
		}
		slot.inFlight = false
	}
	if slot.prepared {
		r, _, _ := waveOutUnprepProc.Call(p.device, uintptr(unsafe.Pointer(slot.hdr)), waveHeaderBytes)
		if err := result("waveOutUnprepareHeader", r); err != nil {
			return err
		}
		slot.prepared = false
	}
	copy(slot.data, frame)
	slot.hdr.BufferLength = uint32(p.frameSize)
	r, _, _ := waveOutPrepProc.Call(p.device, uintptr(unsafe.Pointer(slot.hdr)), waveHeaderBytes)
	if err := result("waveOutPrepareHeader", r); err != nil {
		return err
	}
	slot.prepared = true
	write := func(queued *playbackSlot) error {
		r, _, _ := waveOutWriteProc.Call(p.device, uintptr(unsafe.Pointer(queued.hdr)), waveHeaderBytes)
		if err := result("waveOutWrite", r); err != nil {
			return err
		}
		queued.inFlight = true
		return nil
	}
	if !p.primed {
		p.primed = true
		p.next = 1
		return nil
	}
	if p.next == 1 && p.slots[0].prepared && !p.slots[0].inFlight {
		if err := write(&p.slots[0]); err != nil {
			return err
		}
	}
	if err := write(slot); err != nil {
		return err
	}
	p.next = (p.next + 1) % len(p.slots)
	return nil
}

func (p *Player) Close() error {
	_, _, _ = waveOutResetProc.Call(p.device)
	for i := range p.slots {
		slot := &p.slots[i]
		if slot.prepared {
			waveOutUnprepProc.Call(p.device, uintptr(unsafe.Pointer(slot.hdr)), waveHeaderBytes)
		}
		runtime.KeepAlive(slot.data)
		runtime.KeepAlive(slot.hdr)
		slot.pin.Unpin()
	}
	r, _, _ := waveOutCloseProc.Call(p.device)
	return result("waveOutClose", r)
}

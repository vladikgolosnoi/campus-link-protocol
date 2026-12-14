package wire

import (
	"encoding/binary"
	"errors"
	"sync"
	"time"
)

// Video fragments carry bounded JPEG or VP8 frames. Video deliberately has no
// retransmission: a late frame is less useful than the next one.
const (
	VideoFragmentHeaderSize = 16
	VideoFragmentDataSize   = MaxPayload - VideoFragmentHeaderSize
	MaxVideoFrameSize       = 2 << 20
	maxVideoFragments       = (MaxVideoFrameSize + VideoFragmentDataSize - 1) / VideoFragmentDataSize
	maxVideoAssemblies      = 3
	maxVideoAssemblyBytes   = 4 << 20
	videoAssemblyLifetime   = 750 * time.Millisecond
)

var ErrVideoFragment = errors.New("invalid CLP video fragment")

func FragmentVideoFrame(frameID uint32, jpegFrame []byte, width, height uint16) ([][]byte, error) {
	if len(jpegFrame) == 0 || len(jpegFrame) > MaxVideoFrameSize || width == 0 || height == 0 {
		return nil, ErrVideoFragment
	}
	count := (len(jpegFrame) + VideoFragmentDataSize - 1) / VideoFragmentDataSize
	out := make([][]byte, 0, count)
	for index := 0; index < count; index++ {
		start := index * VideoFragmentDataSize
		end := min(start+VideoFragmentDataSize, len(jpegFrame))
		fragment := VideoFragment{FrameID: frameID, Index: uint16(index), Count: uint16(count), Total: uint32(len(jpegFrame)), Width: width, Height: height, Data: jpegFrame[start:end]}
		payload, err := fragment.MarshalBinary()
		if err != nil {
			return nil, err
		}
		out = append(out, payload)
	}
	return out, nil
}

type VideoFragment struct {
	FrameID uint32
	Index   uint16
	Count   uint16
	Total   uint32
	Width   uint16
	Height  uint16
	Data    []byte
}

func (f VideoFragment) MarshalBinary() ([]byte, error) {
	if f.Total == 0 || f.Total > MaxVideoFrameSize || f.Width == 0 || f.Height == 0 || f.Count == 0 || int(f.Count) > maxVideoFragments || f.Index >= f.Count || len(f.Data) == 0 || len(f.Data) > VideoFragmentDataSize {
		return nil, ErrVideoFragment
	}
	wantCount := (int(f.Total) + VideoFragmentDataSize - 1) / VideoFragmentDataSize
	wantSize := VideoFragmentDataSize
	if int(f.Index) == wantCount-1 {
		wantSize = int(f.Total) - int(f.Index)*VideoFragmentDataSize
	}
	if int(f.Count) != wantCount || len(f.Data) != wantSize {
		return nil, ErrVideoFragment
	}
	b := make([]byte, VideoFragmentHeaderSize+len(f.Data))
	binary.BigEndian.PutUint32(b[0:4], f.FrameID)
	binary.BigEndian.PutUint16(b[4:6], f.Index)
	binary.BigEndian.PutUint16(b[6:8], f.Count)
	binary.BigEndian.PutUint32(b[8:12], f.Total)
	binary.BigEndian.PutUint16(b[12:14], f.Width)
	binary.BigEndian.PutUint16(b[14:16], f.Height)
	copy(b[16:], f.Data)
	return b, nil
}

func ParseVideoFragment(b []byte) (VideoFragment, error) {
	if len(b) < VideoFragmentHeaderSize {
		return VideoFragment{}, ErrVideoFragment
	}
	f := VideoFragment{
		FrameID: binary.BigEndian.Uint32(b[0:4]), Index: binary.BigEndian.Uint16(b[4:6]),
		Count: binary.BigEndian.Uint16(b[6:8]), Total: binary.BigEndian.Uint32(b[8:12]),
		Width: binary.BigEndian.Uint16(b[12:14]), Height: binary.BigEndian.Uint16(b[14:16]),
		Data: append([]byte(nil), b[16:]...),
	}
	if _, err := f.MarshalBinary(); err != nil {
		return VideoFragment{}, err
	}
	return f, nil
}

type videoAssembly struct {
	frame     []byte
	seen      []bool
	remaining int
	width     uint16
	height    uint16
	updated   time.Time
}

// VideoReassembler bounds memory and lifetime. It drops the oldest incomplete
// frame when the peer sends too many concurrent frames.
type VideoReassembler struct {
	mu        sync.Mutex
	frames    map[uint32]*videoAssembly
	allocated int
}

func (r *VideoReassembler) Add(f VideoFragment) ([]byte, uint16, uint16, bool, error) {
	if _, err := f.MarshalBinary(); err != nil {
		return nil, 0, 0, false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if r.frames == nil {
		r.frames = make(map[uint32]*videoAssembly)
	}
	for id, a := range r.frames {
		if now.Sub(a.updated) > videoAssemblyLifetime {
			r.allocated -= len(a.frame)
			delete(r.frames, id)
		}
	}
	a := r.frames[f.FrameID]
	if a == nil {
		for len(r.frames) >= maxVideoAssemblies || r.allocated+int(f.Total) > maxVideoAssemblyBytes {
			var oldestID uint32
			var oldest *videoAssembly
			for id, candidate := range r.frames {
				if oldest == nil || candidate.updated.Before(oldest.updated) {
					oldestID, oldest = id, candidate
				}
			}
			if oldest == nil {
				return nil, 0, 0, false, ErrVideoFragment
			}
			r.allocated -= len(oldest.frame)
			delete(r.frames, oldestID)
		}
		a = &videoAssembly{frame: make([]byte, int(f.Total)), seen: make([]bool, int(f.Count)), remaining: int(f.Count), width: f.Width, height: f.Height, updated: now}
		r.frames[f.FrameID] = a
		r.allocated += len(a.frame)
	}
	if len(a.frame) != int(f.Total) || len(a.seen) != int(f.Count) || a.width != f.Width || a.height != f.Height {
		r.allocated -= len(a.frame)
		delete(r.frames, f.FrameID)
		return nil, 0, 0, false, ErrVideoFragment
	}
	a.updated = now
	if a.seen[f.Index] {
		return nil, 0, 0, false, nil
	}
	start := int(f.Index) * VideoFragmentDataSize
	copy(a.frame[start:], f.Data)
	a.seen[f.Index] = true
	a.remaining--
	if a.remaining != 0 {
		return nil, 0, 0, false, nil
	}
	out, width, height := a.frame, a.width, a.height
	r.allocated -= len(a.frame)
	delete(r.frames, f.FrameID)
	return out, width, height, true, nil
}

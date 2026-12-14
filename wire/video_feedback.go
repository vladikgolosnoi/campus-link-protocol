package wire

import (
	"encoding/binary"
	"errors"
	"sync"
	"time"
)

type VideoFeedback struct {
	Highest      uint32
	ReceivedMask uint32
	Initialized  bool
}

var ErrVideoFeedback = errors.New("malformed CLP video feedback")

func (f VideoFeedback) MarshalBinary() []byte {
	b := make([]byte, 12)
	binary.BigEndian.PutUint32(b[:4], f.Highest)
	binary.BigEndian.PutUint32(b[4:8], f.ReceivedMask)
	if f.Initialized {
		b[8] = 1
	}
	return b
}

func ParseVideoFeedback(b []byte) (VideoFeedback, error) {
	if len(b) != 12 || b[8] > 1 || b[9] != 0 || b[10] != 0 || b[11] != 0 || b[8] == 0 && (b[0] != 0 || b[1] != 0 || b[2] != 0 || b[3] != 0 || b[4] != 0 || b[5] != 0 || b[6] != 0 || b[7] != 0) {
		return VideoFeedback{}, ErrVideoFeedback
	}
	return VideoFeedback{Highest: binary.BigEndian.Uint32(b[:4]), ReceivedMask: binary.BigEndian.Uint32(b[4:8]), Initialized: b[8] == 1}, nil
}

type VideoFeedbackTracker struct {
	mu           sync.Mutex
	feedback     VideoFeedback
	initialized  bool
	lastObserved time.Time
}

func (t *VideoFeedbackTracker) Observe(frameID uint32) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.initialized {
		t.feedback.Highest = frameID
		t.initialized = true
	} else if frameID > t.feedback.Highest {
		delta := frameID - t.feedback.Highest
		if delta > 32 {
			t.feedback.ReceivedMask = 0
		} else {
			t.feedback.ReceivedMask = (t.feedback.ReceivedMask << delta) | (uint32(1) << (delta - 1))
		}
		t.feedback.Highest = frameID
	} else if distance := t.feedback.Highest - frameID; distance > 0 && distance <= 32 {
		t.feedback.ReceivedMask |= uint32(1) << (distance - 1)
	}
	t.lastObserved = time.Now()
}

func (t *VideoFeedbackTracker) Snapshot() (VideoFeedback, bool, time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	f := t.feedback
	f.Initialized = t.initialized
	return f, t.initialized, t.lastObserved
}

package wire

import (
	"encoding/binary"
	"errors"
	"sync"
	"time"
)

// AudioFeedback reports the newest audio frame and receipt of the 32 frames
// immediately before it. Bit zero represents Highest-1.
type AudioFeedback struct {
	Highest      uint64
	ReceivedMask uint32
}

var ErrAudioFeedback = errors.New("malformed CLP audio feedback")

func (f AudioFeedback) MarshalBinary() []byte {
	b := make([]byte, 12)
	binary.BigEndian.PutUint64(b[:8], f.Highest)
	binary.BigEndian.PutUint32(b[8:], f.ReceivedMask)
	return b
}

func ParseAudioFeedback(b []byte) (AudioFeedback, error) {
	if len(b) != 12 {
		return AudioFeedback{}, ErrAudioFeedback
	}
	return AudioFeedback{Highest: binary.BigEndian.Uint64(b[:8]), ReceivedMask: binary.BigEndian.Uint32(b[8:])}, nil
}

type AudioFeedbackTracker struct {
	mu           sync.Mutex
	feedback     AudioFeedback
	initialized  bool
	lastObserved time.Time
}

func (t *AudioFeedbackTracker) Observe(sequence uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.initialized {
		t.feedback.Highest = sequence
		t.initialized = true
	} else if sequence > t.feedback.Highest {
		delta := sequence - t.feedback.Highest
		if delta > 32 {
			t.feedback.ReceivedMask = 0
		} else {
			t.feedback.ReceivedMask = (t.feedback.ReceivedMask << delta) | (uint32(1) << (delta - 1))
		}
		t.feedback.Highest = sequence
	} else if distance := t.feedback.Highest - sequence; distance > 0 && distance <= 32 {
		t.feedback.ReceivedMask |= uint32(1) << (distance - 1)
	}
	t.lastObserved = time.Now()
}

func (t *AudioFeedbackTracker) Snapshot() (AudioFeedback, bool, time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.feedback, t.initialized, t.lastObserved
}

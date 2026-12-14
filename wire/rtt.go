package wire

import (
	"sync"
	"time"
)

const (
	rttPendingLimit = 64
	rttSampleExpiry = 30 * time.Second
)

type RTTStats struct {
	Minimum   time.Duration
	Smoothed  time.Duration
	Variation time.Duration
	Samples   uint64
	UpdatedAt time.Time
}

// QueueDelay estimates added path delay relative to the minimum RTT observed
// during this session. It is an approximation, not a one-way delay measurement.
func (s RTTStats) QueueDelay() time.Duration {
	if s.Smoothed <= s.Minimum {
		return 0
	}
	return s.Smoothed - s.Minimum
}

// Congested is intentionally conservative: it requires enough samples and a
// sustained RTT increase before the media controller backs off.
func (s RTTStats) Congested() bool {
	if s.Samples < 4 || s.Minimum <= 0 {
		return false
	}
	threshold := max(120*time.Millisecond, s.Minimum/2)
	return s.QueueDelay() > threshold && s.Smoothed > s.Minimum+threshold
}

func (s RTTStats) CongestedAt(now time.Time) bool {
	if s.UpdatedAt.IsZero() || now.Before(s.UpdatedAt) || now.Sub(s.UpdatedAt) > 6*time.Second {
		return false
	}
	return s.Congested()
}

type rttMeasurement struct {
	at  time.Time
	rtt time.Duration
}

// RTTTracker matches encrypted ping tokens to pong responses and maintains a
// smoothed RTT, variation estimate, and session minimum. Pending tokens are
// bounded and expire so an unreachable peer cannot grow memory indefinitely.
type RTTTracker struct {
	mu      sync.Mutex
	pending map[[8]byte]time.Time
	stats   RTTStats
	history []rttMeasurement
}

func (t *RTTTracker) Start(token [8]byte, sent time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.pending == nil {
		t.pending = make(map[[8]byte]time.Time)
	}
	for key, at := range t.pending {
		if sent.Sub(at) > rttSampleExpiry {
			delete(t.pending, key)
		}
	}
	if len(t.pending) >= rttPendingLimit {
		var oldestKey [8]byte
		var oldest time.Time
		for key, at := range t.pending {
			if oldest.IsZero() || at.Before(oldest) {
				oldestKey, oldest = key, at
			}
		}
		delete(t.pending, oldestKey)
	}
	t.pending[token] = sent
}

func (t *RTTTracker) Observe(token []byte, received time.Time) bool {
	if len(token) != 8 {
		return false
	}
	var key [8]byte
	copy(key[:], token)
	t.mu.Lock()
	defer t.mu.Unlock()
	sent, ok := t.pending[key]
	if !ok {
		return false
	}
	delete(t.pending, key)
	rtt := received.Sub(sent)
	if rtt <= 0 || rtt > rttSampleExpiry {
		return false
	}
	cutoff := received.Add(-rttSampleExpiry)
	first := 0
	for first < len(t.history) && t.history[first].at.Before(cutoff) {
		first++
	}
	if first > 0 {
		t.history = append(t.history[:0], t.history[first:]...)
	}
	if len(t.history) == 0 {
		t.stats.Smoothed = rtt
		t.stats.Variation = rtt / 2
	} else {
		delta := t.stats.Smoothed - rtt
		if delta < 0 {
			delta = -delta
		}
		t.stats.Variation = (3*t.stats.Variation + delta) / 4
		t.stats.Smoothed = (7*t.stats.Smoothed + rtt) / 8
	}
	t.history = append(t.history, rttMeasurement{at: received, rtt: rtt})
	if len(t.history) > rttPendingLimit {
		t.history = append(t.history[:0], t.history[len(t.history)-rttPendingLimit:]...)
	}
	t.stats.Minimum = t.history[0].rtt
	for _, measurement := range t.history[1:] {
		if measurement.rtt < t.stats.Minimum {
			t.stats.Minimum = measurement.rtt
		}
	}
	t.stats.Samples = uint64(len(t.history))
	t.stats.UpdatedAt = received
	return true
}

func (t *RTTTracker) Snapshot() RTTStats {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.stats
}

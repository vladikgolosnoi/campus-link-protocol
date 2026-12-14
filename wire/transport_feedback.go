package wire

import (
	"encoding/binary"
	"errors"
	"sync"
	"time"
)

const TransportFeedbackPayloadSize = 20

var ErrTransportFeedback = errors.New("malformed CLP transport feedback")

// TransportFeedback acknowledges the largest received transport sequence and
// the preceding 64 packet sequences. JitterMicros is an RFC 3550-style
// inter-arrival variation estimate derived from the authenticated header tick.
type TransportFeedback struct {
	Highest      uint64
	ReceivedMask uint64
	JitterMicros uint32
}

func (f TransportFeedback) MarshalBinary() []byte {
	b := make([]byte, TransportFeedbackPayloadSize)
	binary.BigEndian.PutUint64(b[:8], f.Highest)
	binary.BigEndian.PutUint64(b[8:16], f.ReceivedMask)
	binary.BigEndian.PutUint32(b[16:20], f.JitterMicros)
	return b
}

func ParseTransportFeedback(b []byte) (TransportFeedback, error) {
	if len(b) != TransportFeedbackPayloadSize || binary.BigEndian.Uint64(b[:8]) == 0 {
		return TransportFeedback{}, ErrTransportFeedback
	}
	return TransportFeedback{
		Highest: binary.BigEndian.Uint64(b[:8]), ReceivedMask: binary.BigEndian.Uint64(b[8:16]),
		JitterMicros: binary.BigEndian.Uint32(b[16:20]),
	}, nil
}

// TransportFeedbackTracker keeps bounded receive state for the newest packet
// sequence window. Reports are scheduled by non-feedback traffic only so two
// peers cannot create a feedback-only ping-pong loop.
type TransportFeedbackTracker struct {
	mu             sync.Mutex
	highest        uint64
	mask           uint64
	initialized    bool
	dirty          bool
	lastTransit    time.Duration
	lastTransitSeq uint64
	hasTransit     bool
	jitter         time.Duration
}

func (t *TransportFeedbackTracker) Observe(sequence, remoteTimestamp uint64, arrival time.Duration, isFeedback bool) {
	if sequence == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.initialized {
		t.highest, t.initialized = sequence, true
	} else if sequence > t.highest {
		delta := sequence - t.highest
		if delta > 64 {
			t.mask = 0
		} else {
			t.mask = (t.mask << delta) | (uint64(1) << (delta - 1))
		}
		t.highest = sequence
	} else if distance := t.highest - sequence; distance > 0 && distance <= 64 {
		t.mask |= uint64(1) << (distance - 1)
	}
	if sequence > t.lastTransitSeq && remoteTimestamp <= uint64(^uint64(0)>>1) {
		transit := arrival - time.Duration(remoteTimestamp)
		if t.hasTransit {
			deviation := transit - t.lastTransit
			if deviation < 0 {
				deviation = -deviation
				if deviation < 0 { // signed overflow from a hostile timestamp jump
					deviation = time.Duration(^uint64(0) >> 1)
				}
			}
			t.jitter += (deviation - t.jitter) / 16
		}
		t.lastTransit, t.lastTransitSeq, t.hasTransit = transit, sequence, true
	}
	if !isFeedback {
		t.dirty = true
	}
}

func (t *TransportFeedbackTracker) Snapshot() (TransportFeedback, bool, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.initialized {
		return TransportFeedback{}, false, false
	}
	f := TransportFeedback{Highest: t.highest, ReceivedMask: t.mask}
	if t.jitter > 0 {
		f.JitterMicros = uint32(min(t.jitter/time.Microsecond, time.Duration(^uint32(0))))
	}
	dirty := t.dirty
	t.dirty = false
	return f, true, dirty
}

type transportSentPacket struct {
	bytes int
	at    time.Time
}

type transportSample struct {
	at          time.Time
	acked, lost int
}

type TransportEstimate struct {
	TargetBitrate int
	LossRate      float64
	Jitter        time.Duration
	Updated       bool
}

// TransportEstimator turns packet acknowledgements and receive jitter into a
// conservative shared video pacing budget. It does not claim to implement GCC.
type TransportEstimator struct {
	mu                 sync.Mutex
	sent               map[uint64]transportSentPacket
	order              []uint64
	orderHead          int
	samples            []transportSample
	targetBitrate      int
	lastAdjustment     time.Time
	lastReportSequence uint64
}

func NewTransportEstimator(initialBitrate int) *TransportEstimator {
	return &TransportEstimator{
		sent:          make(map[uint64]transportSentPacket),
		targetBitrate: min(max(initialBitrate, 128_000), 2_000_000),
	}
}

func (e *TransportEstimator) Record(sequence uint64, packetBytes int, sentAt time.Time) {
	if e == nil || sequence == 0 || packetBytes <= 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.sent == nil {
		e.sent = make(map[uint64]transportSentPacket)
	}
	if _, exists := e.sent[sequence]; exists {
		return // retransmission of an identical CLP datagram
	}
	e.sent[sequence] = transportSentPacket{bytes: packetBytes, at: sentAt}
	e.order = append(e.order, sequence)
	for len(e.sent) > 4096 && e.orderHead < len(e.order) {
		oldest := e.order[e.orderHead]
		e.orderHead++
		delete(e.sent, oldest)
	}
	if e.orderHead > 1024 && e.orderHead*2 > len(e.order) {
		e.order = append(e.order[:0], e.order[e.orderHead:]...)
		e.orderHead = 0
	}
}

func (e *TransportEstimator) Observe(reportSequence uint64, feedback TransportFeedback, now time.Time) TransportEstimate {
	e.mu.Lock()
	defer e.mu.Unlock()
	if reportSequence == 0 || reportSequence <= e.lastReportSequence {
		return TransportEstimate{TargetBitrate: e.targetBitrate, Jitter: time.Duration(feedback.JitterMicros) * time.Microsecond}
	}
	e.lastReportSequence = reportSequence
	acked, lost := 0, 0
	for sequence := range e.sent {
		if sequence > feedback.Highest {
			continue
		}
		distance := feedback.Highest - sequence
		received := distance == 0 || distance <= 64 && feedback.ReceivedMask&(uint64(1)<<(distance-1)) != 0
		if received {
			acked++
			delete(e.sent, sequence)
			continue
		}
		if distance > 64 {
			lost++
			delete(e.sent, sequence)
		}
	}
	if acked+lost > 0 {
		e.samples = append(e.samples, transportSample{at: now, acked: acked, lost: lost})
	}
	cutoff := now.Add(-2 * time.Second)
	first := 0
	for first < len(e.samples) && e.samples[first].at.Before(cutoff) {
		first++
	}
	if first > 0 {
		e.samples = append(e.samples[:0], e.samples[first:]...)
	}
	totalAcked, totalLost := 0, 0
	for _, sample := range e.samples {
		totalAcked += sample.acked
		totalLost += sample.lost
	}
	lossRate := 0.0
	if totalAcked+totalLost > 0 {
		lossRate = float64(totalLost) / float64(totalAcked+totalLost)
	}
	jitter := time.Duration(feedback.JitterMicros) * time.Microsecond
	previous := e.targetBitrate
	if acked+lost > 0 && (e.lastAdjustment.IsZero() || now.Sub(e.lastAdjustment) >= 500*time.Millisecond) {
		switch {
		case lossRate >= 0.08 || jitter >= 120*time.Millisecond:
			e.targetBitrate = max(e.targetBitrate*70/100, 128_000)
			e.lastAdjustment = now
		case lossRate <= 0.02 && now.Sub(e.lastAdjustment) >= time.Second:
			e.targetBitrate = min(e.targetBitrate+30_000, 2_000_000)
			e.lastAdjustment = now
		}
	}
	return TransportEstimate{TargetBitrate: e.targetBitrate, LossRate: lossRate, Jitter: jitter, Updated: e.targetBitrate != previous}
}

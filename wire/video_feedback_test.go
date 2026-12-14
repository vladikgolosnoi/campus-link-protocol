package wire

import (
	"testing"
	"time"
)

func TestVideoFeedbackRoundTripAndValidation(t *testing.T) {
	want := VideoFeedback{Highest: 42, ReceivedMask: 0xf0f0aa55, Initialized: true}
	got, err := ParseVideoFeedback(want.MarshalBinary())
	if err != nil || got != want {
		t.Fatalf("ParseVideoFeedback() = %#v, %v; want %#v", got, err, want)
	}
	bad := want.MarshalBinary()
	bad[9] = 1
	if _, err := ParseVideoFeedback(bad); err == nil {
		t.Fatal("accepted nonzero reserved bytes")
	}
	if _, err := ParseVideoFeedback(nil); err == nil {
		t.Fatal("accepted empty feedback")
	}
}

func TestVideoFeedbackTrackerHandlesGapsAndReordering(t *testing.T) {
	var tracker VideoFeedbackTracker
	tracker.Observe(10)
	tracker.Observe(12)
	tracker.Observe(11)
	feedback, initialized, observed := tracker.Snapshot()
	if !initialized || feedback.Highest != 12 || feedback.ReceivedMask&3 != 3 || observed.After(time.Now()) {
		t.Fatalf("unexpected video feedback snapshot: %#v, initialized=%v, observed=%v", feedback, initialized, observed)
	}
}

package wire

import "testing"

func TestAudioFeedbackRoundTrip(t *testing.T) {
	want := AudioFeedback{Highest: 12345, ReceivedMask: 0xf0f0aa55}
	b := want.MarshalBinary()
	got, err := ParseAudioFeedback(b)
	if err != nil || got != want {
		t.Fatalf("feedback round-trip = %#v, %v; want %#v", got, err, want)
	}
	if _, err := ParseAudioFeedback(b[:len(b)-1]); err == nil {
		t.Fatal("accepted truncated audio feedback")
	}
}

func TestAudioFeedbackTrackerHandlesGapsAndReordering(t *testing.T) {
	var tracker AudioFeedbackTracker
	tracker.Observe(0)
	tracker.Observe(2)
	feedback, initialized, _ := tracker.Snapshot()
	if !initialized || feedback.Highest != 2 || feedback.ReceivedMask != 0b10 {
		t.Fatalf("gap report = %#v, initialized=%v; want highest=2 mask=0b10", feedback, initialized)
	}
	tracker.Observe(1) // A reordered packet fills the previously missing frame.
	feedback, _, _ = tracker.Snapshot()
	if feedback.Highest != 2 || feedback.ReceivedMask != 0b11 {
		t.Fatalf("reordered report = %#v; want highest=2 mask=0b11", feedback)
	}
}

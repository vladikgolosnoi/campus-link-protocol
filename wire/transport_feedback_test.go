package wire

import (
	"testing"
	"time"
)

func TestTransportFeedbackWireAndReceiveWindow(t *testing.T) {
	var tracker TransportFeedbackTracker
	tracker.Observe(10, uint64(100*time.Millisecond), 400*time.Millisecond, false)
	tracker.Observe(12, uint64(140*time.Millisecond), 450*time.Millisecond, false)
	tracker.Observe(11, uint64(120*time.Millisecond), 460*time.Millisecond, true)
	feedback, initialized, dirty := tracker.Snapshot()
	if !initialized || !dirty || feedback.Highest != 12 || feedback.ReceivedMask&3 != 3 {
		t.Fatalf("transport receive window = %+v initialized=%t dirty=%t", feedback, initialized, dirty)
	}
	encoded := feedback.MarshalBinary()
	parsed, err := ParseTransportFeedback(encoded)
	if err != nil || parsed != feedback {
		t.Fatalf("transport feedback round trip = %+v, %v; want %+v", parsed, err, feedback)
	}
	if _, err := ParseTransportFeedback(encoded[:len(encoded)-1]); err == nil {
		t.Fatal("accepted truncated transport feedback")
	}
	if _, err := ParseTransportFeedback(make([]byte, TransportFeedbackPayloadSize)); err == nil {
		t.Fatal("accepted transport feedback with reserved sequence zero")
	}
	header, err := NewHeader(TypeTransportFeedback, 0, [16]byte{}, 1, time.Now(), len(encoded))
	if err != nil {
		t.Fatalf("transport-feedback packet type rejected: %v", err)
	}
	datagram, err := (Frame{Header: header, Payload: encoded}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	frame, err := Parse(datagram)
	if err != nil || frame.Header.Type != TypeTransportFeedback {
		t.Fatalf("transport-feedback frame parse = type %d, err %v", frame.Header.Type, err)
	}
	if _, _, dirty := tracker.Snapshot(); dirty {
		t.Fatal("feedback-only receipt should not schedule a feedback-only response")
	}
}

func TestTransportEstimatorUsesSelectiveAcksAndBacksOffOnLoss(t *testing.T) {
	now := time.Now()
	estimator := NewTransportEstimator(1_200_000)
	estimator.Record(1, 100, now)
	estimator.Record(2, 200, now)
	estimator.Record(2, 200, now.Add(time.Second)) // same encrypted retransmission
	clean := estimator.Observe(1, TransportFeedback{Highest: 2, ReceivedMask: 1}, now.Add(100*time.Millisecond))
	if clean.LossRate != 0 || !clean.Updated || clean.TargetBitrate != 1_230_000 {
		t.Fatalf("clean feedback estimate = %+v", clean)
	}
	for seq := uint64(3); seq <= 100; seq++ {
		estimator.Record(seq, 100, now.Add(200*time.Millisecond))
	}
	lossy := estimator.Observe(2, TransportFeedback{Highest: 100}, now.Add(2*time.Second))
	if lossy.LossRate < 0.5 || !lossy.Updated || lossy.TargetBitrate >= clean.TargetBitrate {
		t.Fatalf("loss feedback did not reduce pacing target: clean=%+v lossy=%+v", clean, lossy)
	}
}

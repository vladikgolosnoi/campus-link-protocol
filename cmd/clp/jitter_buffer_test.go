package main

import (
	"testing"
	"time"
)

func TestJitterBufferStartsAtMinimumDelay(t *testing.T) {
	b := newJitterBuffer()
	base := time.Unix(100, 0)
	for seq := uint64(0); seq < uint64(playoutDepth); seq++ {
		b.pushAt(seq, []byte{byte(seq)}, base.Add(time.Duration(seq)*frameEvery))
	}
	if !b.started || b.targetDepth != playoutDepth {
		t.Fatalf("stable path start = started:%v target:%d; want true/%d", b.started, b.targetDepth, playoutDepth)
	}
	got, missing := b.popFrame()
	if missing || len(got) != 1 || got[0] != 0 {
		t.Fatalf("first playout frame = %v, missing=%v; want frame 0", got, missing)
	}
}

func TestJitterBufferRaisesTargetForVariableArrivalDelay(t *testing.T) {
	b := newJitterBuffer()
	base := time.Unix(100, 0)
	arrival := base
	for seq := uint64(0); seq < 400; seq++ {
		b.pushAt(seq, []byte{byte(seq)}, arrival)
		if seq%2 == 0 {
			arrival = arrival.Add(2 * time.Millisecond)
		} else {
			arrival = arrival.Add(98 * time.Millisecond)
		}
	}
	if b.targetDepth <= playoutDepth || b.targetDepth > maxPlayoutDepth {
		t.Fatalf("adaptive playout target = %d frames, want between %d and %d", b.targetDepth, playoutDepth+1, maxPlayoutDepth)
	}
}

func TestJitterBufferRebuffersAfterSustainedUnderrun(t *testing.T) {
	b := newJitterBuffer()
	base := time.Unix(100, 0)
	for seq := uint64(0); seq < uint64(playoutDepth); seq++ {
		b.pushAt(seq, []byte{byte(seq)}, base.Add(time.Duration(seq)*frameEvery))
	}
	for range playoutDepth {
		b.popFrame()
	}
	for range 3 {
		if _, missing := b.popFrame(); !missing {
			t.Fatal("expected an underflow while the sender is silent")
		}
		b.recordPlayout(true, false)
	}
	if b.started || b.targetDepth != playoutDepth+1 {
		t.Fatalf("buffer did not rebuffer after underrun: started=%v target=%d", b.started, b.targetDepth)
	}
	arrival := base.Add(time.Second)
	b.pushAt(5, []byte("late"), arrival)
	if len(b.frames) != 0 {
		t.Fatalf("late packet behind the playout head was retained: %#v", b.frames)
	}
	for seq := uint64(6); seq < 10; seq++ {
		b.pushAt(seq, []byte{byte(seq)}, arrival.Add(time.Duration(seq-6)*frameEvery))
	}
	if !b.started {
		t.Fatal("buffer did not resume after reaching its new target depth")
	}
	frame, missing := b.popFrame()
	if missing || len(frame) != 1 || frame[0] != 6 {
		t.Fatalf("first frame after rebuffer = %v, missing=%v; want frame 6", frame, missing)
	}
}

func TestRecoveredAudioLossDoesNotTriggerRebuffer(t *testing.T) {
	b := newJitterBuffer()
	base := time.Unix(100, 0)
	for seq := uint64(0); seq < uint64(playoutDepth); seq++ {
		b.pushAt(seq, []byte{byte(seq)}, base.Add(time.Duration(seq)*frameEvery))
	}
	for range playoutDepth {
		_, missing := b.popFrame()
		b.recordPlayout(missing, false)
	}
	for i := 0; i < 3; i++ {
		_, missing := b.popFrame()
		if !missing {
			t.Fatal("expected a lost audio frame")
		}
		b.recordPlayout(true, true)
	}
	if !b.started || b.targetDepth != playoutDepth {
		t.Fatalf("FEC-recovered loss caused rebuffering: started=%v target=%d", b.started, b.targetDepth)
	}
}

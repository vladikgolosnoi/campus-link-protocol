package wire

import (
	"testing"
	"time"
)

func TestRTTTrackerEstimatesAndRejectsDuplicatePongs(t *testing.T) {
	var tracker RTTTracker
	base := time.Unix(10, 0)
	var token [8]byte
	token[0] = 1
	tracker.Start(token, base)
	if !tracker.Observe(token[:], base.Add(80*time.Millisecond)) {
		t.Fatal("first matching pong was not observed")
	}
	if tracker.Observe(token[:], base.Add(81*time.Millisecond)) {
		t.Fatal("duplicate pong was observed twice")
	}

	stats := tracker.Snapshot()
	if stats.Samples != 1 || stats.Minimum != 80*time.Millisecond || stats.Smoothed != 80*time.Millisecond || stats.Variation != 40*time.Millisecond {
		t.Fatalf("unexpected first RTT sample: %+v", stats)
	}
}

func TestRTTTrackerDetectsQueueDelayConservatively(t *testing.T) {
	var tracker RTTTracker
	base := time.Unix(20, 0)
	for i, delay := range []time.Duration{80, 500, 500, 500} {
		var token [8]byte
		token[0] = byte(i + 1)
		sent := base.Add(time.Duration(i) * time.Second)
		tracker.Start(token, sent)
		if !tracker.Observe(token[:], sent.Add(delay*time.Millisecond)) {
			t.Fatalf("sample %d was rejected", i)
		}
	}
	stats := tracker.Snapshot()
	if stats.Minimum != 80*time.Millisecond || stats.QueueDelay() <= 120*time.Millisecond || !stats.Congested() {
		t.Fatalf("expected queue delay congestion, got %+v", stats)
	}
	if !stats.CongestedAt(stats.UpdatedAt.Add(time.Second)) || stats.CongestedAt(stats.UpdatedAt.Add(7*time.Second)) {
		t.Fatalf("stale RTT sample did not expire from congestion decisions: %+v", stats)
	}
	if (RTTStats{Minimum: 80 * time.Millisecond, Smoothed: 180 * time.Millisecond, Samples: 3}).Congested() {
		t.Fatal("controller declared congestion with fewer than four samples")
	}
}

func TestRTTTrackerBoundsPendingTokens(t *testing.T) {
	var tracker RTTTracker
	base := time.Unix(30, 0)
	for i := 0; i < rttPendingLimit+1; i++ {
		var token [8]byte
		token[0] = byte(i >> 8)
		token[1] = byte(i)
		tracker.Start(token, base.Add(time.Duration(i)*time.Millisecond))
	}
	var oldest [8]byte
	if tracker.Observe(oldest[:], base.Add(time.Second)) {
		t.Fatal("oldest pending token should have been evicted")
	}
	var newest [8]byte
	newest[1] = byte(rttPendingLimit)
	if !tracker.Observe(newest[:], base.Add(2*time.Second)) {
		t.Fatal("newest pending token should remain tracked")
	}
}

func TestRTTMinimumFollowsRecentPath(t *testing.T) {
	var tracker RTTTracker
	base := time.Unix(40, 0)
	var first [8]byte
	first[0] = 1
	tracker.Start(first, base)
	tracker.Observe(first[:], base.Add(50*time.Millisecond))

	var afterMigration [8]byte
	afterMigration[0] = 2
	sent := base.Add(31 * time.Second)
	tracker.Start(afterMigration, sent)
	tracker.Observe(afterMigration[:], sent.Add(300*time.Millisecond))

	stats := tracker.Snapshot()
	if stats.Minimum != 300*time.Millisecond || stats.Samples != 1 || stats.Congested() {
		t.Fatalf("old path RTT incorrectly affected new path baseline: %+v", stats)
	}
}

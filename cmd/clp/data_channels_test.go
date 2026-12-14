package main

import (
	"strings"
	"testing"
	"time"

	"campus-protocol/wire"
)

func TestParseDataChannelCommands(t *testing.T) {
	cases := []struct {
		input string
		kind  dataCommandKind
		id    uint16
		mode  wire.DataMode
		label string
		text  string
	}{
		{input: "hello", kind: dataCommandSend, id: 0, mode: wire.DataReliableOrdered, text: "hello"},
		{input: "/send 42 hello over channel", kind: dataCommandSend, id: 42, mode: wire.DataReliableOrdered, text: "hello over channel"},
		{input: "/channel 7 unreliable-unordered", kind: dataCommandConfigure, id: 7, mode: wire.DataUnreliableUnordered, label: "channel-7"},
		{input: "/channel 8 reliable-unordered", kind: dataCommandConfigure, id: 8, mode: wire.DataReliableUnordered, label: "channel-8"},
		{input: "/channel 9 reliable-ordered", kind: dataCommandConfigure, id: 9, mode: wire.DataReliableOrdered, label: "channel-9"},
		{input: "/channel 10 unreliable-ordered", kind: dataCommandConfigure, id: 10, mode: wire.DataUnreliableOrdered, label: "channel-10"},
		{input: "/channel 11 reliable-ordered game lobby", kind: dataCommandConfigure, id: 11, mode: wire.DataReliableOrdered, label: "game lobby"},
		{input: "/channels", kind: dataCommandList},
		{input: "/close 42", kind: dataCommandClose, id: 42},
		{input: "/quit", kind: dataCommandQuit},
	}
	for _, test := range cases {
		t.Run(test.input, func(t *testing.T) {
			got, err := parseDataCommand(test.input)
			if err != nil {
				t.Fatal(err)
			}
			if got.kind != test.kind || got.channelID != test.id || got.mode != test.mode || got.label != test.label || got.message != test.text {
				t.Fatalf("parseDataCommand() = %#v, want kind=%d channel=%d mode=%d label=%q text=%q", got, test.kind, test.id, test.mode, test.label, test.text)
			}
		})
	}
}

func TestDataChannelListIncludesLabelAndLifecycleInIDOrder(t *testing.T) {
	r := newDataChannelRegistry()
	if started, err := r.beginOpen(9, wire.DataReliableUnordered, "events"); err != nil || !started {
		t.Fatalf("beginOpen = %v, %v", started, err)
	}
	got := formatDataChannels(r.snapshot())
	want := `0 (reliable-ordered, open, "default"), 9 (reliable-unordered, opening, "events")`
	if got != want {
		t.Fatalf("formatDataChannels() = %q, want %q", got, want)
	}
}

func TestDataChannelRegistryNegotiatesAndClosesChannels(t *testing.T) {
	r := newDataChannelRegistry()
	if started, err := r.beginOpen(1, wire.DataReliableOrdered, "chat"); err != nil || !started {
		t.Fatalf("beginOpen = %v, %v", started, err)
	}
	if r.canSend(1, wire.DataReliableOrdered) {
		t.Fatal("opening channel became sendable before acknowledgement")
	}
	if !r.confirmOpen(1, wire.DataReliableOrdered, "chat") || !r.canSend(1, wire.DataReliableOrdered) {
		t.Fatal("open acknowledgement did not enable the channel")
	}
	if mode, ok := r.beginClose(1); !ok || mode != wire.DataReliableOrdered || r.canSend(1, mode) {
		t.Fatal("closing channel remained sendable")
	}
	if !r.confirmClose(1, wire.DataReliableOrdered) {
		t.Fatal("close acknowledgement was rejected")
	}
	if started, err := r.beginOpen(1, wire.DataReliableOrdered, "chat"); started || err == nil {
		t.Fatal("closed channel ID was reused")
	}
}

func TestDataChannelRegistryCompletesSimultaneousClose(t *testing.T) {
	r := newDataChannelRegistry()
	if started, err := r.beginOpen(7, wire.DataReliableOrdered, "simultaneous-close"); err != nil || !started {
		t.Fatalf("beginOpen = %v, %v", started, err)
	}
	if !r.confirmOpen(7, wire.DataReliableOrdered, "simultaneous-close") {
		t.Fatal("confirmOpen failed")
	}
	if _, ok := r.beginClose(7); !ok {
		t.Fatal("beginClose failed")
	}
	// The peer's CLOSE can cross our CLOSE and close local state before its
	// CLOSE_ACK reaches us. That ACK must still retire our pending control.
	if !r.acceptClose(7, wire.DataReliableOrdered) {
		t.Fatal("simultaneous remote CLOSE was rejected")
	}
	if !r.confirmClose(7, wire.DataReliableOrdered) {
		t.Fatal("CLOSE_ACK was rejected after simultaneous remote CLOSE")
	}
	if got := r.snapshot()[7].state; got != channelClosed {
		t.Fatalf("simultaneous close state = %d, want %d", got, channelClosed)
	}
}

func TestDataChannelRegistryAcceptsRemoteOpenAndRejectsClosedID(t *testing.T) {
	r := newDataChannelRegistry()
	if accepted, reason := r.acceptOpen(9, wire.DataReliableUnordered, "events"); !accepted || reason != 0 {
		t.Fatalf("acceptOpen = %v, %v", accepted, reason)
	}
	if !r.canReceive(9, wire.DataReliableUnordered) || r.canReceive(9, wire.DataReliableOrdered) {
		t.Fatal("negotiated delivery mode was not enforced")
	}
	if mode, exists := r.modeFor(9); !exists || mode != wire.DataReliableUnordered {
		t.Fatalf("remote channel mode lookup = %d, %v", mode, exists)
	}
	if !r.acceptClose(9, wire.DataReliableUnordered) || r.canReceive(9, wire.DataReliableUnordered) {
		t.Fatal("remote close did not disable channel")
	}
	if accepted, reason := r.acceptOpen(9, wire.DataReliableUnordered, "events"); accepted || reason != wire.DataChannelRejectClosed {
		t.Fatalf("reopen of closed ID = %v, %v", accepted, reason)
	}
}

func TestDataChannelControlTimeoutRestoresConsistentState(t *testing.T) {
	r := newDataChannelRegistry()
	if started, err := r.beginOpen(10, wire.DataReliableOrdered, "open-timeout"); err != nil || !started {
		t.Fatalf("beginOpen = %v, %v", started, err)
	}
	if !r.timeoutControl(10, wire.DataChannelOpen, wire.DataReliableOrdered) || r.canSend(10, wire.DataReliableOrdered) {
		t.Fatal("timed-out open did not retire the channel ID")
	}
	if started, err := r.beginOpen(11, wire.DataReliableOrdered, "close-timeout"); err != nil || !started {
		t.Fatalf("beginOpen = %v, %v", started, err)
	}
	if !r.confirmOpen(11, wire.DataReliableOrdered, "close-timeout") {
		t.Fatal("confirmOpen failed")
	}
	if _, ok := r.beginClose(11); !ok {
		t.Fatal("beginClose failed")
	}
	if !r.timeoutControl(11, wire.DataChannelClose, wire.DataReliableOrdered) || r.canSend(11, wire.DataReliableOrdered) {
		t.Fatal("timed-out close did not disable the uncertain channel")
	}
	if got := dataChannelStateName(r.snapshot()[11].state); got != "failed" {
		t.Fatalf("timed-out close state = %q, want failed", got)
	}
}

func TestParseDataChannelCommandsRejectInvalidIDsAndModes(t *testing.T) {
	for _, line := range []string{"/send 65536 message", "/send -1 message", "/channel x reliable-ordered", "/channel 1 unknown-mode", "/channel 1 reliable-ordered " + strings.Repeat("x", wire.MaxDataChannelLabel+1), "/send 1"} {
		if _, err := parseDataCommand(line); err == nil {
			t.Errorf("parseDataCommand(%q) unexpectedly succeeded", line)
		}
	}
}

func TestOrderedChannelSkipsFailedMessageAndResumes(t *testing.T) {
	channel := &orderedDataChannel{}
	if got := channel.add(1, []byte("after")); len(got) != 0 {
		t.Fatalf("delivered out-of-order message before missing predecessor: %q", got)
	}
	if got := channel.skip(0); len(got) != 1 || string(got[0]) != "after" {
		t.Fatalf("skip did not release queued successor: %q", got)
	}
	if channel.next != 2 {
		t.Fatalf("next message ID = %d, want 2", channel.next)
	}
	if got := channel.skip(0); len(got) != 0 || channel.next != 2 {
		t.Fatalf("duplicate old skip changed ordered channel: messages=%q next=%d", got, channel.next)
	}
}

func TestOrderedChannelSkipCanArriveBeforeFailedMessage(t *testing.T) {
	channel := &orderedDataChannel{}
	if got := channel.skip(1); len(got) != 0 || channel.next != 0 {
		t.Fatalf("early skip was not recorded: messages=%q next=%d", got, channel.next)
	}
	if !channel.isSkipped(1) {
		t.Fatal("early skip was not retained while waiting for the predecessor")
	}
	if got := channel.add(1, []byte("late")); len(got) != 0 {
		t.Fatalf("delivered a message after it was skipped: %q", got)
	}
	if got := channel.add(0, []byte("before")); len(got) != 1 || string(got[0]) != "before" {
		t.Fatalf("channel did not deliver the predecessor before applying its skip: %q", got)
	}
	if channel.next != 2 || channel.isSkipped(1) || len(channel.ready) != 0 {
		t.Fatalf("channel did not retire the skip after advancing: next=%d skipped=%v ready=%#v", channel.next, channel.isSkipped(1), channel.ready)
	}
}

func TestUnreliableOrderedChannelSkipsExpiredGap(t *testing.T) {
	channel := &orderedDataChannel{}
	if got := channel.add(1, []byte("second")); len(got) != 0 {
		t.Fatalf("delivered future message before its gap expired: %q", got)
	}
	started := channel.gapSince
	if from, to, got := channel.skipExpiredGap(started.Add(unreliableOrderedGapTimeout-time.Millisecond), unreliableOrderedGapTimeout); len(got) != 0 || from != 0 || to != 0 {
		t.Fatal("skipped an unreliable-ordered gap before its deadline")
	}
	from, to, got := channel.skipExpiredGap(started.Add(unreliableOrderedGapTimeout+time.Millisecond), unreliableOrderedGapTimeout)
	if from != 0 || to != 1 || len(got) != 1 || string(got[0]) != "second" || channel.next != 2 {
		t.Fatalf("expired gap was not skipped: range=%d..%d ready=%q next=%d", from, to, got, channel.next)
	}
}

func TestUnreliableOrderedChannelKeepsReorderedMessages(t *testing.T) {
	channel := &orderedDataChannel{}
	channel.add(1, []byte("second"))
	if got := channel.add(0, []byte("first")); len(got) != 2 || string(got[0]) != "first" || string(got[1]) != "second" {
		t.Fatalf("reordered messages were not delivered in sequence: %q", got)
	}
	if from, to, got := channel.skipExpiredGap(time.Now().Add(time.Second), unreliableOrderedGapTimeout); len(got) != 0 || from != 0 || to != 0 {
		t.Fatalf("completed sequence retained a gap: %d..%d %q", from, to, got)
	}
}

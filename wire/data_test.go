package wire

import (
	"bytes"
	"errors"
	"testing"
)

func TestDataModesCoverOrderedAndReliableCombinations(t *testing.T) {
	cases := []struct {
		mode              DataMode
		reliable, ordered bool
	}{
		{DataUnreliableUnordered, false, false},
		{DataReliableUnordered, true, false},
		{DataReliableOrdered, true, true},
		{DataUnreliableOrdered, false, true},
	}
	for _, test := range cases {
		if test.mode.Reliable() != test.reliable || test.mode.Ordered() != test.ordered {
			t.Errorf("mode %d: reliable=%v ordered=%v", test.mode, test.mode.Reliable(), test.mode.Ordered())
		}
		fragments, err := FragmentData(4, 1, test.mode, []byte("mode"))
		if err != nil {
			t.Fatalf("FragmentData rejected mode %d: %v", test.mode, err)
		}
		parsed, err := ParseDataFragment(fragments[0])
		if err != nil || parsed.Mode != test.mode {
			t.Errorf("mode %d did not survive fragment round trip: got %d err=%v", test.mode, parsed.Mode, err)
		}
	}
}

func TestFragmentDataRoundTripOutOfOrder(t *testing.T) {
	original := bytes.Repeat([]byte("CLP-data-"), 6000)
	fragments, err := FragmentData(0, 42, DataReliableOrdered, original)
	if err != nil {
		t.Fatal(err)
	}
	if len(fragments) < 2 {
		t.Fatalf("expected a fragmented message, got %d fragments", len(fragments))
	}
	var receiver DataReassembler
	var received []byte
	completed := false
	for i := len(fragments) - 1; i >= 0; i-- {
		fragment, err := ParseDataFragment(fragments[i])
		if err != nil {
			t.Fatal(err)
		}
		message, done, err := receiver.Add(fragment)
		if err != nil {
			t.Fatal(err)
		}
		if done {
			if completed {
				t.Fatal("message completed more than once")
			}
			received, completed = message, true
		}
	}
	if !completed || !bytes.Equal(received, original) {
		t.Fatalf("reassembled message differs: completed=%v, got %d bytes, want %d", completed, len(received), len(original))
	}
}

func TestFragmentDataEmptyAndMaximum(t *testing.T) {
	for _, data := range [][]byte{nil, bytes.Repeat([]byte{0xa5}, MaxDataMessage)} {
		fragments, err := FragmentData(0, 1, DataReliableOrdered, data)
		if err != nil {
			t.Fatal(err)
		}
		if len(fragments) == 0 {
			t.Fatal("fragmentation produced no packets")
		}
		var receiver DataReassembler
		var got []byte
		for _, encoded := range fragments {
			fragment, err := ParseDataFragment(encoded)
			if err != nil {
				t.Fatal(err)
			}
			message, done, err := receiver.Add(fragment)
			if err != nil {
				t.Fatal(err)
			}
			if done {
				got = message
			}
		}
		if !bytes.Equal(got, data) {
			t.Fatalf("reassembled %d bytes, want %d", len(got), len(data))
		}
	}
	if _, err := FragmentData(0, 2, DataReliableOrdered, make([]byte, MaxDataMessage+1)); err == nil {
		t.Fatal("oversized application message was accepted")
	}
}

func TestParseDataFragmentRejectsInvalidMetadata(t *testing.T) {
	good, err := FragmentData(0, 7, DataReliableOrdered, []byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	bad := append([]byte(nil), good[0]...)
	bad[15] = 0 // count is zero
	if _, err := ParseDataFragment(bad); err == nil {
		t.Fatal("zero fragment count was accepted")
	}
}

func TestDataReassemblerDropReleasesPartialAssembly(t *testing.T) {
	data := bytes.Repeat([]byte{0x5a}, DataFragmentPayloadSize+1)
	var receiver DataReassembler
	for messageID := uint64(0); messageID < maxDataAssemblies; messageID++ {
		fragments, err := FragmentData(0, messageID, DataReliableOrdered, data)
		if err != nil {
			t.Fatal(err)
		}
		fragment, err := ParseDataFragment(fragments[0])
		if err != nil {
			t.Fatal(err)
		}
		if _, complete, err := receiver.Add(fragment); err != nil || complete {
			t.Fatalf("partial assembly %d: complete=%v err=%v", messageID, complete, err)
		}
	}
	fragments, err := FragmentData(0, maxDataAssemblies, DataReliableOrdered, data)
	if err != nil {
		t.Fatal(err)
	}
	fragment, err := ParseDataFragment(fragments[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := receiver.Add(fragment); !errors.Is(err, ErrDataCapacity) {
		t.Fatalf("capacity rejection = %v, want ErrDataCapacity", err)
	}
	receiver.Drop(0, 0)
	if _, complete, err := receiver.Add(fragment); err != nil || complete {
		t.Fatalf("new assembly after Drop: complete=%v err=%v", complete, err)
	}
	last, err := ParseDataFragment(fragments[1])
	if err != nil {
		t.Fatal(err)
	}
	got, complete, err := receiver.Add(last)
	if err != nil || !complete || !bytes.Equal(got, data) {
		t.Fatalf("assembly after capacity retry: complete=%v bytes=%d err=%v", complete, len(got), err)
	}
}

func TestDataChannelsReuseMessageIDsIndependentlyAndPreserveModes(t *testing.T) {
	var receiver DataReassembler
	payload := bytes.Repeat([]byte{0x41}, DataFragmentPayloadSize+7)
	first, err := FragmentData(4, 0, DataReliableOrdered, payload)
	if err != nil {
		t.Fatal(err)
	}
	second, err := FragmentData(9, 0, DataUnreliableUnordered, []byte("other channel"))
	if err != nil {
		t.Fatal(err)
	}
	firstFragment, err := ParseDataFragment(first[0])
	if err != nil {
		t.Fatal(err)
	}
	otherFragment, err := ParseDataFragment(second[0])
	if err != nil {
		t.Fatal(err)
	}
	if firstFragment.ChannelID != 4 || firstFragment.Mode != DataReliableOrdered || otherFragment.ChannelID != 9 || otherFragment.Mode != DataUnreliableUnordered {
		t.Fatalf("channel metadata was not preserved: first=%+v second=%+v", firstFragment, otherFragment)
	}
	if _, complete, err := receiver.Add(firstFragment); err != nil || complete {
		t.Fatalf("first partial channel message: complete=%v err=%v", complete, err)
	}
	gotOther, complete, err := receiver.Add(otherFragment)
	if err != nil || !complete || string(gotOther) != "other channel" {
		t.Fatalf("independent channel message: data=%q complete=%v err=%v", gotOther, complete, err)
	}
	lastFragment, err := ParseDataFragment(first[1])
	if err != nil {
		t.Fatal(err)
	}
	gotFirst, complete, err := receiver.Add(lastFragment)
	if err != nil || !complete || !bytes.Equal(gotFirst, payload) {
		t.Fatalf("reassembled channel message: bytes=%d complete=%v err=%v", len(gotFirst), complete, err)
	}
}

func TestDataMessageWindowRejectsDuplicatesAndKeepsBoundedReordering(t *testing.T) {
	var window DataMessageWindow
	if !window.Accept(100) || !window.Accept(99) || !window.Accept(102) {
		t.Fatal("window rejected a new or reordered message")
	}
	if !window.Seen(99) || window.Accept(99) || window.Accept(102) {
		t.Fatal("window failed to detect a previously accepted message")
	}
	if !window.Accept(166) || !window.Seen(102) || window.Accept(102) {
		t.Fatal("window mishandled a 64-message bitmap shift")
	}
	if !window.Accept(293) || !window.Seen(166) || window.Accept(166) {
		t.Fatal("window mishandled a 127-message bitmap shift")
	}
	if !window.Accept(294) || window.Seen(166) || window.Accept(166) {
		t.Fatal("window did not expire an ID older than its 128-message bound")
	}
}

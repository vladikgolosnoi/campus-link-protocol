package main

import (
	"testing"
	"time"

	"campus-protocol/wire"
)

func TestAudioPacketDropperDropsEveryNthAudioOnly(t *testing.T) {
	var dropper audioPacketDropper
	dropper.every = 3
	started := time.Now()
	makePacket := func(kind wire.Type, sequence uint64) []byte {
		flags := uint16(0)
		if kind == wire.TypeAudio {
			flags = wire.FlagAudioPCM
		}
		header, err := wire.NewHeader(kind, flags, [16]byte{}, sequence, started, 0)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := header.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}

	if dropped, _ := dropper.shouldDrop(makePacket(wire.TypePing, 1)); dropped {
		t.Fatal("diagnostic dropped a control packet")
	}
	for i := 1; i <= 7; i++ {
		dropped, count := dropper.shouldDrop(makePacket(wire.TypeAudio, uint64(i+1)))
		wantDropped := i%3 == 0
		if dropped != wantDropped {
			t.Fatalf("audio packet %d dropped=%v, want %v", i, dropped, wantDropped)
		}
		if dropped && count != uint64(i/3) {
			t.Fatalf("drop count=%d, want %d", count, i/3)
		}
	}
	if dropped, _ := dropper.shouldDrop([]byte("short")); dropped {
		t.Fatal("diagnostic dropped an invalid/short packet")
	}
}

func TestDataPacketDropperDropsOnlyDataAndOnlyTheConfiguredPrefix(t *testing.T) {
	started := time.Now()
	makePacket := func(kind wire.Type, sequence uint64) []byte {
		header, err := wire.NewHeader(kind, 0, [16]byte{}, sequence, started, 0)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := header.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	dropper := &dataPacketDropper{remaining: 2}
	if dropped, _ := dropper.shouldDropFirst(makePacket(wire.TypeDataAbort, 1)); dropped {
		t.Fatal("diagnostic dropped the reliable abort control")
	}
	for i := 1; i <= 3; i++ {
		dropped, count := dropper.shouldDropFirst(makePacket(wire.TypeData, uint64(i+1)))
		if dropped != (i <= 2) {
			t.Fatalf("data packet %d dropped=%v, want %v", i, dropped, i <= 2)
		}
		if dropped && count != uint64(i) {
			t.Fatalf("drop count=%d, want %d", count, i)
		}
	}
}

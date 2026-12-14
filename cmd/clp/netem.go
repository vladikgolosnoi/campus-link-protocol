package main

import (
	"sync"

	"campus-protocol/wire"
)

// audioPacketDropper deterministically drops selected already-encrypted audio
// packets while leaving signaling, keepalives, feedback, and data untouched.
type audioPacketDropper struct {
	mu      sync.Mutex
	every   uint64
	sent    uint64
	dropped uint64
}

type dataPacketDropper struct {
	mu        sync.Mutex
	remaining uint64
	dropped   uint64
}

func (d *audioPacketDropper) shouldDrop(packet []byte) (bool, uint64) {
	if d == nil || d.every == 0 || len(packet) < wire.HeaderSize {
		return false, 0
	}
	header, err := wire.ParseHeader(packet[:wire.HeaderSize])
	if err != nil || header.Type != wire.TypeAudio {
		return false, 0
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sent++
	if d.sent%d.every != 0 {
		return false, 0
	}
	d.dropped++
	return true, d.dropped
}

// shouldDropFirst drops a bounded prefix of application data packets. The
// separate DataAbort control type is intentionally unaffected.
func (d *dataPacketDropper) shouldDropFirst(packet []byte) (bool, uint64) {
	if d == nil || len(packet) < wire.HeaderSize {
		return false, 0
	}
	header, err := wire.ParseHeader(packet[:wire.HeaderSize])
	if err != nil || header.Type != wire.TypeData {
		return false, 0
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.remaining == 0 {
		return false, 0
	}
	d.remaining--
	d.dropped++
	return true, d.dropped
}

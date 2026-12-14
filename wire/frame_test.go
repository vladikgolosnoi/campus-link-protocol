package wire

import (
	"bytes"
	"testing"
	"time"
)

func TestFrameRoundTripAndValidation(t *testing.T) {
	var sid [16]byte
	sid[0] = 9
	started := time.Now()
	header, err := NewHeader(TypeAudio, FlagAudioPCM, sid, 17, started, 4)
	if err != nil {
		t.Fatal(err)
	}
	frame := Frame{Header: header, Payload: []byte{1, 2, 3, 4}}
	encoded, err := frame.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded[:4]) != "CL10" || encoded[4] != 10 {
		t.Fatalf("wire protocol identity = %q version %d; want CL10/10", encoded[:4], encoded[4])
	}
	decoded, err := Parse(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Header != header || !bytes.Equal(decoded.Payload, frame.Payload) {
		t.Fatalf("round trip mismatch: got %#v", decoded)
	}

	encoded[47] = 1
	if _, err := Parse(encoded); err == nil {
		t.Fatal("accepted non-zero reserved header byte")
	}
	oldVersion := append([]byte(nil), encoded...)
	copy(oldVersion[:4], "CLP9")
	oldVersion[47] = 0
	if _, err := Parse(oldVersion); err == nil {
		t.Fatal("accepted a CLP/9 wire packet as CLP/10")
	}
}

func TestDataChannelControlPacketTypeRoundTrips(t *testing.T) {
	started := time.Now()
	var sid [16]byte
	h, err := NewHeader(TypeDataChannel, 0, sid, 1, started, 1)
	if err != nil {
		t.Fatalf("NewHeader rejected data-channel control packet: %v", err)
	}
	encoded, err := (Frame{Header: h, Payload: []byte{0}}).MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary rejected data-channel control packet: %v", err)
	}
	parsed, err := Parse(encoded)
	if err != nil || parsed.Header.Type != TypeDataChannel {
		t.Fatalf("Parse rejected data-channel control packet: type=%d err=%v", parsed.Header.Type, err)
	}

	encoded[5] = byte(TypeTransportFeedback + 1)
	if _, err := Parse(encoded); err == nil {
		t.Fatal("Parse accepted an unknown packet type after data-channel control")
	}
}

func TestVideoCodecFlagsAreDistinguishable(t *testing.T) {
	jpeg, err := NewHeader(TypeVideo, FlagVideoJPEG, [16]byte{}, 1, time.Now(), 0)
	if err != nil || !IsVideoJPEG(jpeg) || IsVideoVP8(jpeg) {
		t.Fatalf("JPEG header codec flags: jpeg=%v vp8=%v err=%v", IsVideoJPEG(jpeg), IsVideoVP8(jpeg), err)
	}
	vp8Header, err := NewHeader(TypeVideo, FlagVideoVP8, [16]byte{}, 1, time.Now(), 0)
	if err != nil || IsVideoJPEG(vp8Header) || !IsVideoVP8(vp8Header) {
		t.Fatalf("VP8 header codec flags: jpeg=%v vp8=%v err=%v", IsVideoJPEG(vp8Header), IsVideoVP8(vp8Header), err)
	}
}

func TestPacketFlagsRejectUndefinedCombinations(t *testing.T) {
	cases := []struct {
		kind  Type
		flags uint16
	}{
		{TypeHandshake, 1},
		{TypeAudio, FlagAudioPCM | FlagAudioOpus},
		{TypeAudio, 1 << 8},
		{TypeVideo, FlagVideoJPEG | FlagVideoVP8},
		{TypeVideo, 1 << 8},
		{TypeData, 1},
		{TypePing, 1 << 1},
		{TypeDataAbort, 1 << 2},
	}
	for _, tc := range cases {
		if _, err := NewHeader(tc.kind, tc.flags, [16]byte{}, 1, time.Now(), 0); err == nil {
			t.Errorf("NewHeader accepted undefined flags %#x for packet type %d", tc.flags, tc.kind)
		}
	}
	valid, err := NewHeader(TypeData, 0, [16]byte{}, 1, time.Now(), 0)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := (Frame{Header: valid}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	encoded[7] = 1
	if _, err := ParseHeader(encoded); err == nil {
		t.Fatal("ParseHeader accepted an undefined data-packet flag")
	}
	for _, tc := range []struct {
		kind  Type
		flags uint16
	}{
		{TypeAudio, FlagAudioPCM},
		{TypeAudio, FlagAudioOpus},
		{TypeVideo, FlagVideoJPEG},
		{TypeVideo, FlagVideoVP8},
		{TypePing, FlagPingNominate},
		{TypeDataAbort, uint16(DataReliableOrdered)},
	} {
		if _, err := NewHeader(tc.kind, tc.flags, [16]byte{}, 1, time.Now(), 0); err != nil {
			t.Errorf("NewHeader rejected defined flags %#x for packet type %d: %v", tc.flags, tc.kind, err)
		}
	}
}

func TestCipherDirectionalRoundTripTamperAndReplay(t *testing.T) {
	a, err := NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	var sid [16]byte
	sid[0] = 7
	ca, cb, fingerprintA, fingerprintB := newTestAuthenticatedCipherPair(t, a, b, sid, "peer-a", "peer-b")
	if fingerprintA == fingerprintB || len(fingerprintA) != 24 || len(fingerprintB) != 24 {
		t.Fatalf("remote identity fingerprints invalid: %q, %q", fingerprintA, fingerprintB)
	}
	started := time.Now()
	header, err := NewHeader(TypeData, 0, sid, 1, started, 5)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := ca.Seal(header, []byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	opened, err := cb.Open(sealed)
	if err != nil || string(opened.Payload) != "hello" {
		t.Fatalf("peer B failed to decrypt peer A packet: %#v, %v", opened, err)
	}
	if _, err := ca.Open(sealed); err == nil {
		t.Fatal("accepted packet with wrong directional key")
	}

	tampered := append([]byte(nil), sealed...)
	tampered[len(tampered)-1] ^= 0x80
	if _, err := cb.Open(tampered); err == nil {
		t.Fatal("accepted modified ciphertext")
	}
	header.Sequence = 2
	sealed, err = cb.Seal(header, []byte("world"))
	if err != nil {
		t.Fatal(err)
	}
	opened, err = ca.Open(sealed)
	if err != nil || string(opened.Payload) != "world" {
		t.Fatalf("peer A failed to decrypt peer B packet: %#v, %v", opened, err)
	}

	var replay ReplayWindow
	if !replay.Accept(9) || !replay.Accept(11) || !replay.Accept(10) {
		t.Fatal("replay window rejected a new in-window sequence")
	}
	if replay.Accept(10) || replay.Accept(11) || !replay.Accept(100) || replay.Accept(35) {
		t.Fatal("replay window accepted duplicate or stale sequence, or rejected a new one")
	}
}

func TestCipherUsesSequenceDerivedEpochKeysAcrossReordering(t *testing.T) {
	a, err := NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	var sid [16]byte
	sid[0] = 0x55
	ca, cb, _, _ := newTestAuthenticatedCipherPair(t, a, b, sid, "peer-a", "peer-b")
	started := time.Now()
	firstEpochHeader, err := NewHeader(TypePing, 0, sid, PacketsPerKeyEpoch, started, 1)
	if err != nil {
		t.Fatal(err)
	}
	nextEpochHeader, err := NewHeader(TypePing, 0, sid, PacketsPerKeyEpoch+1, started, 1)
	if err != nil {
		t.Fatal(err)
	}
	if firstEpochHeader.KeyEpoch != 0 || nextEpochHeader.KeyEpoch != 1 {
		t.Fatalf("sequence key epochs = %d, %d; want 0, 1", firstEpochHeader.KeyEpoch, nextEpochHeader.KeyEpoch)
	}
	firstEpochPacket, err := ca.Seal(firstEpochHeader, []byte{1})
	if err != nil {
		t.Fatal(err)
	}
	nextEpochPacket, err := ca.Seal(nextEpochHeader, []byte{2})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(firstEpochPacket[HeaderSize:], nextEpochPacket[HeaderSize:]) {
		t.Fatal("different key epochs produced identical protected payloads")
	}
	if frame, err := cb.Open(nextEpochPacket); err != nil || frame.Payload[0] != 2 || frame.Header.KeyEpoch != 1 {
		t.Fatalf("could not open first packet from new epoch: %#v, %v", frame, err)
	}
	if frame, err := cb.Open(firstEpochPacket); err != nil || frame.Payload[0] != 1 || frame.Header.KeyEpoch != 0 {
		t.Fatalf("could not open reordered packet from previous epoch: %#v, %v", frame, err)
	}

	tamperedEpoch := append([]byte(nil), nextEpochPacket...)
	tamperedEpoch[45] = 0
	if _, err := cb.Open(tamperedEpoch); err == nil {
		t.Fatal("accepted a packet with an epoch inconsistent with its sequence")
	}
}

func TestCipherForwardRatchetWaitsForAuthenticationAndExpiresOldKeys(t *testing.T) {
	a, err := NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	var sid [16]byte
	sid[0] = 0x71
	ca, cb, _, _ := newTestAuthenticatedCipherPair(t, a, b, sid, "a", "b")
	started := time.Now()
	makePacket := func(seq uint64, payload byte) []byte {
		h, e := NewHeader(TypePing, 0, sid, seq, started, 1)
		if e != nil {
			t.Fatal(e)
		}
		p, e := ca.Seal(h, []byte{payload})
		if e != nil {
			t.Fatal(e)
		}
		return p
	}
	seq1 := PacketsPerKeyEpoch + 1
	seq2 := 2*PacketsPerKeyEpoch + 1
	p0 := makePacket(1, 0)
	p1 := makePacket(seq1, 1)
	p2 := makePacket(seq2, 2)
	bad := append([]byte(nil), p2...)
	bad[len(bad)-1] ^= 1
	if _, err := cb.Open(bad); err == nil {
		t.Fatal("accepted unauthenticated future epoch packet")
	}
	farHeader, err := NewHeader(TypePing, 0, sid, (maxForwardEpochJump+2)*PacketsPerKeyEpoch+1, started, 1)
	if err != nil {
		t.Fatal(err)
	}
	farPacket, err := ca.Seal(farHeader, []byte{3})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cb.Open(farPacket); err != ErrKeyEpochTooFar {
		t.Fatalf("far epoch error=%v, want %v", err, ErrKeyEpochTooFar)
	}
	if f, err := cb.Open(p1); err != nil || f.Payload[0] != 1 {
		t.Fatalf("invalid packet advanced receive ratchet: %#v %v", f, err)
	}
	if f, err := cb.Open(p0); err != nil || f.Payload[0] != 0 {
		t.Fatalf("previous epoch was not retained: %#v %v", f, err)
	}
	if _, err := cb.Open(p2); err != nil {
		t.Fatalf("could not advance receive ratchet: %v", err)
	}
	if _, err := cb.Open(p0); err != ErrKeyEpochExpired {
		t.Fatalf("old epoch error=%v, want %v", err, ErrKeyEpochExpired)
	}
}

func TestKeyEpochForSequenceBoundsAndRejectsReservedZero(t *testing.T) {
	if _, err := KeyEpochForSequence(0); err == nil {
		t.Fatal("accepted reserved packet sequence zero")
	}
	maxEpoch := uint64(^uint32(0))
	lastSequence := (maxEpoch + 1) * PacketsPerKeyEpoch
	if epoch, err := KeyEpochForSequence(lastSequence); err != nil || uint64(epoch) != maxEpoch {
		t.Fatalf("last supported key epoch = %d, %v; want %d", epoch, err, maxEpoch)
	}
	if _, err := KeyEpochForSequence(lastSequence + 1); err != ErrKeyEpochExhausted {
		t.Fatalf("sequence past key epoch limit error = %v, want %v", err, ErrKeyEpochExhausted)
	}
}

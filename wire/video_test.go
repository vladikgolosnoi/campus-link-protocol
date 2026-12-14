package wire

import (
	"bytes"
	"testing"
)

func TestVideoFragmentsReassembleOutOfOrder(t *testing.T) {
	frame := bytes.Repeat([]byte("jpeg"), VideoFragmentDataSize/4+19)
	encoded, err := FragmentVideoFrame(9, frame, 640, 360)
	if err != nil {
		t.Fatal(err)
	}
	fragments := make([]VideoFragment, len(encoded))
	for i := range encoded {
		fragments[i], err = ParseVideoFragment(encoded[i])
		if err != nil {
			t.Fatal(err)
		}
	}
	var reassembler VideoReassembler
	for i := len(fragments) - 1; i >= 0; i-- {
		got, width, height, complete, err := reassembler.Add(fragments[i])
		if err != nil {
			t.Fatal(err)
		}
		if i != 0 && complete {
			t.Fatal("frame completed before all fragments arrived")
		}
		if i == 0 && (!complete || width != 640 || height != 360 || !bytes.Equal(got, frame)) {
			t.Fatal("reassembled frame differs from source")
		}
	}
}

func TestFragmentVideoFrameRejectsOversize(t *testing.T) {
	tooLarge := make([]byte, MaxVideoFrameSize+1)
	if _, err := FragmentVideoFrame(1, tooLarge, 640, 360); err == nil {
		t.Fatal("oversized JPEG frame was accepted")
	}
}

func TestVideoFragmentRejectsInvalidLengths(t *testing.T) {
	invalid := VideoFragment{FrameID: 1, Count: 1, Total: 2, Width: 1, Height: 1, Data: []byte{1}}
	if _, err := invalid.MarshalBinary(); err == nil {
		t.Fatal("accepted short fragment")
	}
	if _, err := ParseVideoFragment(make([]byte, VideoFragmentHeaderSize-1)); err == nil {
		t.Fatal("accepted short header")
	}
}

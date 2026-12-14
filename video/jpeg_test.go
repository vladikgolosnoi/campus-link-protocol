package video

import "testing"

func TestSyntheticVideoFrameIsBoundedAndDecodable(t *testing.T) {
	frame, width, height, err := TestPatternJPEG(17)
	if err != nil {
		t.Fatal(err)
	}
	if len(frame) > videoFrameMax {
		t.Fatalf("test frame size = %d, exceeds %d", len(frame), videoFrameMax)
	}
	if err := ValidateJPEGFrame(frame, width, height); err != nil {
		t.Fatalf("synthetic frame validation: %v", err)
	}
	if err := ValidateJPEGFrame(frame, width+1, height); err == nil {
		t.Fatal("accepted mismatched frame dimensions")
	}
}

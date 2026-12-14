package wire

import "testing"

func TestDataAbortRoundTripAndValidation(t *testing.T) {
	want := DataAbort{ChannelID: 0x1234, MessageID: 0x0102030405060708}
	got, err := ParseDataAbort(want.MarshalBinary())
	if err != nil || got != want {
		t.Fatalf("ParseDataAbort() = %+v, %v; want %+v", got, err, want)
	}
	if _, err := ParseDataAbort(make([]byte, DataAbortPayloadSize-1)); err == nil {
		t.Fatal("accepted a truncated data-abort payload")
	}
}

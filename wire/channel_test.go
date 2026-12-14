package wire

import "testing"

func TestDataChannelControlRoundTripsEveryOperation(t *testing.T) {
	cases := []DataChannelControl{
		{ChannelID: 1, Operation: DataChannelOpen, Mode: DataReliableOrdered, Label: "chat"},
		{ChannelID: 65535, Operation: DataChannelOpenAck, Mode: DataUnreliableUnordered, Label: "telemetry"},
		{ChannelID: 12, Operation: DataChannelOpen, Mode: DataUnreliableOrdered, Label: "ordered-events"},
		{ChannelID: 9, Operation: DataChannelClose, Mode: DataReliableUnordered},
		{ChannelID: 9, Operation: DataChannelCloseAck, Mode: DataReliableUnordered},
		{ChannelID: 3, Operation: DataChannelReject, Mode: DataReliableOrdered, Reason: DataChannelRejectModeMismatch},
	}
	for _, want := range cases {
		encoded, err := want.MarshalBinary()
		if err != nil {
			t.Fatalf("marshal %+v: %v", want, err)
		}
		got, err := ParseDataChannelControl(encoded)
		if err != nil || got != want {
			t.Errorf("round trip = %+v, %v; want %+v", got, err, want)
		}
	}
}

func TestDataChannelControlRejectsMalformedPayloads(t *testing.T) {
	valid, err := (DataChannelControl{ChannelID: 1, Operation: DataChannelOpen, Mode: DataReliableOrdered, Label: "chat"}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func([]byte) []byte{
		"truncated":             func(b []byte) []byte { return b[:len(b)-1] },
		"channel zero":          func(b []byte) []byte { b[0], b[1] = 0, 0; return b },
		"unknown operation":     func(b []byte) []byte { b[2] = 99; return b },
		"invalid mode":          func(b []byte) []byte { b[3] = 99; return b },
		"reserved byte":         func(b []byte) []byte { b[6] = 1; return b },
		"label length mismatch": func(b []byte) []byte { b[5]++; return b },
		"invalid utf8 label":    func(b []byte) []byte { b[8] = 0xff; return b },
		"open carries reject":   func(b []byte) []byte { b[4] = byte(DataChannelRejectUnknown); return b },
		"reject missing reason": func(b []byte) []byte {
			b[2], b[3], b[4], b[5] = byte(DataChannelReject), byte(DataReliableOrdered), 0, 0
			return b[:8]
		},
	} {
		t.Run(name, func(t *testing.T) {
			candidate := append([]byte(nil), valid...)
			candidate = mutate(candidate)
			if _, err := ParseDataChannelControl(candidate); err == nil {
				t.Fatal("accepted malformed data-channel control")
			}
		})
	}
}

package wire

import (
	"encoding/binary"
	"errors"
)

const DataAbortPayloadSize = 10

var ErrDataAbort = errors.New("malformed CLP data abort")

// DataAbort tells the remote ordered channel to skip a message that exhausted
// its retransmission budget. The enclosing CLP packet is authenticated and
// retransmitted until its ordinary packet ACK arrives.
type DataAbort struct {
	ChannelID uint16
	MessageID uint64
}

func (a DataAbort) MarshalBinary() []byte {
	b := make([]byte, DataAbortPayloadSize)
	binary.BigEndian.PutUint16(b[:2], a.ChannelID)
	binary.BigEndian.PutUint64(b[2:], a.MessageID)
	return b
}

func ParseDataAbort(b []byte) (DataAbort, error) {
	if len(b) != DataAbortPayloadSize {
		return DataAbort{}, ErrDataAbort
	}
	return DataAbort{ChannelID: binary.BigEndian.Uint16(b[:2]), MessageID: binary.BigEndian.Uint64(b[2:])}, nil
}

package wire

import (
	"encoding/binary"
	"errors"
	"unicode/utf8"
)

const (
	DataChannelControlHeaderSize = 8
	MaxDataChannelLabel          = 64
)

type DataChannelOperation uint8

const (
	DataChannelOpen DataChannelOperation = iota + 1
	DataChannelOpenAck
	DataChannelClose
	DataChannelCloseAck
	DataChannelReject
)

type DataChannelRejectReason uint8

const (
	DataChannelRejectUnknown DataChannelRejectReason = iota + 1
	DataChannelRejectModeMismatch
	DataChannelRejectCapacity
	DataChannelRejectClosed
)

var ErrDataChannelControl = errors.New("malformed CLP data-channel control")

// DataChannelControl negotiates the lifetime and delivery mode of an
// application data channel. OPEN and CLOSE are retransmitted until their
// corresponding ACK or REJECT arrives.
type DataChannelControl struct {
	ChannelID uint16
	Operation DataChannelOperation
	Mode      DataMode
	Reason    DataChannelRejectReason
	Label     string
}

func (c DataChannelControl) MarshalBinary() ([]byte, error) {
	if c.ChannelID == 0 || c.Mode > DataUnreliableOrdered || len(c.Label) > MaxDataChannelLabel || !utf8.ValidString(c.Label) {
		return nil, ErrDataChannelControl
	}
	switch c.Operation {
	case DataChannelOpen, DataChannelOpenAck:
		if c.Reason != 0 || c.Label == "" {
			return nil, ErrDataChannelControl
		}
	case DataChannelClose, DataChannelCloseAck:
		if c.Reason != 0 || c.Label != "" {
			return nil, ErrDataChannelControl
		}
	case DataChannelReject:
		if c.Reason < DataChannelRejectUnknown || c.Reason > DataChannelRejectClosed || c.Label != "" {
			return nil, ErrDataChannelControl
		}
	default:
		return nil, ErrDataChannelControl
	}
	b := make([]byte, DataChannelControlHeaderSize+len(c.Label))
	binary.BigEndian.PutUint16(b[:2], c.ChannelID)
	b[2] = byte(c.Operation)
	b[3] = byte(c.Mode)
	b[4] = byte(c.Reason)
	b[5] = byte(len(c.Label))
	copy(b[DataChannelControlHeaderSize:], c.Label)
	return b, nil
}

func ParseDataChannelControl(b []byte) (DataChannelControl, error) {
	if len(b) < DataChannelControlHeaderSize || b[6] != 0 || b[7] != 0 {
		return DataChannelControl{}, ErrDataChannelControl
	}
	labelLen := int(b[5])
	if labelLen > MaxDataChannelLabel || len(b) != DataChannelControlHeaderSize+labelLen {
		return DataChannelControl{}, ErrDataChannelControl
	}
	c := DataChannelControl{
		ChannelID: binary.BigEndian.Uint16(b[:2]), Operation: DataChannelOperation(b[2]),
		Mode: DataMode(b[3]), Reason: DataChannelRejectReason(b[4]), Label: string(b[DataChannelControlHeaderSize:]),
	}
	if _, err := c.MarshalBinary(); err != nil {
		return DataChannelControl{}, err
	}
	return c, nil
}

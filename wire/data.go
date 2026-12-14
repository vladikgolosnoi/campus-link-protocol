package wire

import (
	"encoding/binary"
	"errors"
	"sync"
	"time"
)

// DataPayloadHeaderSize is the v4 channel/message metadata prefix.
const DataPayloadHeaderSize = 20

// MaxDataMessage is the maximum reassembled application message (64 KiB).
const MaxDataMessage = 64 * 1024
const MaxDataChannels = 256

const (
	DataFragmentPayloadSize = MaxPayload - DataPayloadHeaderSize
	maxDataAssemblies       = 16
	maxDataAssemblyBytes    = 1024 * 1024
	dataAssemblyTTL         = 30 * time.Second
	unreliableAssemblyTTL   = 2 * time.Second
)

type DataMode uint8

const (
	DataUnreliableUnordered DataMode = iota
	DataReliableUnordered
	DataReliableOrdered
	DataUnreliableOrdered
)

func (m DataMode) Reliable() bool { return m == DataReliableUnordered || m == DataReliableOrdered }
func (m DataMode) Ordered() bool  { return m == DataReliableOrdered || m == DataUnreliableOrdered }

var (
	ErrDataFragment = errors.New("malformed CLP data fragment")
	ErrDataCapacity = errors.New("CLP data reassembly capacity exceeded")
)

// DataMessageWindow remembers aborted IDs so delayed fragments cannot reopen
// an abandoned message; the 128-message history stays bounded per channel.
type DataMessageWindow struct {
	highest     uint64
	seen        [2]uint64
	initialized bool
}

func (w *DataMessageWindow) Seen(messageID uint64) bool {
	if w == nil || !w.initialized || messageID > w.highest {
		return false
	}
	delta := w.highest - messageID
	if delta >= 128 {
		return false
	}
	return w.seen[delta/64]&(uint64(1)<<(delta%64)) != 0
}

func (w *DataMessageWindow) Accept(messageID uint64) bool {
	if w == nil {
		return false
	}
	if !w.initialized {
		w.highest, w.seen, w.initialized = messageID, [2]uint64{1, 0}, true
		return true
	}
	if messageID > w.highest {
		shift := messageID - w.highest
		switch {
		case shift >= 128:
			w.seen = [2]uint64{}
		case shift >= 64:
			w.seen = [2]uint64{0, w.seen[0] << (shift - 64)}
		default:
			w.seen = [2]uint64{
				w.seen[0] << shift,
				w.seen[1]<<shift | w.seen[0]>>(64-shift),
			}
		}
		w.highest = messageID
		w.seen[0] |= 1
		return true
	}
	delta := w.highest - messageID
	if delta >= 128 {
		return false
	}
	mask := uint64(1) << (delta % 64)
	word := delta / 64
	if w.seen[word]&mask != 0 {
		return false
	}
	w.seen[word] |= mask
	return true
}

// DataFragment is one part of a message on a multiplexed data channel. The
// channel ID and delivery mode are repeated so each fragment is independently
// parseable, even when messages from many channels interleave.
type DataFragment struct {
	ChannelID   uint16
	Mode        DataMode
	MessageID   uint64
	Index       uint16
	Count       uint16
	TotalLength uint32
	Data        []byte
}

func (f DataFragment) MarshalBinary() ([]byte, error) {
	if f.TotalLength > MaxDataMessage || f.Mode > DataUnreliableOrdered || f.Count == 0 || f.Index >= f.Count || len(f.Data) > DataFragmentPayloadSize {
		return nil, ErrDataFragment
	}
	expectedCount := (int(f.TotalLength) + DataFragmentPayloadSize - 1) / DataFragmentPayloadSize
	if expectedCount == 0 {
		expectedCount = 1
	}
	if int(f.Count) != expectedCount {
		return nil, ErrDataFragment
	}
	expectedLength := DataFragmentPayloadSize
	if f.Index == f.Count-1 {
		expectedLength = int(f.TotalLength) - int(f.Index)*DataFragmentPayloadSize
		if expectedLength < 0 {
			return nil, ErrDataFragment
		}
	}
	if len(f.Data) != expectedLength {
		return nil, ErrDataFragment
	}
	b := make([]byte, DataPayloadHeaderSize+len(f.Data))
	binary.BigEndian.PutUint16(b[:2], f.ChannelID)
	b[2] = byte(f.Mode)
	// Byte 3 is reserved and must remain zero.
	binary.BigEndian.PutUint64(b[4:12], f.MessageID)
	binary.BigEndian.PutUint16(b[12:14], f.Index)
	binary.BigEndian.PutUint16(b[14:16], f.Count)
	binary.BigEndian.PutUint32(b[16:20], f.TotalLength)
	copy(b[20:], f.Data)
	return b, nil
}

func ParseDataFragment(b []byte) (DataFragment, error) {
	if len(b) < DataPayloadHeaderSize || b[2] > byte(DataUnreliableOrdered) || b[3] != 0 {
		return DataFragment{}, ErrDataFragment
	}
	f := DataFragment{
		ChannelID:   binary.BigEndian.Uint16(b[:2]),
		Mode:        DataMode(b[2]),
		MessageID:   binary.BigEndian.Uint64(b[4:12]),
		Index:       binary.BigEndian.Uint16(b[12:14]),
		Count:       binary.BigEndian.Uint16(b[14:16]),
		TotalLength: binary.BigEndian.Uint32(b[16:20]),
		Data:        append([]byte(nil), b[20:]...),
	}
	if _, err := f.MarshalBinary(); err != nil {
		return DataFragment{}, err
	}
	return f, nil
}

func FragmentData(channelID uint16, messageID uint64, mode DataMode, data []byte) ([][]byte, error) {
	if len(data) > MaxDataMessage || mode > DataUnreliableOrdered {
		return nil, ErrDataFragment
	}
	count := (len(data) + DataFragmentPayloadSize - 1) / DataFragmentPayloadSize
	if count == 0 {
		count = 1
	}
	fragments := make([][]byte, 0, count)
	for i := 0; i < count; i++ {
		start := i * DataFragmentPayloadSize
		end := min(start+DataFragmentPayloadSize, len(data))
		fragment, err := (DataFragment{
			ChannelID: channelID, Mode: mode, MessageID: messageID,
			Index: uint16(i), Count: uint16(count),
			TotalLength: uint32(len(data)), Data: data[start:end],
		}).MarshalBinary()
		if err != nil {
			return nil, err
		}
		fragments = append(fragments, fragment)
	}
	return fragments, nil
}

type dataMessageKey struct {
	channelID uint16
	messageID uint64
}

type dataAssembly struct {
	mode      DataMode
	count     uint16
	total     uint32
	fragments [][]byte
	received  int
	bytes     int
	updated   time.Time
	ttl       time.Duration
}

// DataReassembler bounds both message size and aggregate unfinished data.
// The receiver owns one instance per CLP session, with independent IDs per
// channel.
type DataReassembler struct {
	mu         sync.Mutex
	assemblies map[dataMessageKey]*dataAssembly
	bytes      int
}

func (r *DataReassembler) Add(fragment DataFragment) ([]byte, bool, error) {
	encoded, err := fragment.MarshalBinary()
	if err != nil {
		return nil, false, err
	}
	fragment.Data = encoded[DataPayloadHeaderSize:]
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.assemblies == nil {
		r.assemblies = make(map[dataMessageKey]*dataAssembly)
	}
	now := time.Now()
	r.expireLocked(now)
	key := dataMessageKey{channelID: fragment.ChannelID, messageID: fragment.MessageID}
	a := r.assemblies[key]
	if a == nil {
		if len(r.assemblies) >= maxDataAssemblies || r.bytes+len(fragment.Data) > maxDataAssemblyBytes {
			return nil, false, ErrDataCapacity
		}
		ttl := dataAssemblyTTL
		if !fragment.Mode.Reliable() {
			ttl = unreliableAssemblyTTL
		}
		a = &dataAssembly{mode: fragment.Mode, count: fragment.Count, total: fragment.TotalLength, fragments: make([][]byte, fragment.Count), ttl: ttl}
		r.assemblies[key] = a
	} else if a.mode != fragment.Mode || a.count != fragment.Count || a.total != fragment.TotalLength {
		return nil, false, ErrDataFragment
	}
	if old := a.fragments[fragment.Index]; old != nil {
		return nil, false, nil
	}
	if r.bytes+len(fragment.Data) > maxDataAssemblyBytes {
		return nil, false, ErrDataCapacity
	}
	a.updated = now
	part := make([]byte, len(fragment.Data))
	copy(part, fragment.Data)
	a.fragments[fragment.Index] = part
	a.received++
	a.bytes += len(fragment.Data)
	r.bytes += len(fragment.Data)
	if a.received != int(a.count) {
		return nil, false, nil
	}
	message := make([]byte, 0, a.total)
	for _, part := range a.fragments {
		message = append(message, part...)
	}
	delete(r.assemblies, key)
	r.bytes -= a.bytes
	if len(message) != int(a.total) {
		return nil, false, ErrDataFragment
	}
	return message, true, nil
}

// Drop releases a partial message after its metadata fails validation.
func (r *DataReassembler) Drop(channelID uint16, messageID uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := dataMessageKey{channelID: channelID, messageID: messageID}
	a := r.assemblies[key]
	if a == nil {
		return
	}
	delete(r.assemblies, key)
	r.bytes -= a.bytes
}

func (r *DataReassembler) expireLocked(now time.Time) {
	for key, a := range r.assemblies {
		if now.Sub(a.updated) > a.ttl {
			delete(r.assemblies, key)
			r.bytes -= a.bytes
		}
	}
}

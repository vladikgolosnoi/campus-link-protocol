package main

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"campus-protocol/wire"
)

type dataCommandKind uint8

const (
	dataCommandSend dataCommandKind = iota
	dataCommandConfigure
	dataCommandList
	dataCommandClose
	dataCommandQuit
)

type dataCommand struct {
	kind      dataCommandKind
	channelID uint16
	mode      wire.DataMode
	label     string
	message   string
}

type orderedDataChannel struct {
	next     uint64
	ready    map[uint64][]byte
	skipped  map[uint64]struct{}
	gapSince time.Time
}

const unreliableOrderedGapTimeout = 250 * time.Millisecond

type dataChannelLifecycle uint8

const (
	channelOpening dataChannelLifecycle = iota + 1
	channelOpen
	channelClosing
	channelClosed
	channelFailed
)

type negotiatedDataChannel struct {
	mode      wire.DataMode
	label     string
	state     dataChannelLifecycle
	initiated bool
}

// dataChannelRegistry serializes local and remote channel negotiation. Channel
// zero is the protocol-defined, always-open ordered chat channel.
type dataChannelRegistry struct {
	mu       sync.RWMutex
	channels map[uint16]negotiatedDataChannel
}

func newDataChannelRegistry() *dataChannelRegistry {
	return &dataChannelRegistry{channels: map[uint16]negotiatedDataChannel{
		0: {mode: wire.DataReliableOrdered, label: "default", state: channelOpen},
	}}
}

func (r *dataChannelRegistry) beginOpen(id uint16, mode wire.DataMode, label string) (bool, error) {
	if id == 0 || mode > wire.DataUnreliableOrdered || label == "" || len(label) > wire.MaxDataChannelLabel {
		return false, errors.New("неверные параметры канала данных")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if ch, ok := r.channels[id]; ok {
		if ch.mode != mode || ch.label != label {
			return false, errors.New("режим и название канала уже зафиксированы")
		}
		switch ch.state {
		case channelOpen:
			return false, nil
		case channelOpening:
			return ch.initiated, nil
		default:
			return false, errors.New("номер закрытого канала нельзя использовать повторно в этом звонке")
		}
	}
	if len(r.channels) >= wire.MaxDataChannels {
		return false, errors.New("достигнут предел числа каналов данных")
	}
	r.channels[id] = negotiatedDataChannel{mode: mode, label: label, state: channelOpening, initiated: true}
	return true, nil
}

func (r *dataChannelRegistry) acceptOpen(id uint16, mode wire.DataMode, label string) (bool, wire.DataChannelRejectReason) {
	if id == 0 || mode > wire.DataUnreliableOrdered || label == "" || len(label) > wire.MaxDataChannelLabel {
		return false, wire.DataChannelRejectUnknown
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if ch, ok := r.channels[id]; ok {
		if ch.mode != mode || ch.label != label {
			return false, wire.DataChannelRejectModeMismatch
		}
		if ch.state == channelClosed || ch.state == channelClosing {
			return false, wire.DataChannelRejectClosed
		}
		ch.state = channelOpen
		r.channels[id] = ch
		return true, 0
	}
	if len(r.channels) >= wire.MaxDataChannels {
		return false, wire.DataChannelRejectCapacity
	}
	r.channels[id] = negotiatedDataChannel{mode: mode, label: label, state: channelOpen}
	return true, 0
}

func (r *dataChannelRegistry) confirmOpen(id uint16, mode wire.DataMode, label string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	ch, ok := r.channels[id]
	if !ok || ch.mode != mode || ch.label != label || (ch.state != channelOpening && ch.state != channelOpen) {
		return false
	}
	ch.state = channelOpen
	r.channels[id] = ch
	return true
}

func (r *dataChannelRegistry) rejectOpen(id uint16, mode wire.DataMode) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	ch, ok := r.channels[id]
	if !ok || ch.mode != mode || ch.state != channelOpening {
		return false
	}
	ch.state = channelClosed
	r.channels[id] = ch
	return true
}

func (r *dataChannelRegistry) timeoutControl(id uint16, operation wire.DataChannelOperation, mode wire.DataMode) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	ch, ok := r.channels[id]
	if !ok || ch.mode != mode {
		return false
	}
	switch operation {
	case wire.DataChannelOpen:
		if ch.state != channelOpening {
			return false
		}
	case wire.DataChannelClose:
		if ch.state != channelClosing {
			return false
		}
	default:
		return false
	}
	ch.state = channelFailed
	r.channels[id] = ch
	return true
}

func (r *dataChannelRegistry) beginClose(id uint16) (wire.DataMode, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ch, ok := r.channels[id]
	if id == 0 || !ok || ch.state != channelOpen {
		return 0, false
	}
	ch.state = channelClosing
	r.channels[id] = ch
	return ch.mode, true
}

func (r *dataChannelRegistry) acceptClose(id uint16, mode wire.DataMode) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	ch, ok := r.channels[id]
	if id == 0 || !ok || ch.mode != mode {
		return false
	}
	ch.state = channelClosed
	r.channels[id] = ch
	return true
}

func (r *dataChannelRegistry) confirmClose(id uint16, mode wire.DataMode) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	ch, ok := r.channels[id]
	if !ok || ch.mode != mode || (ch.state != channelClosing && ch.state != channelClosed) {
		return false
	}
	ch.state = channelClosed
	r.channels[id] = ch
	return true
}

func (r *dataChannelRegistry) canSend(id uint16, mode wire.DataMode) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ch, ok := r.channels[id]
	return ok && ch.state == channelOpen && ch.mode == mode
}

func (r *dataChannelRegistry) canReceive(id uint16, mode wire.DataMode) bool {
	return r.canSend(id, mode)
}

func (r *dataChannelRegistry) snapshot() map[uint16]negotiatedDataChannel {
	r.mu.RLock()
	defer r.mu.RUnlock()
	channels := make(map[uint16]negotiatedDataChannel, len(r.channels))
	for id, channel := range r.channels {
		channels[id] = channel
	}
	return channels
}

func (r *dataChannelRegistry) modeFor(id uint16) (wire.DataMode, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	channel, ok := r.channels[id]
	return channel.mode, ok
}

func (c *orderedDataChannel) add(messageID uint64, message []byte) [][]byte {
	if messageID < c.next {
		return nil
	}
	if c.ready == nil {
		c.ready = make(map[uint64][]byte)
	}
	c.ready[messageID] = message
	return c.drain()
}

func (c *orderedDataChannel) skip(messageID uint64) [][]byte {
	if messageID < c.next {
		return nil
	}
	if c.skipped == nil {
		c.skipped = make(map[uint64]struct{})
	}
	delete(c.ready, messageID)
	c.skipped[messageID] = struct{}{}
	return c.drain()
}

func (c *orderedDataChannel) isSkipped(messageID uint64) bool {
	_, skipped := c.skipped[messageID]
	return skipped
}

// skipExpiredGap releases a later complete unreliable-ordered message after
// giving missing predecessors a short window to arrive over reordered UDP.
func (c *orderedDataChannel) skipExpiredGap(now time.Time, wait time.Duration) (from, to uint64, delivered [][]byte) {
	if c.gapSince.IsZero() || now.Sub(c.gapSince) < wait || len(c.ready) == 0 {
		return 0, 0, nil
	}
	var first uint64
	found := false
	for messageID := range c.ready {
		if messageID > c.next && (!found || messageID < first) {
			first, found = messageID, true
		}
	}
	if !found {
		return 0, 0, nil
	}
	from, to = c.next, first
	c.next = first
	c.gapSince = time.Time{}
	delivered = c.drain()
	return from, to, delivered
}

func (c *orderedDataChannel) drain() [][]byte {
	var delivered [][]byte
	for {
		if _, ok := c.skipped[c.next]; ok {
			delete(c.skipped, c.next)
			delete(c.ready, c.next)
			c.next++
			continue
		}
		message, ok := c.ready[c.next]
		if !ok {
			break
		}
		delete(c.ready, c.next)
		delivered = append(delivered, message)
		c.next++
	}
	if len(c.ready) == 0 {
		c.gapSince = time.Time{}
	} else if _, waitingForNext := c.ready[c.next]; !waitingForNext && c.gapSince.IsZero() {
		c.gapSince = time.Now()
	}
	return delivered
}

func parseDataCommand(line string) (dataCommand, error) {
	line = strings.TrimSpace(line)
	if line == "/quit" {
		return dataCommand{kind: dataCommandQuit}, nil
	}
	if line == "/channels" {
		return dataCommand{kind: dataCommandList}, nil
	}
	if strings.HasPrefix(line, "/close ") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return dataCommand{}, errors.New("формат: /close <номер>")
		}
		id, err := parseDataChannelID(fields[1])
		if err != nil || id == 0 {
			return dataCommand{}, errors.New("номер канала должен быть целым числом от 1 до 65535")
		}
		return dataCommand{kind: dataCommandClose, channelID: id}, nil
	}
	if strings.HasPrefix(line, "/channel ") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			return dataCommand{}, errors.New("формат: /channel <номер> <режим> [название]")
		}
		id, err := parseDataChannelID(fields[1])
		if err != nil {
			return dataCommand{}, err
		}
		mode, err := parseDataMode(fields[2])
		if err != nil {
			return dataCommand{}, err
		}
		label := fmt.Sprintf("channel-%d", id)
		modeOffset := strings.Index(line, fields[2]) + len(fields[2])
		if modeOffset > len(fields[2]) {
			if customLabel := strings.TrimSpace(line[modeOffset:]); customLabel != "" {
				label = customLabel
			}
		}
		if !utf8.ValidString(label) || len(label) > wire.MaxDataChannelLabel {
			return dataCommand{}, fmt.Errorf("название канала должно быть строкой UTF-8 не длиннее %d байт", wire.MaxDataChannelLabel)
		}
		return dataCommand{kind: dataCommandConfigure, channelID: id, mode: mode, label: label}, nil
	}
	if strings.HasPrefix(line, "/send ") {
		fields := strings.SplitN(line, " ", 3)
		if len(fields) != 3 || strings.TrimSpace(fields[2]) == "" {
			return dataCommand{}, errors.New("формат: /send <номер> <сообщение>")
		}
		id, err := parseDataChannelID(strings.TrimSpace(fields[1]))
		if err != nil {
			return dataCommand{}, err
		}
		return dataCommand{kind: dataCommandSend, channelID: id, mode: wire.DataReliableOrdered, message: strings.TrimSpace(fields[2])}, nil
	}
	if line == "" {
		return dataCommand{}, nil
	}
	return dataCommand{kind: dataCommandSend, channelID: 0, mode: wire.DataReliableOrdered, message: line}, nil
}

func parseDataChannelID(raw string) (uint16, error) {
	id, err := strconv.ParseUint(raw, 10, 16)
	if err != nil {
		return 0, errors.New("номер канала должен быть целым числом от 0 до 65535")
	}
	return uint16(id), nil
}

func parseDataMode(raw string) (wire.DataMode, error) {
	switch raw {
	case "unreliable-unordered":
		return wire.DataUnreliableUnordered, nil
	case "reliable-unordered":
		return wire.DataReliableUnordered, nil
	case "reliable-ordered":
		return wire.DataReliableOrdered, nil
	case "unreliable-ordered":
		return wire.DataUnreliableOrdered, nil
	default:
		return 0, errors.New("режим: reliable-ordered, reliable-unordered, unreliable-ordered или unreliable-unordered")
	}
}

func dataModeName(mode wire.DataMode) string {
	switch mode {
	case wire.DataUnreliableUnordered:
		return "unreliable-unordered"
	case wire.DataReliableUnordered:
		return "reliable-unordered"
	case wire.DataUnreliableOrdered:
		return "unreliable-ordered"
	default:
		return "reliable-ordered"
	}
}

func formatDataChannels(channels map[uint16]negotiatedDataChannel) string {
	ids := make([]int, 0, len(channels))
	for id := range channels {
		ids = append(ids, int(id))
	}
	sort.Ints(ids)
	var b strings.Builder
	for i, id := range ids {
		if i > 0 {
			b.WriteString(", ")
		}
		channel := channels[uint16(id)]
		fmt.Fprintf(&b, "%d (%s, %s, %q)", id, dataModeName(channel.mode), dataChannelStateName(channel.state), channel.label)
	}
	return b.String()
}

func dataChannelStateName(state dataChannelLifecycle) string {
	switch state {
	case channelOpening:
		return "opening"
	case channelOpen:
		return "open"
	case channelClosing:
		return "closing"
	case channelClosed:
		return "closed"
	case channelFailed:
		return "failed"
	default:
		return "unknown"
	}
}

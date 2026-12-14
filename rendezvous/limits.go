package rendezvous

import "time"

const maxServerClients = 512

func (h *Hub) acquireConnection() bool {
	h.admissionMu.Lock()
	defer h.admissionMu.Unlock()
	if h.connections >= maxServerClients {
		return false
	}
	h.connections++
	return true
}

func (h *Hub) releaseConnection() {
	h.admissionMu.Lock()
	h.connections--
	h.admissionMu.Unlock()
}

// Общий предел для UDP discovery/регистрации: 200 пакетов/с, всплеск 400.
// Используется только единственным циклом чтения UDP, не медиарелеем.
type packetBudget struct {
	tokens  float64
	updated time.Time
}

func (b *packetBudget) allow(now time.Time) bool {
	if b.updated.IsZero() {
		b.tokens = 400
	} else {
		b.tokens += now.Sub(b.updated).Seconds() * 200
	}
	if b.tokens > 400 {
		b.tokens = 400
	}
	b.updated = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

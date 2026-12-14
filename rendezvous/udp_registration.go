package rendezvous

import (
	"bytes"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"log"
	"net"
	"time"
)

const registrationSize = 77

// Регистрация требует одновременно владения ключом участника и доступности
// исходного UDP-адреса. Cookie связан с адресом, портом и временем; сервер
// не хранит неподтверждённые запросы. Ответ не превышает размер запроса.
func NewUDPRegistrationRequest(peerID string) ([]byte, error) {
	id, err := hex.DecodeString(peerID)
	if err != nil || len(id) != 16 {
		return nil, errors.New("invalid registration peer")
	}
	p := make([]byte, registrationSize)
	copy(p, "CLPU")
	p[4] = 1
	copy(p[5:21], id)
	_, err = rand.Read(p[21:37])
	return p, err
}

func SignUDPRegistration(challenge, request []byte, key ed25519.PrivateKey) []byte {
	if len(challenge) != registrationSize || len(request) != registrationSize ||
		string(challenge[:4]) != "CLPU" || challenge[4] != 2 ||
		!bytes.Equal(challenge[5:37], request[5:37]) || len(key) != ed25519.PrivateKeySize {
		return nil
	}
	proof := append([]byte(nil), challenge...)
	proof = append(proof, ed25519.Sign(key, challenge)...)
	proof[4] = 3
	return proof
}

// Вызывается с h.mu. Отдельный ключ cookie никогда не покидает сервер.
func (h *Hub) registrationMAC(prefix []byte, addr net.Addr) []byte {
	mac := hmac.New(sha256.New, h.registrationKey[:])
	mac.Write([]byte("CLP UDP registration v1\x00"))
	mac.Write(prefix)
	mac.Write([]byte(addr.String()))
	return mac.Sum(nil)
}

func (h *Hub) handleUDPRegistration(packet []byte, addr net.Addr, now time.Time) []byte {
	if (len(packet) != registrationSize && len(packet) != registrationSize+ed25519.SignatureSize) || string(packet[:4]) != "CLPU" {
		return nil
	}
	udp, ok := addr.(*net.UDPAddr)
	if !ok {
		return nil
	}
	id := hex.EncodeToString(packet[5:21])
	h.mu.Lock()
	c := h.clients[id]
	if c == nil { // allow a bounded, stateless challenge before signaling join
		if packet[4] != 1 || len(packet) != registrationSize {
			h.mu.Unlock()
			return nil
		}
		if !h.registrationKeyReady {
			if _, err := rand.Read(h.registrationKey[:]); err != nil {
				h.mu.Unlock()
				return nil
			}
			h.registrationKeyReady = true
		}
		challenge := append([]byte(nil), packet...)
		challenge[4] = 2
		binary.BigEndian.PutUint64(challenge[37:45], uint64(now.Unix()))
		copy(challenge[45:], h.registrationMAC(challenge[:45], addr))
		h.mu.Unlock()
		return challenge
	}
	if !h.registrationKeyReady {
		if _, err := rand.Read(h.registrationKey[:]); err != nil {
			h.mu.Unlock()
			return nil
		}
		h.registrationKeyReady = true
	}
	if packet[4] == 1 && len(packet) == registrationSize {
		if h.udpRegistrationDiag == nil {
			h.udpRegistrationDiag = make(map[string]bool)
		}
		if !h.udpRegistrationDiag[id] {
			h.udpRegistrationDiag[id] = true
			log.Printf("CLP UDP endpoint registration requested")
		}
		challenge := append([]byte(nil), packet...)
		challenge[4] = 2
		binary.BigEndian.PutUint64(challenge[37:45], uint64(now.Unix()))
		copy(challenge[45:], h.registrationMAC(challenge[:45], addr))
		h.mu.Unlock()
		return challenge
	}
	if packet[4] != 3 || len(packet) != registrationSize+ed25519.SignatureSize {
		h.mu.Unlock()
		return nil
	}
	challenge := append([]byte(nil), packet[:registrationSize]...)
	challenge[4] = 2
	issued := binary.BigEndian.Uint64(challenge[37:45])
	current := uint64(now.Unix())
	key, err := hex.DecodeString(c.registrationKey)
	if issued > current || current-issued > 30 ||
		!hmac.Equal(challenge[45:], h.registrationMAC(challenge[:45], addr)) ||
		err != nil || len(key) != ed25519.PublicKeySize || !ed25519.Verify(key, challenge, packet[registrationSize:]) {
		log.Printf("CLP UDP endpoint proof rejected (expired cookie, changed address, or invalid identity signature)")
		h.mu.Unlock()
		return nil
	}
	changed := c.udpAddr == nil || c.udpAddr.String() != udp.String()
	copyAddr := *udp
	c.udpAddr = &copyAddr
	var deliveries []signalDelivery
	if changed {
		log.Printf("CLP UDP endpoint authenticated")
		deliveries = h.candidateNotificationsLocked(h.rooms[c.room])
	}
	h.mu.Unlock()
	deliverSignals(deliveries)
	return nil
}

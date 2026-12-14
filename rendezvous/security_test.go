package rendezvous

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestUDPRegistrationRejectsHijackAndReplayAcrossAddresses(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	id := "00000000000000000000000000000001"
	c := &client{id: id, registrationKey: hex.EncodeToString(pub)}
	h := &Hub{clients: map[string]*client{id: c}}
	now := time.Now()
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 4000}
	other := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 4001}
	req, _ := NewUDPRegistrationRequest(id)
	challenge := h.handleUDPRegistration(req, addr, now)
	if len(challenge) > len(req) || len(challenge) == 0 || c.udpAddr != nil {
		t.Fatal("invalid challenge or premature mapping")
	}
	proof := SignUDPRegistration(challenge, req, priv)
	_, wrongKey, _ := ed25519.GenerateKey(rand.Reader)
	wrongProof := SignUDPRegistration(challenge, req, wrongKey)
	h.handleUDPRegistration(wrongProof, addr, now)
	if c.udpAddr != nil {
		t.Fatal("accepted foreign identity")
	}
	h.handleUDPRegistration(proof, other, now)
	if c.udpAddr != nil {
		t.Fatal("accepted stolen challenge from different source")
	}
	h.handleUDPRegistration(proof, addr, now.Add(31*time.Second))
	if c.udpAddr != nil {
		t.Fatal("accepted expired challenge")
	}
	h.handleUDPRegistration(proof, addr, now.Add(-time.Second))
	if c.udpAddr != nil {
		t.Fatal("accepted future challenge")
	}
	for i := range proof {
		bad := append([]byte(nil), proof...)
		bad[i] ^= 0x80
		h.handleUDPRegistration(bad, addr, now)
		if c.udpAddr != nil {
			t.Fatalf("accepted mutation at %d", i)
		}
	}
	h.handleUDPRegistration(proof, addr, now)
	if c.udpAddr == nil || c.udpAddr.String() != addr.String() {
		t.Fatal("valid registration failed")
	}
	challenge = h.handleUDPRegistration(req, other, now)
	h.handleUDPRegistration(SignUDPRegistration(challenge, req, priv), other, now)
	if c.udpAddr.String() != other.String() {
		t.Fatal("authenticated NAT rebinding failed")
	}
}

func TestUnauthenticatedSTUNCannotRegisterPeer(t *testing.T) {
	server, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	id := "00000000000000000000000000000001"
	c := &client{id: id}
	h := &Hub{udp: server, clients: map[string]*client{id: c}}
	done := make(chan struct{})
	go func() { h.serveUDP(); close(done) }()
	defer func() { server.Close(); <-done }()
	conn, err := net.Dial("udp", server.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	req, tx, _ := NewSTUNBindingRequest(id)
	conn.SetDeadline(time.Now().Add(time.Second))
	conn.Write(req)
	b := make([]byte, 1024)
	n, err := conn.Read(b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseSTUNBindingSuccess(b[:n], tx); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	mapped := c.udpAddr != nil
	h.mu.Unlock()
	if mapped {
		t.Fatal("STUN changed authenticated mapping")
	}
}

func TestServerAdmissionAndUDPBudget(t *testing.T) {
	h := &Hub{}
	for i := 0; i < maxServerClients; i++ {
		if !h.acquireConnection() {
			t.Fatal("early refusal")
		}
	}
	r := httptest.NewRecorder()
	h.serveWS(r, httptest.NewRequest(http.MethodGet, "/signal", nil))
	if r.Code != http.StatusServiceUnavailable {
		t.Fatalf("capacity response %d", r.Code)
	}
	h.releaseConnection()
	if !h.acquireConnection() {
		t.Fatal("capacity not released")
	}
	var b packetBudget
	now := time.Now()
	for i := 0; i < 400; i++ {
		if !b.allow(now) {
			t.Fatal("early budget refusal")
		}
	}
	if b.allow(now) {
		t.Fatal("unbounded UDP burst")
	}
	if !b.allow(now.Add(time.Second / 200)) {
		t.Fatal("budget not replenished")
	}
}

func TestListenRejectsPartialTLSConfiguration(t *testing.T) {
	if Listen("127.0.0.1:0", "127.0.0.1:0", "cert.pem", "") == nil {
		t.Fatal("partial TLS accepted")
	}
}

func FuzzNetworkParsers(f *testing.F) {
	req, _, _ := NewSTUNBindingRequest("")
	f.Add(req)
	f.Add([]byte("CLPU"))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) > 65535 {
			return
		}
		ParseSTUNBindingRequest(b)
		ParseSTUNBindingSuccess(b, [12]byte{})
		ParseMessage(b)
		(&Hub{}).handleUDPRegistration(b, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}, time.Now())
		SignUDPRegistration(b, b, nil)
	})
}

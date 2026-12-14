// Package rendezvous implements the non-media signaling and UDP relay service.
package rendezvous

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"campus-protocol/wire"
	"github.com/gorilla/websocket"
)

const (
	udpRelayMagic         = "CLPR"
	maxRoomSize           = 2
	signalingResumeWindow = 60 * time.Second
)

type Message struct {
	Type                  string      `json:"type"`
	ID                    string      `json:"id,omitempty"`
	Room                  string      `json:"room,omitempty"`
	Name                  string      `json:"name,omitempty"`
	PublicKey             string      `json:"publicKey,omitempty"`
	IdentityKey           string      `json:"identityKey,omitempty"`
	IdentitySignature     string      `json:"identitySignature,omitempty"`
	RegistrationKey       string      `json:"registrationKey,omitempty"`
	RegistrationSignature string      `json:"registrationSignature,omitempty"`
	SessionID             string      `json:"sessionId,omitempty"`
	PeerID                string      `json:"peerId,omitempty"`
	Candidates            []string    `json:"candidates,omitempty"`
	CandidateInfo         []Candidate `json:"candidateInfo,omitempty"`
	IceUfrag              string      `json:"iceUfrag,omitempty"`
	IcePwd                string      `json:"icePwd,omitempty"`
	Error                 string      `json:"error,omitempty"`
}

type client struct {
	id, room, name, publicKey, identityKey, identitySignature, registrationKey string
	iceUfrag, icePwd                                                           string
	candidates                                                                 []string
	candidateInfo                                                              []Candidate
	sessionID                                                                  string
	conn                                                                       *websocket.Conn
	writeMu                                                                    sync.Mutex
	disconnectedAt                                                             time.Time
	udpAddr                                                                    *net.UDPAddr
	relayTokens                                                                float64
	relayUpdated                                                               time.Time
	wsRelayStarted                                                             bool
}

type signalDelivery struct {
	client  *client
	message Message
}

func (c *client) send(m Message) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.conn == nil {
		return errors.New("signaling connection is offline")
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return c.conn.WriteJSON(m)
}

func (c *client) sendBinary(packet []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.conn == nil {
		return errors.New("signaling connection is offline")
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return c.conn.WriteMessage(websocket.BinaryMessage, packet)
}

func (c *client) replaceConnection(conn *websocket.Conn) {
	c.writeMu.Lock()
	c.conn = conn
	c.writeMu.Unlock()
}

type Hub struct {
	mu                   sync.Mutex
	clients              map[string]*client
	rooms                map[string][]*client
	udpAddrs             map[string]*net.UDPAddr // Legacy test fixtures; unauthenticated mappings are never populated.
	udpSeen              map[string]time.Time
	udp                  net.PacketConn
	upgrader             websocket.Upgrader
	registrationKey      [32]byte
	registrationKeyReady bool
	admissionMu          sync.Mutex
	connections          int
	udpBudget            packetBudget
	udpRelayActive       map[string]bool
	udpRegistrationDiag  map[string]bool
}

func Listen(signalAddr, udpAddr, tlsCert, tlsKey string) error {
	if (tlsCert == "") != (tlsKey == "") {
		return errors.New("TLS certificate and key must be provided together")
	}
	udp, err := net.ListenPacket("udp", udpAddr)
	if err != nil {
		return err
	}
	defer udp.Close()
	h := &Hub{
		clients: make(map[string]*client), rooms: make(map[string][]*client), udpAddrs: make(map[string]*net.UDPAddr), udpSeen: make(map[string]time.Time), udp: udp,
		upgrader: websocket.Upgrader{ReadBufferSize: 2048, WriteBufferSize: 2048, CheckOrigin: func(r *http.Request) bool { return r.Header.Get("Origin") == "" }},
	}
	go h.serveUDP()
	mux := http.NewServeMux()
	mux.HandleFunc("/signal", h.serveWS)
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","protocol":"CLP/10"}`))
	})
	server := &http.Server{Addr: signalAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 * 1024, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12}}
	log.Printf("CLP rendezvous signaling=%s UDP=%s", signalAddr, udp.LocalAddr())
	if tlsCert != "" && tlsKey != "" {
		return server.ListenAndServeTLS(tlsCert, tlsKey)
	}
	return server.ListenAndServe()
}

func (h *Hub) serveWS(w http.ResponseWriter, r *http.Request) {
	if !h.acquireConnection() {
		http.Error(w, "server capacity reached", http.StatusServiceUnavailable)
		return
	}
	defer h.releaseConnection()
	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("CLP signaling WebSocket upgrade rejected: %v", err)
		return
	}
	defer conn.Close()
	conn.SetReadLimit(8192)
	_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	conn.SetPongHandler(func(string) error { return conn.SetReadDeadline(time.Now().Add(45 * time.Second)) })
	conn.SetPingHandler(func(data string) error {
		_ = conn.SetReadDeadline(time.Now().Add(45 * time.Second))
		return conn.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(5*time.Second))
	})
	var join Message
	if err := conn.ReadJSON(&join); err != nil {
		log.Printf("CLP signaling WebSocket closed before join: %v", err)
		return
	}
	room, roomErr := NormalizeRoomToken(join.Room)
	if join.Type != "join" || len(join.ID) != 32 || roomErr != nil || len(join.PublicKey) != 64 || len(join.IdentityKey) != 64 || len(join.IdentitySignature) != 128 || len(join.RegistrationKey) != 64 || len(join.RegistrationSignature) != 128 || len(join.IceUfrag) < 4 || len(join.IceUfrag) > 32 || len(join.IcePwd) < 22 || len(join.IcePwd) > 64 {
		_ = conn.WriteJSON(Message{Type: "error", Error: "invalid CLP join request"})
		return
	}
	join.Room = room
	if _, err := hex.DecodeString(join.ID); err != nil {
		_ = conn.WriteJSON(Message{Type: "error", Error: "invalid peer id"})
		return
	}
	if _, err := hex.DecodeString(join.PublicKey); err != nil {
		_ = conn.WriteJSON(Message{Type: "error", Error: "invalid public key"})
		return
	}
	identityKey, err := hex.DecodeString(join.IdentityKey)
	if err != nil {
		_ = conn.WriteJSON(Message{Type: "error", Error: "invalid identity key"})
		return
	}
	identitySignature, err := hex.DecodeString(join.IdentitySignature)
	if err != nil {
		_ = conn.WriteJSON(Message{Type: "error", Error: "invalid identity signature"})
		return
	}
	ephemeralKey, _ := hex.DecodeString(join.PublicKey)
	if err := wire.VerifyIdentitySignature(identityKey, ephemeralKey, identitySignature, join.Room, join.ID); err != nil {
		_ = conn.WriteJSON(Message{Type: "error", Error: "identity signature did not match the call key"})
		return
	}
	registrationKey, err := hex.DecodeString(join.RegistrationKey)
	registrationSignature, sigErr := hex.DecodeString(join.RegistrationSignature)
	if err != nil || sigErr != nil || wire.VerifyRegistrationKey(identityKey, ephemeralKey, registrationKey, registrationSignature, join.Room, join.ID) != nil {
		_ = conn.WriteJSON(Message{Type: "error", Error: "invalid UDP registration key signature"})
		return
	}
	name := strings.Join(strings.Fields(join.Name), " ")
	if name == "" {
		name = "Участник"
	}
	if letters := []rune(name); len(letters) > 32 {
		name = string(letters[:32])
	}
	candidateAddresses := cleanCandidates(join.Candidates)
	c := &client{id: join.ID, room: join.Room, name: name, publicKey: join.PublicKey, identityKey: join.IdentityKey, identitySignature: join.IdentitySignature, registrationKey: join.RegistrationKey, iceUfrag: join.IceUfrag, icePwd: join.IcePwd, candidates: candidateAddresses, candidateInfo: cleanCandidateInfo(join.CandidateInfo, candidateAddresses), conn: conn}
	resumed, resumeErr := h.resume(c)
	if resumeErr != nil {
		log.Printf("CLP signaling rejected resume: %v", resumeErr)
		_ = conn.WriteJSON(Message{Type: "error", Error: resumeErr.Error()})
		return
	}
	if !resumed {
		if err := h.add(c); err != nil {
			log.Printf("CLP signaling rejected join: %v", err)
			_ = conn.WriteJSON(Message{Type: "error", Error: err.Error()})
			return
		}
	}
	intentionalLeave := false
	defer func() {
		if intentionalLeave {
			h.remove(c)
		} else {
			h.disconnect(c)
		}
	}()
	_ = conn.SetReadDeadline(time.Now().Add(45 * time.Second))
	for {
		kind, data, err := conn.ReadMessage()
		if err != nil {
			log.Printf("CLP signaling peer disconnected: %v", err)
			return
		}
		// Refresh the idle deadline for application data as well as native
		// WebSocket control frames. Some reverse proxies do not forward Ping/Pong.
		_ = conn.SetReadDeadline(time.Now().Add(45 * time.Second))
		if kind == websocket.BinaryMessage {
			h.relayWebSocket(c, data)
			continue
		}
		if kind != websocket.TextMessage {
			continue
		}
		var m Message
		if err := json.Unmarshal(data, &m); err != nil {
			_ = c.send(Message{Type: "error", Error: "invalid signaling JSON"})
			continue
		}
		switch m.Type {
		case "leave":
			intentionalLeave = true
			return
		case "ping":
			_ = c.send(Message{Type: "pong"})
		default:
			_ = c.send(Message{Type: "error", Error: "unsupported signaling message"})
		}
	}
}

// resume replaces a disconnected signaling socket while retaining the
// two-party session ID and authenticated call state for a short grace period.
func (h *Hub) resume(c *client) (bool, error) {
	h.mu.Lock()
	old := h.clients[c.id]
	if old == nil {
		h.mu.Unlock()
		return false, nil
	}
	if old.disconnectedAt.IsZero() {
		h.mu.Unlock()
		return false, errors.New("peer id already connected")
	}
	if time.Since(old.disconnectedAt) > signalingResumeWindow || old.room != c.room || old.publicKey != c.publicKey || old.identityKey != c.identityKey || old.identitySignature != c.identitySignature || old.registrationKey != c.registrationKey || old.iceUfrag != c.iceUfrag || old.icePwd != c.icePwd {
		h.mu.Unlock()
		return false, errors.New("signaling resume did not match the active call")
	}
	c.sessionID = old.sessionID
	if old.udpAddr != nil {
		copyAddr := *old.udpAddr
		c.udpAddr = &copyAddr
	}
	c.relayTokens, c.relayUpdated, c.wsRelayStarted = old.relayTokens, old.relayUpdated, old.wsRelayStarted
	h.clients[c.id] = c
	room := h.rooms[c.room]
	for i, peer := range room {
		if peer == old {
			room[i] = c
			break
		}
	}
	h.rooms[c.room] = room
	deliveries := make([]signalDelivery, 0, 4)
	if len(room) == 2 {
		for i, peer := range room {
			other := room[1-i]
			deliveries = append(deliveries, signalDelivery{client: peer, message: Message{Type: "peer", Name: other.name, PeerID: other.id, PublicKey: other.publicKey, IdentityKey: other.identityKey, IdentitySignature: other.identitySignature, SessionID: peer.sessionID, IceUfrag: other.iceUfrag, IcePwd: other.icePwd}})
		}
		deliveries = append(deliveries, h.candidateNotificationsLocked(room)...)
	} else {
		deliveries = append(deliveries, signalDelivery{client: c, message: Message{Type: "waiting"}})
	}
	h.mu.Unlock()
	deliverSignals(deliveries)
	log.Printf("CLP signaling resumed peer=%s", c.id)
	return true, nil
}

// relayWebSocket provides a TCP/TLS media fallback for deployments where
// inbound UDP is unavailable. The endpoint remains end-to-end encrypted.
func (h *Hub) relayWebSocket(source *client, datagram []byte) {
	if len(datagram) < wire.HeaderSize+wire.AuthTagSize || len(datagram) > wire.MaxDatagram {
		return
	}
	header, err := wire.ParseHeader(datagram)
	if err != nil || len(datagram) != wire.HeaderSize+int(header.Length)+wire.AuthTagSize {
		return
	}
	h.mu.Lock()
	if h.clients[source.id] != source || source.sessionID == "" {
		h.mu.Unlock()
		return
	}
	var target *client
	for _, peer := range h.rooms[source.room] {
		if peer != source && peer.sessionID == source.sessionID {
			target = peer
			break
		}
	}
	sessionID, decodeErr := hex.DecodeString(source.sessionID)
	if target == nil || decodeErr != nil || !bytes.Equal(header.SessionID[:], sessionID) {
		h.mu.Unlock()
		return
	}
	now := time.Now()
	source.relayTokens += now.Sub(source.relayUpdated).Seconds() * 128 * 1024
	if source.relayTokens > 256*1024 {
		source.relayTokens = 256 * 1024
	}
	source.relayUpdated = now
	if float64(len(datagram)) > source.relayTokens {
		h.mu.Unlock()
		return
	}
	source.relayTokens -= float64(len(datagram))
	firstPacket := !source.wsRelayStarted
	source.wsRelayStarted = true
	h.mu.Unlock()
	if firstPacket {
		log.Printf("CLP encrypted WebSocket media relay active")
	}
	if err := target.sendBinary(datagram); err != nil {
		log.Printf("CLP WebSocket relay: %v", err)
	}
}

// NormalizeRoomToken accepts the canonical unpadded Base32 encoding of a
// 128-bit secret, allowing users to paste lowercase text without weakening it.
func NormalizeRoomToken(value string) (string, error) {
	value = strings.ToUpper(strings.TrimSpace(value))
	raw, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(value)
	if err != nil || len(raw) != 16 || base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw) != value {
		return "", errors.New("room token must be a canonical 128-bit Base32 value")
	}
	return value, nil
}

func (h *Hub) add(c *client) error {
	h.mu.Lock()
	if h.clients[c.id] != nil {
		h.mu.Unlock()
		return errors.New("peer id already connected")
	}
	if len(h.clients) >= maxServerClients {
		h.mu.Unlock()
		return errors.New("server capacity reached")
	}
	room := h.rooms[c.room]
	if len(room) >= maxRoomSize {
		h.mu.Unlock()
		return errors.New("CLP/10 currently supports two peers per call")
	}
	c.relayTokens = 256 * 1024
	c.relayUpdated = time.Now()
	h.clients[c.id] = c
	room = append(room, c)
	h.rooms[c.room] = room
	if len(room) == 1 {
		h.mu.Unlock()
		if err := c.send(Message{Type: "waiting"}); err != nil {
			h.remove(c)
			return err
		}
		return nil
	}
	sid := make([]byte, 16)
	if _, err := rand.Read(sid); err != nil {
		delete(h.clients, c.id)
		h.rooms[c.room] = room[:1]
		h.mu.Unlock()
		return err
	}
	for _, p := range room {
		p.sessionID = hex.EncodeToString(sid)
	}
	deliveries := make([]signalDelivery, 0, 4)
	for _, p := range room {
		other := room[0]
		if other.id == p.id {
			other = room[1]
		}
		deliveries = append(deliveries, signalDelivery{client: p, message: Message{Type: "peer", Name: other.name, PeerID: other.id, PublicKey: other.publicKey, IdentityKey: other.identityKey, IdentitySignature: other.identitySignature, SessionID: p.sessionID, IceUfrag: other.iceUfrag, IcePwd: other.icePwd}})
	}
	deliveries = append(deliveries, h.candidateNotificationsLocked(room)...)
	h.mu.Unlock()
	for _, delivery := range deliveries {
		if err := delivery.client.send(delivery.message); err != nil {
			log.Printf("signal peer: %v", err)
		}
	}
	return nil
}

func cleanCandidates(candidates []string) []string {
	out := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		if len(candidate) > 128 {
			continue
		}
		if _, _, err := net.SplitHostPort(candidate); err == nil {
			out = append(out, candidate)
		}
		if len(out) >= 16 {
			break
		}
	}
	return out
}

func (h *Hub) remove(c *client) {
	h.mu.Lock()
	if h.clients[c.id] != c {
		h.mu.Unlock()
		return
	}
	delete(h.clients, c.id)
	delete(h.udpAddrs, c.id)
	delete(h.udpSeen, c.id)
	room := h.rooms[c.room]
	for i, p := range room {
		if p == c {
			room = append(room[:i], room[i+1:]...)
			break
		}
	}
	if len(room) == 0 {
		delete(h.rooms, c.room)
	} else {
		h.rooms[c.room] = room
	}
	h.mu.Unlock()
	if len(room) > 0 {
		_ = room[0].send(Message{Type: "peer-left", PeerID: c.id})
	}
}

func (h *Hub) disconnect(c *client) {
	h.mu.Lock()
	if h.clients[c.id] != c || !c.disconnectedAt.IsZero() {
		h.mu.Unlock()
		return
	}
	disconnectedAt := time.Now()
	c.disconnectedAt = disconnectedAt
	c.replaceConnection(nil)
	h.mu.Unlock()
	time.AfterFunc(signalingResumeWindow, func() { h.expireDisconnected(c, disconnectedAt) })
}

func (h *Hub) expireDisconnected(c *client, disconnectedAt time.Time) {
	h.mu.Lock()
	if h.clients[c.id] != c || !c.disconnectedAt.Equal(disconnectedAt) {
		h.mu.Unlock()
		return
	}
	delete(h.clients, c.id)
	delete(h.udpAddrs, c.id)
	delete(h.udpSeen, c.id)
	room := h.rooms[c.room]
	for i, peer := range room {
		if peer == c {
			room = append(room[:i], room[i+1:]...)
			break
		}
	}
	if len(room) == 0 {
		delete(h.rooms, c.room)
	} else {
		h.rooms[c.room] = room
	}
	h.mu.Unlock()
	if len(room) > 0 {
		_ = room[0].send(Message{Type: "peer-left", PeerID: c.id})
	}
}

func (h *Hub) candidateNotificationsLocked(room []*client) []signalDelivery {
	if len(room) != 2 {
		return nil
	}
	deliveries := make([]signalDelivery, 0, 2)
	for i, p := range room {
		if !p.disconnectedAt.IsZero() {
			continue
		}
		other := room[1-i]
		candidates := make([]string, 0, len(other.candidates)+1)
		info := make([]Candidate, 0, len(other.candidateInfo)+1)
		if other.udpAddr != nil {
			candidates = append(candidates, other.udpAddr.String())
			if observed, err := NewCandidate(other.udpAddr.String(), CandidateServerReflexive, "coordinator-udp", 65535); err == nil {
				info = append(info, observed)
			}
		}
		candidates = append(candidates, other.candidates...)
		info = append(info, other.candidateInfo...)
		deliveries = append(deliveries, signalDelivery{client: p, message: Message{Type: "candidates", PeerID: other.id, Candidates: candidates, CandidateInfo: cleanCandidateInfo(info, candidates), SessionID: p.sessionID}})
	}
	return deliveries
}

func deliverSignals(deliveries []signalDelivery) {
	for _, delivery := range deliveries {
		if err := delivery.client.send(delivery.message); err != nil {
			log.Printf("CLP signaling delivery: %v", err)
		}
	}
}

func (h *Hub) serveUDP() {
	buf := make([]byte, 65535)
	for {
		n, addr, err := h.udp.ReadFrom(buf)
		if err != nil {
			log.Printf("CLP UDP read: %v", err)
			return
		}
		packet := append([]byte(nil), buf[:n]...)
		switch {
		case n >= 4 && string(packet[:4]) == "CLPU":
			if h.udpBudget.allow(time.Now()) {
				if response := h.handleUDPRegistration(packet, addr, time.Now()); response != nil {
					_, _ = h.udp.WriteTo(response, addr)
				}
			}
		case n >= stunHeaderSize && binary.BigEndian.Uint32(packet[4:8]) == stunMagicCookie:
			transactionID, _, parseErr := ParseSTUNBindingRequest(packet)
			if parseErr != nil || !h.udpBudget.allow(time.Now()) {
				continue
			}
			if source, ok := addr.(*net.UDPAddr); ok {
				response, responseErr := MarshalSTUNBindingSuccess(transactionID, source)
				if responseErr == nil {
					_, _ = h.udp.WriteTo(response, addr)
				}
			}

		case n >= 36+wire.HeaderSize+wire.AuthTagSize && n <= 36+wire.MaxDatagram && string(packet[:4]) == udpRelayMagic:
			h.relay(packet[4:20], packet[20:36], packet[36:], addr)
		}
	}
}

func (h *Hub) relay(source, destination, datagram []byte, addr net.Addr) {
	srcID, dstID := hex.EncodeToString(source), hex.EncodeToString(destination)
	h.mu.Lock()
	src := h.clients[srcID]
	dst := h.clients[dstID]
	if src == nil || dst == nil || src == dst || src.room != dst.room || src.sessionID == "" || src.sessionID != dst.sessionID || src.udpAddr == nil || dst.udpAddr == nil || src.udpAddr.String() != addr.String() {
		h.mu.Unlock()
		return
	}
	if h.udpRelayActive == nil {
		h.udpRelayActive = make(map[string]bool)
	}
	if !h.udpRelayActive[srcID] {
		h.udpRelayActive[srcID] = true
		log.Printf("CLP UDP relay active")
	}
	sessionID, decodeErr := hex.DecodeString(src.sessionID)
	header, headerErr := wire.ParseHeader(datagram)
	if decodeErr != nil || headerErr != nil || len(datagram) != wire.HeaderSize+int(header.Length)+wire.AuthTagSize || !bytes.Equal(header.SessionID[:], sessionID) {
		h.mu.Unlock()
		return
	}
	now := time.Now()
	src.relayTokens += now.Sub(src.relayUpdated).Seconds() * 128 * 1024
	if src.relayTokens > 256*1024 {
		src.relayTokens = 256 * 1024
	}
	src.relayUpdated = now
	if float64(len(datagram)) > src.relayTokens {
		h.mu.Unlock()
		return
	}
	src.relayTokens -= float64(len(datagram))
	target := *dst.udpAddr
	h.mu.Unlock()
	if _, err := h.udp.WriteTo(datagram, &target); err != nil {
		log.Printf("CLP UDP relay delivery failed: %v", err)
	}
}

// EndpointCandidateInfo returns local IPv4 and IPv6 host candidates.
func EndpointCandidateInfo(conn *net.UDPConn) []Candidate {
	port := conn.LocalAddr().(*net.UDPAddr).Port
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var ipv4Candidates, ipv6Candidates []Candidate
	for _, intf := range interfaces {
		if intf.Flags&net.FlagUp == 0 || intf.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := intf.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ip, _, err := net.ParseCIDR(a.String())
			if err != nil {
				continue
			}
			address, ok := formatCandidate(ip, port)
			if !ok {
				continue
			}
			localPreference := uint16(65535 - min(intf.Index, 65534))
			candidate, err := NewCandidate(address, CandidateHost, ip.String(), localPreference)
			if err != nil {
				continue
			}
			if ip.To4() != nil {
				ipv4Candidates = append(ipv4Candidates, candidate)
			} else {
				ipv6Candidates = append(ipv6Candidates, candidate)
			}
		}
	}
	candidates := append(ipv4Candidates, ipv6Candidates...)
	if len(candidates) > 16 {
		candidates = candidates[:16]
	}
	return candidates
}

// EndpointCandidates preserves the address-only API for older signaling clients.
func EndpointCandidates(conn *net.UDPConn) []string {
	return candidateAddresses(EndpointCandidateInfo(conn))
}

func formatCandidate(ip net.IP, port int) (string, bool) {
	if ip == nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return "", false
	}
	if ip.To4() == nil && ip.To16() == nil {
		return "", false
	}
	return net.JoinHostPort(ip.String(), fmt.Sprint(port)), true
}

func MarshalRelay(sourceID, destinationID string, datagram []byte) ([]byte, error) {
	src, err := hex.DecodeString(sourceID)
	if err != nil || len(src) != 16 {
		return nil, errors.New("invalid CLP source ID")
	}
	dst, err := hex.DecodeString(destinationID)
	if err != nil || len(dst) != 16 {
		return nil, errors.New("invalid CLP destination ID")
	}
	b := make([]byte, 36+len(datagram))
	copy(b[:4], udpRelayMagic)
	copy(b[4:20], src)
	copy(b[20:36], dst)
	copy(b[36:], datagram)
	return b, nil
}

func ParseMessage(data []byte) (Message, error) {
	var m Message
	err := json.Unmarshal(data, &m)
	return m, err
}

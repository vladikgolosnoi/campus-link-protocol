package rendezvous

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"campus-protocol/wire"
	"github.com/gorilla/websocket"
)

func TestNormalizeRoomToken(t *testing.T) {
	canonical := "MFRGGZDFMZTWQ2LKNNWG23TPOI"
	// This value is padded intentionally; generated CLP tokens are unpadded.
	if _, err := NormalizeRoomToken(canonical + "======"); err == nil {
		t.Fatal("accepted a padded room token")
	}
	got, err := NormalizeRoomToken(canonical)
	if err != nil {
		t.Fatalf("rejected valid token: %v", err)
	}
	if got != canonical {
		t.Fatalf("normalization changed canonical token: %q", got)
	}
	if gotLower, err := NormalizeRoomToken("mfrggzdfmztwq2lknnwg23tpoi"); err != nil || gotLower != canonical {
		t.Fatalf("did not normalize lowercase token: %q, %v", gotLower, err)
	}
}

func TestFormatCandidateSupportsIPv4AndIPv6(t *testing.T) {
	cases := []struct {
		address string
		want    string
		valid   bool
	}{
		{address: "192.168.10.5", want: "192.168.10.5:40000", valid: true},
		{address: "2001:db8::5", want: "[2001:db8::5]:40000", valid: true},
		{address: "fd00::5", want: "[fd00::5]:40000", valid: true},
		{address: "127.0.0.1", valid: false},
		{address: "::1", valid: false},
		{address: "169.254.1.1", valid: false},
		{address: "fe80::1", valid: false},
		{address: "0.0.0.0", valid: false},
		{address: "ff02::1", valid: false},
	}
	for _, test := range cases {
		candidate, valid := formatCandidate(net.ParseIP(test.address), 40000)
		if valid != test.valid {
			t.Errorf("formatCandidate(%q) valid=%v, want %v", test.address, valid, test.valid)
		}
		if candidate != test.want {
			t.Errorf("formatCandidate(%q)=%q, want %q", test.address, candidate, test.want)
		}
	}
}

func TestWebSocketRelayPreservesEncryptedDatagram(t *testing.T) {
	serverConnCh := make(chan *websocket.Conn, 1)
	upgrader := websocket.Upgrader{}
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		serverConnCh <- conn
	}))
	defer httpServer.Close()
	clientConn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(httpServer.URL, "http")+"/signal", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer clientConn.Close()
	serverConn := <-serverConnCh
	defer serverConn.Close()

	var session [16]byte
	session[0] = 0x7a
	source := &client{id: "source", room: "room", sessionID: "7a000000000000000000000000000000", relayTokens: 256 * 1024, relayUpdated: time.Now()}
	target := &client{id: "target", room: "room", sessionID: source.sessionID, conn: serverConn, relayTokens: 256 * 1024, relayUpdated: time.Now()}
	hub := &Hub{
		clients: map[string]*client{source.id: source, target.id: target},
		rooms:   map[string][]*client{source.room: {source, target}},
	}
	header, err := wire.NewHeader(wire.TypePing, 0, session, 1, time.Now(), 0)
	if err != nil {
		t.Fatal(err)
	}
	datagram, err := header.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	datagram = append(datagram, make([]byte, wire.AuthTagSize)...)

	hub.relayWebSocket(source, datagram)
	_ = clientConn.SetReadDeadline(time.Now().Add(time.Second))
	kind, received, err := clientConn.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if kind != websocket.BinaryMessage || !bytes.Equal(received, datagram) {
		t.Fatalf("relay returned message type %d with payload %x; want opaque datagram %x", kind, received, datagram)
	}
}

func TestCandidateNotificationsRefreshAfterMappingChange(t *testing.T) {
	serverConnCh := make(chan *websocket.Conn, 2)
	upgrader := websocket.Upgrader{}
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		serverConnCh <- conn
	}))
	defer httpServer.Close()

	dial := func() (*websocket.Conn, *websocket.Conn) {
		t.Helper()
		clientConn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(httpServer.URL, "http")+"/signal", nil)
		if err != nil {
			t.Fatal(err)
		}
		return clientConn, <-serverConnCh
	}
	clientOne, serverOne := dial()
	defer clientOne.Close()
	defer serverOne.Close()
	clientTwo, serverTwo := dial()
	defer clientTwo.Close()
	defer serverTwo.Close()

	peerOneID := "00000000000000000000000000000001"
	peerTwoID := "00000000000000000000000000000002"
	peerOne := &client{
		id: peerOneID, room: "room", conn: serverOne,
		candidates: []string{"192.168.1.10:4000"},
		udpAddr:    &net.UDPAddr{IP: net.ParseIP("198.51.100.10"), Port: 5000},
	}
	peerTwo := &client{
		id: peerTwoID, room: "room", conn: serverTwo,
		candidates: []string{"192.168.1.20:4000"},
		udpAddr:    &net.UDPAddr{IP: net.ParseIP("198.51.100.20"), Port: 5000},
	}
	hub := &Hub{
		clients: make(map[string]*client), rooms: make(map[string][]*client),
		udpAddrs: make(map[string]*net.UDPAddr), udpSeen: make(map[string]time.Time),
	}
	if err := hub.add(peerOne); err != nil {
		t.Fatal(err)
	}
	if got := readSignalMessage(t, clientOne).Type; got != "waiting" {
		t.Fatalf("first peer received %q, want waiting", got)
	}
	if err := hub.add(peerTwo); err != nil {
		t.Fatal(err)
	}
	for _, conn := range []*websocket.Conn{clientOne, clientTwo} {
		if got := readSignalMessage(t, conn).Type; got != "peer" {
			t.Fatalf("peer notification = %q, want peer", got)
		}
		message := readSignalMessage(t, conn)
		if message.Type != "candidates" {
			t.Fatalf("candidate notification = %q, want candidates", message.Type)
		}
		if len(message.CandidateInfo) != 2 {
			t.Fatalf("candidate metadata = %+v, want observed and host candidates", message.CandidateInfo)
		}
	}

	peerOne.udpAddr = &net.UDPAddr{IP: net.ParseIP("198.51.100.10"), Port: 5010}
	hub.mu.Lock()
	deliveries := hub.candidateNotificationsLocked(hub.rooms[peerOne.room])
	hub.mu.Unlock()
	deliverSignals(deliveries)
	updated := readSignalMessage(t, clientTwo)
	if updated.Type != "candidates" || updated.PeerID != peerOneID || len(updated.Candidates) == 0 || updated.Candidates[0] != "198.51.100.10:5010" || len(updated.CandidateInfo) != len(updated.Candidates) {
		t.Fatalf("updated candidate message = %+v, want the changed peer mapping", updated)
	}

	// WSS-only peers may not be able to send STUN to this coordinator. Their
	// host and independently gathered server-reflexive candidates still need
	// to cross signaling so they can attempt direct connectivity before relay.
	peerOne.udpAddr, peerTwo.udpAddr = nil, nil
	hub.mu.Lock()
	deliveries = hub.candidateNotificationsLocked(hub.rooms[peerOne.room])
	hub.mu.Unlock()
	deliverSignals(deliveries)
	withoutCoordinatorUDP := readSignalMessage(t, clientTwo)
	if withoutCoordinatorUDP.Type != "candidates" || withoutCoordinatorUDP.PeerID != peerOneID || len(withoutCoordinatorUDP.Candidates) != 1 || withoutCoordinatorUDP.Candidates[0] != "192.168.1.10:4000" {
		t.Fatalf("candidate message without coordinator UDP = %+v, want the signaled host candidate", withoutCoordinatorUDP)
	}
}

func readSignalMessage(t *testing.T, conn *websocket.Conn) Message {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	var message Message
	if err := conn.ReadJSON(&message); err != nil {
		t.Fatal(err)
	}
	return message
}

func TestSignalingRequiresValidSignedSessionKey(t *testing.T) {
	identity, err := wire.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	room := "MFRGGZDFMZTWQ2LKNNWG23TPOI"
	peerID := "00000000000000000000000000000007"
	signature, err := identity.SignEphemeral(room, peerID)
	if err != nil {
		t.Fatal(err)
	}

	testJoin := func(t *testing.T, signed []byte, wantAccepted bool) {
		t.Helper()
		hub := &Hub{
			clients: make(map[string]*client), rooms: make(map[string][]*client),
			udpAddrs: make(map[string]*net.UDPAddr), udpSeen: make(map[string]time.Time),
			upgrader: websocket.Upgrader{},
		}
		httpServer := httptest.NewServer(http.HandlerFunc(hub.serveWS))
		defer httpServer.Close()
		clientConn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(httpServer.URL, "http"), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer clientConn.Close()
		regPub, regSig := testRegistrationKey(t, identity, room, peerID)
		message := Message{
			Type: "join", ID: peerID, Room: room, PublicKey: hex.EncodeToString(identity.Public),
			IdentityKey: hex.EncodeToString(identity.SigningPublic), IdentitySignature: hex.EncodeToString(signed), RegistrationKey: hex.EncodeToString(regPub), RegistrationSignature: hex.EncodeToString(regSig),
			IceUfrag: "0123456789ab", IcePwd: "0123456789abcdef0123456789abcdef01234567",
		}
		if err := clientConn.WriteJSON(message); err != nil {
			t.Fatal(err)
		}
		response := readSignalMessage(t, clientConn)
		if wantAccepted && response.Type != "waiting" {
			t.Fatalf("valid identity join response = %+v, want waiting", response)
		}
		if !wantAccepted && (response.Type != "error" || response.Error != "identity signature did not match the call key") {
			t.Fatalf("invalid identity join response = %+v, want signature rejection", response)
		}
	}

	t.Run("accept signed key", func(t *testing.T) { testJoin(t, signature, true) })
	t.Run("reject modified signature", func(t *testing.T) {
		modified := append([]byte(nil), signature...)
		modified[0] ^= 0x80
		testJoin(t, modified, false)
	})
}

func TestSignalingApplicationHeartbeat(t *testing.T) {
	identity, err := wire.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	room := "MFRGGZDFMZTWQ2LKNNWG23TPOI"
	peerID := "00000000000000000000000000000008"
	signature, err := identity.SignEphemeral(room, peerID)
	if err != nil {
		t.Fatal(err)
	}
	regPub, regSig := testRegistrationKey(t, identity, room, peerID)
	hub := &Hub{
		clients: make(map[string]*client), rooms: make(map[string][]*client),
		udpAddrs: make(map[string]*net.UDPAddr), udpSeen: make(map[string]time.Time),
		upgrader: websocket.Upgrader{},
	}
	httpServer := httptest.NewServer(http.HandlerFunc(hub.serveWS))
	defer httpServer.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(httpServer.URL, "http")+"/signal", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	join := Message{
		Type: "join", ID: peerID, Room: room, PublicKey: hex.EncodeToString(identity.Public),
		IdentityKey: hex.EncodeToString(identity.SigningPublic), IdentitySignature: hex.EncodeToString(signature), RegistrationKey: hex.EncodeToString(regPub), RegistrationSignature: hex.EncodeToString(regSig),
		IceUfrag: "0123456789ab", IcePwd: "0123456789abcdef0123456789abcdef01234567",
	}
	if err := conn.WriteJSON(join); err != nil {
		t.Fatal(err)
	}
	if response := readSignalMessage(t, conn); response.Type != "waiting" {
		t.Fatalf("join response = %+v, want waiting", response)
	}
	if err := conn.WriteJSON(Message{Type: "ping"}); err != nil {
		t.Fatal(err)
	}
	if response := readSignalMessage(t, conn); response.Type != "pong" {
		t.Fatalf("heartbeat response = %+v, want pong", response)
	}
}

func TestSignalingReconnectResumesActiveSession(t *testing.T) {
	hub := &Hub{
		clients: make(map[string]*client), rooms: make(map[string][]*client),
		udpAddrs: make(map[string]*net.UDPAddr), udpSeen: make(map[string]time.Time),
		upgrader: websocket.Upgrader{},
	}
	httpServer := httptest.NewServer(http.HandlerFunc(hub.serveWS))
	defer httpServer.Close()
	room := "MFRGGZDFMZTWQ2LKNNWG23TPOI"
	aliceID, bobID := "00000000000000000000000000000011", "00000000000000000000000000000012"
	aliceIdentity, err := wire.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	bobIdentity, err := wire.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	joinFor := func(identity wire.Identity, peerID string) Message {
		t.Helper()
		signature, signErr := identity.SignEphemeral(room, peerID)
		if signErr != nil {
			t.Fatal(signErr)
		}
		regPub, regSig := testRegistrationKey(t, identity, room, peerID)
		return Message{
			Type: "join", ID: peerID, Room: room, PublicKey: hex.EncodeToString(identity.Public),
			IdentityKey: hex.EncodeToString(identity.SigningPublic), IdentitySignature: hex.EncodeToString(signature), RegistrationKey: hex.EncodeToString(regPub), RegistrationSignature: hex.EncodeToString(regSig),
			IceUfrag: "0123456789ab", IcePwd: "0123456789abcdef0123456789abcdef01234567",
		}
	}
	url := "ws" + strings.TrimPrefix(httpServer.URL, "http") + "/signal"
	dialAndJoin := func(message Message) *websocket.Conn {
		t.Helper()
		conn, _, dialErr := websocket.DefaultDialer.Dial(url, nil)
		if dialErr != nil {
			t.Fatal(dialErr)
		}
		if writeErr := conn.WriteJSON(message); writeErr != nil {
			t.Fatal(writeErr)
		}
		return conn
	}
	aliceJoin, bobJoin := joinFor(aliceIdentity, aliceID), joinFor(bobIdentity, bobID)
	aliceJoin.Name, bobJoin.Name = "Алиса", "Боб"
	alice := dialAndJoin(aliceJoin)
	defer alice.Close()
	if response := readSignalMessage(t, alice); response.Type != "waiting" {
		t.Fatalf("initial Alice response = %+v, want waiting", response)
	}
	bob := dialAndJoin(bobJoin)
	defer bob.Close()
	var sessionID string
	for i, conn := range []*websocket.Conn{alice, bob} {
		if response := readSignalMessage(t, conn); response.Type != "peer" {
			t.Fatalf("initial peer response = %+v, want peer", response)
		} else if i == 0 {
			if response.Name != "Боб" {
				t.Fatalf("Alice received peer name %q, want Боб", response.Name)
			}
			sessionID = response.SessionID
			if sessionID == "" {
				t.Fatal("initial peer response did not contain a session ID")
			}
		} else {
			if response.Name != "Алиса" {
				t.Fatalf("Bob received peer name %q, want Алиса", response.Name)
			}
			if response.SessionID != sessionID {
				t.Fatalf("initial peers got different session IDs: %q and %q", sessionID, response.SessionID)
			}
		}
		if response := readSignalMessage(t, conn); response.Type != "candidates" {
			t.Fatalf("initial candidate response = %+v, want candidates", response)
		}
	}
	var oldAlice *client
	alice.Close()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		hub.mu.Lock()
		disconnected := hub.clients[aliceID] != nil && !hub.clients[aliceID].disconnectedAt.IsZero()
		hub.mu.Unlock()
		if disconnected {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	hub.mu.Lock()
	oldAlice = hub.clients[aliceID]
	wasDisconnected := oldAlice != nil && !oldAlice.disconnectedAt.IsZero()
	hub.mu.Unlock()
	if !wasDisconnected {
		t.Fatal("server did not mark Alice's signaling socket disconnected")
	}

	reconnectedAlice := dialAndJoin(aliceJoin)
	defer reconnectedAlice.Close()
	if response := readSignalMessage(t, reconnectedAlice); response.Type != "peer" || response.SessionID != sessionID {
		t.Fatalf("resumed Alice response = %+v, want the existing session %q", response, sessionID)
	}
	if response := readSignalMessage(t, reconnectedAlice); response.Type != "candidates" {
		t.Fatalf("resumed Alice candidates = %+v, want candidates", response)
	}
	if response := readSignalMessage(t, bob); response.Type != "peer" || response.SessionID != sessionID {
		t.Fatalf("Bob's resumed-peer response = %+v, want the same session %q", response, sessionID)
	}
	if response := readSignalMessage(t, bob); response.Type != "candidates" {
		t.Fatalf("Bob's refreshed candidates = %+v, want candidates", response)
	}
	hub.mu.Lock()
	current := hub.clients[aliceID]
	resumed := current != nil && current != oldAlice && current.sessionID != "" && current.disconnectedAt.IsZero()
	hub.mu.Unlock()
	if !resumed {
		t.Fatal("signaling reconnect did not replace the detached peer while preserving its session")
	}
}

func testRegistrationKey(t *testing.T, identity wire.Identity, room, peerID string) ([]byte, []byte) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(priv)
	sig, err := identity.SignRegistrationKey(pub, room, peerID)
	if err != nil {
		t.Fatal(err)
	}
	return pub, sig
}

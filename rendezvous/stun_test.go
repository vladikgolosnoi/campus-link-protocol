package rendezvous

import (
	"bytes"
	"encoding/binary"
	"net"
	"testing"
	"time"
)

func TestSTUNBindingRequestCarriesCLPPeerID(t *testing.T) {
	peerID := "00112233445566778899aabbccddeeff"
	request, transactionID, err := NewSTUNBindingRequest(peerID)
	if err != nil {
		t.Fatal(err)
	}
	if binary.BigEndian.Uint16(request[:2]) != stunBindingRequest || binary.BigEndian.Uint16(request[2:4]) != 20 {
		t.Fatalf("unexpected STUN request header: %x", request[:4])
	}
	parsedID, parsedPeer, err := ParseSTUNBindingRequest(request)
	if err != nil || parsedID != transactionID || parsedPeer != peerID {
		t.Fatalf("parsed binding request = %x, %q, %v", parsedID, parsedPeer, err)
	}

	request[23]-- // A truncated peer-ID attribute must be rejected.
	if _, _, err := ParseSTUNBindingRequest(request); err == nil {
		t.Fatal("accepted a malformed peer-ID attribute")
	}
}

func TestSTUNBindingRequestWithoutCLPExtension(t *testing.T) {
	request, transactionID, err := NewSTUNBindingRequest("")
	if err != nil {
		t.Fatal(err)
	}
	if len(request) != stunHeaderSize || binary.BigEndian.Uint16(request[2:4]) != 0 {
		t.Fatalf("unexpected empty Binding Request: %x", request)
	}
	parsedID, peerID, err := ParseSTUNBindingRequest(request)
	if err != nil || parsedID != transactionID || peerID != "" {
		t.Fatalf("parsed empty binding request = %x, %q, %v", parsedID, peerID, err)
	}
}

func TestSTUNBindingSuccessXORMappedIPv4AndIPv6(t *testing.T) {
	var transactionID [12]byte
	for i := range transactionID {
		transactionID[i] = byte(i + 1)
	}
	cases := []struct {
		name string
		addr *net.UDPAddr
		want string
	}{
		{name: "IPv4", addr: &net.UDPAddr{IP: net.ParseIP("192.0.2.1"), Port: 3478}, want: "192.0.2.1:3478"},
		{name: "IPv6", addr: &net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Port: 50000}, want: "[2001:db8::1]:50000"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			response, err := MarshalSTUNBindingSuccess(transactionID, test.addr)
			if err != nil {
				t.Fatal(err)
			}
			mapped, err := ParseSTUNBindingSuccess(response, transactionID)
			if err != nil || mapped.String() != test.want {
				t.Fatalf("mapped address = %v, %v; want %s", mapped, err, test.want)
			}
		})
	}

	ipv4, err := MarshalSTUNBindingSuccess(transactionID, cases[0].addr)
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{0x01, 0x01, 0x00, 0x0c, 0x21, 0x12, 0xa4, 0x42}
	if !bytes.Equal(ipv4[:8], want) || binary.BigEndian.Uint16(ipv4[22:24]) != 8 {
		t.Fatalf("IPv4 Binding Success prefix/attribute length = %x / %d", ipv4[:8], binary.BigEndian.Uint16(ipv4[22:24]))
	}
	wantXOR := []byte{0xe1, 0x12, 0xa6, 0x43}
	if !bytes.Equal(ipv4[28:32], wantXOR) {
		t.Fatalf("XOR-MAPPED-ADDRESS IPv4 bytes = %x, want %x", ipv4[28:32], wantXOR)
	}

	wrongTransaction := transactionID
	wrongTransaction[0]++
	if _, err := ParseSTUNBindingSuccess(ipv4, wrongTransaction); err == nil {
		t.Fatal("accepted a Binding Success for a different transaction")
	}
}

func TestDiscoverServerReflexiveAddressOverUDP(t *testing.T) {
	server, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	client, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	done := make(chan error, 1)
	go func() {
		buffer := make([]byte, 1500)
		n, source, readErr := server.ReadFromUDP(buffer)
		if readErr != nil {
			done <- readErr
			return
		}
		transactionID, peerID, parseErr := ParseSTUNBindingRequest(buffer[:n])
		if parseErr != nil || peerID != "00112233445566778899aabbccddeeff" {
			done <- errSTUN
			return
		}
		response, marshalErr := MarshalSTUNBindingSuccess(transactionID, source)
		if marshalErr == nil {
			_, marshalErr = server.WriteToUDP(response, source)
		}
		done <- marshalErr
	}()

	reflexive, err := DiscoverServerReflexiveAddress(client, server.LocalAddr().(*net.UDPAddr), "00112233445566778899aabbccddeeff", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if reflexive.Port != client.LocalAddr().(*net.UDPAddr).Port || !reflexive.IP.Equal(net.IPv4(127, 0, 0, 1)) {
		t.Fatalf("discovered reflexive address = %v, want local loopback mapping", reflexive)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

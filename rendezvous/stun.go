package rendezvous

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net"
	"time"
)

const (
	stunHeaderSize        = 20
	stunMagicCookie       = uint32(0x2112A442)
	stunBindingRequest    = uint16(0x0001)
	stunBindingSuccess    = uint16(0x0101)
	stunXORMappedAddress  = uint16(0x0020)
	stunUsername          = uint16(0x0006)
	stunMessageIntegrity  = uint16(0x0008)
	stunMessageIntegrity2 = uint16(0x001C)
	stunCLPPeerID         = uint16(0xC0DE) // Comprehension-optional CLP rendezvous extension.
)

var errSTUN = errors.New("malformed or unsupported STUN Binding message")

// NewSTUNBindingRequest creates an RFC 8489 Binding Request. The optional
// CLP peer-ID attribute lets this rendezvous server associate the observed UDP
// mapping with a signaling peer before the WebSocket join arrives.
func NewSTUNBindingRequest(peerID string) ([]byte, [12]byte, error) {
	var transactionID [12]byte
	if _, err := rand.Read(transactionID[:]); err != nil {
		return nil, transactionID, err
	}
	var peerIDBytes []byte
	if peerID != "" {
		decoded, err := hex.DecodeString(peerID)
		if err != nil || len(decoded) != 16 {
			return nil, transactionID, errSTUN
		}
		peerIDBytes = decoded
	}
	attributeLength := 0
	if len(peerIDBytes) > 0 {
		attributeLength = 4 + len(peerIDBytes)
	}
	packet := make([]byte, stunHeaderSize+attributeLength)
	binary.BigEndian.PutUint16(packet[:2], stunBindingRequest)
	binary.BigEndian.PutUint16(packet[2:4], uint16(attributeLength))
	binary.BigEndian.PutUint32(packet[4:8], stunMagicCookie)
	copy(packet[8:20], transactionID[:])
	if len(peerIDBytes) > 0 {
		binary.BigEndian.PutUint16(packet[20:22], stunCLPPeerID)
		binary.BigEndian.PutUint16(packet[22:24], uint16(len(peerIDBytes)))
		copy(packet[24:], peerIDBytes)
	}
	return packet, transactionID, nil
}

// ParseSTUNBindingRequest validates the RFC 8489 header and attributes. It
// returns a CLP peer ID when the optional rendezvous extension is present.
func ParseSTUNBindingRequest(packet []byte) ([12]byte, string, error) {
	var zeroID [12]byte
	messageType, transactionID, err := parseSTUNHeader(packet)
	if err != nil || messageType != stunBindingRequest {
		return zeroID, "", errSTUN
	}
	var peerID string
	for offset := stunHeaderSize; offset < len(packet); {
		attributeType := binary.BigEndian.Uint16(packet[offset : offset+2])
		length := int(binary.BigEndian.Uint16(packet[offset+2 : offset+4]))
		valueStart := offset + 4
		valueEnd := valueStart + length
		paddedEnd := valueStart + ((length + 3) &^ 3)
		if valueEnd > len(packet) || paddedEnd > len(packet) {
			return zeroID, "", errSTUN
		}
		value := packet[valueStart:valueEnd]
		switch attributeType {
		case stunCLPPeerID:
			if len(value) != 16 || peerID != "" {
				return zeroID, "", errSTUN
			}
			peerID = hex.EncodeToString(value)
		case stunUsername, stunMessageIntegrity, stunMessageIntegrity2:
			// This CLP STUN usage does not negotiate credentials. Never issue an
			// unauthenticated response to a credentialed request.
			return zeroID, "", errSTUN
		default:
			if attributeType < 0x8000 {
				return zeroID, "", errSTUN
			}
		}
		offset = paddedEnd
	}
	return transactionID, peerID, nil
}

// MarshalSTUNBindingSuccess builds a Binding Success Response containing the
// source transport address in XOR-MAPPED-ADDRESS.
func MarshalSTUNBindingSuccess(transactionID [12]byte, source *net.UDPAddr) ([]byte, error) {
	if source == nil || source.Port <= 0 || source.Port > 65535 {
		return nil, errSTUN
	}
	ipv4 := source.IP.To4()
	ipv6 := source.IP.To16()
	if ipv4 == nil && ipv6 == nil {
		return nil, errSTUN
	}
	family := byte(0x02)
	address := ipv6
	if ipv4 != nil {
		family = 0x01
		address = ipv4
	}
	valueLength := 4 + len(address)
	attributeLength := 4 + valueLength
	packet := make([]byte, stunHeaderSize+attributeLength)
	binary.BigEndian.PutUint16(packet[:2], stunBindingSuccess)
	binary.BigEndian.PutUint16(packet[2:4], uint16(attributeLength))
	binary.BigEndian.PutUint32(packet[4:8], stunMagicCookie)
	copy(packet[8:20], transactionID[:])
	binary.BigEndian.PutUint16(packet[20:22], stunXORMappedAddress)
	binary.BigEndian.PutUint16(packet[22:24], uint16(valueLength))
	packet[25] = family
	binary.BigEndian.PutUint16(packet[26:28], uint16(source.Port)^uint16(stunMagicCookie>>16))
	mask := make([]byte, 16)
	binary.BigEndian.PutUint32(mask[:4], stunMagicCookie)
	copy(mask[4:], transactionID[:])
	for i := range address {
		packet[28+i] = address[i] ^ mask[i]
	}
	return packet, nil
}

// ParseSTUNBindingSuccess validates a matching Binding Success Response and
// extracts its XOR-MAPPED-ADDRESS. Other comprehension-optional attributes
// are ignored as required by STUN.
func ParseSTUNBindingSuccess(packet []byte, expectedTransactionID [12]byte) (*net.UDPAddr, error) {
	messageType, transactionID, err := parseSTUNHeader(packet)
	if err != nil || messageType != stunBindingSuccess || transactionID != expectedTransactionID {
		return nil, errSTUN
	}
	var mapped *net.UDPAddr
	for offset := stunHeaderSize; offset < len(packet); {
		attributeType := binary.BigEndian.Uint16(packet[offset : offset+2])
		length := int(binary.BigEndian.Uint16(packet[offset+2 : offset+4]))
		valueStart := offset + 4
		valueEnd := valueStart + length
		paddedEnd := valueStart + ((length + 3) &^ 3)
		if valueEnd > len(packet) || paddedEnd > len(packet) {
			return nil, errSTUN
		}
		value := packet[valueStart:valueEnd]
		switch attributeType {
		case stunXORMappedAddress:
			if mapped != nil || len(value) < 4 || value[0] != 0 {
				return nil, errSTUN
			}
			port := binary.BigEndian.Uint16(value[2:4]) ^ uint16(stunMagicCookie>>16)
			var ip net.IP
			switch value[1] {
			case 0x01:
				if len(value) != 8 {
					return nil, errSTUN
				}
				mask := make([]byte, 4)
				binary.BigEndian.PutUint32(mask, stunMagicCookie)
				ip = make(net.IP, 4)
				for i := range ip {
					ip[i] = value[4+i] ^ mask[i]
				}
			case 0x02:
				if len(value) != 20 {
					return nil, errSTUN
				}
				mask := make([]byte, 16)
				binary.BigEndian.PutUint32(mask[:4], stunMagicCookie)
				copy(mask[4:], transactionID[:])
				ip = make(net.IP, 16)
				for i := range ip {
					ip[i] = value[4+i] ^ mask[i]
				}
			default:
				return nil, errSTUN
			}
			if port == 0 || ip.IsUnspecified() || ip.IsMulticast() {
				return nil, errSTUN
			}
			mapped = &net.UDPAddr{IP: ip, Port: int(port)}
		default:
			if attributeType < 0x8000 {
				return nil, errSTUN
			}
		}
		offset = paddedEnd
	}
	if mapped == nil {
		return nil, errSTUN
	}
	return mapped, nil
}

// DiscoverServerReflexiveAddress performs one bounded STUN Binding
// transaction. Failure is non-fatal to CLP because host candidates and relay
// paths remain available.
func DiscoverServerReflexiveAddress(conn *net.UDPConn, server *net.UDPAddr, peerID string, timeout time.Duration) (*net.UDPAddr, error) {
	if conn == nil || server == nil || timeout <= 0 {
		return nil, errSTUN
	}
	request, transactionID, err := NewSTUNBindingRequest(peerID)
	if err != nil {
		return nil, err
	}
	if err := conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return nil, err
	}
	defer conn.SetReadDeadline(time.Time{})
	if _, err := conn.WriteToUDP(request, server); err != nil {
		return nil, err
	}
	buffer := make([]byte, 1500)
	for {
		n, source, err := conn.ReadFromUDP(buffer)
		if err != nil {
			return nil, err
		}
		if source.Port != server.Port || !source.IP.Equal(server.IP) {
			continue
		}
		mapped, err := ParseSTUNBindingSuccess(buffer[:n], transactionID)
		if err == nil {
			return mapped, nil
		}
	}
}

func parseSTUNHeader(packet []byte) (uint16, [12]byte, error) {
	var transactionID [12]byte
	if len(packet) < stunHeaderSize || packet[0]&0xC0 != 0 ||
		binary.BigEndian.Uint16(packet[2:4])%4 != 0 ||
		int(binary.BigEndian.Uint16(packet[2:4])) != len(packet)-stunHeaderSize ||
		binary.BigEndian.Uint32(packet[4:8]) != stunMagicCookie {
		return 0, transactionID, errSTUN
	}
	copy(transactionID[:], packet[8:20])
	return binary.BigEndian.Uint16(packet[:2]), transactionID, nil
}

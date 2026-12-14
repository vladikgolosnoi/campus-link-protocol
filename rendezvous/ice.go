package rendezvous

// This file implements the authenticated subset of RFC 8445 connectivity
// checks used by CLP. It deliberately keeps the STUN message model small.
import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"net"
)

const (
	icePriority        = uint16(0x0024)
	iceUseCandidate    = uint16(0x0025)
	iceRoleControlled  = uint16(0x8029)
	iceRoleControlling = uint16(0x802a)
	iceFingerprint     = uint16(0x8028)
	iceErrorCode       = uint16(0x0009)
	iceBindingError    = uint16(0x0111)
)

var ErrICESTUN = errors.New("invalid authenticated ICE STUN message")

type ICECheck struct {
	TransactionID [12]byte
	Username      string
	Priority      uint32
	Controlling   bool
	TieBreaker    uint64
	UseCandidate  bool
	ErrorCode     int
}

// ResolveICEPeerRoleConflict applies RFC 8445 section 7.3.1.1. localControlling
// is true for ICE-CONTROLLING; reject means send a 487 Role Conflict response.
func ResolveICEPeerRoleConflict(localControlling bool, localTie, remoteTie uint64) (roleAfter bool, reject bool) {
	if localControlling {
		if localTie >= remoteTie {
			return localControlling, true
		}
		return false, false
	}
	if localTie >= remoteTie {
		return true, false
	}
	return localControlling, true
}

func IsSTUNMessage(p []byte) bool {
	return len(p) >= 20 && p[0]&0xc0 == 0 && binary.BigEndian.Uint32(p[4:8]) == stunMagicCookie
}

func appendICEAttr(dst []byte, typ uint16, value []byte) []byte {
	start := len(dst)
	dst = append(dst, 0, 0, 0, 0)
	binary.BigEndian.PutUint16(dst[start:start+2], typ)
	binary.BigEndian.PutUint16(dst[start+2:start+4], uint16(len(value)))
	dst = append(dst, value...)
	for len(dst)%4 != 0 {
		dst = append(dst, 0)
	}
	return dst
}

func finishICESTUN(packet []byte, key []byte) []byte {
	miStart := len(packet)
	binary.BigEndian.PutUint16(packet[2:4], uint16(miStart-20+24))
	packet = appendICEAttr(packet, stunMessageIntegrity, make([]byte, 20))
	mac := hmac.New(sha1.New, key)
	_, _ = mac.Write(packet[:miStart])
	copy(packet[miStart+4:miStart+24], mac.Sum(nil))
	fpStart := len(packet)
	binary.BigEndian.PutUint16(packet[2:4], uint16(fpStart-20+8))
	packet = appendICEAttr(packet, iceFingerprint, make([]byte, 4))
	binary.BigEndian.PutUint32(packet[fpStart+4:fpStart+8], crc32.ChecksumIEEE(packet[:fpStart])^0x5354554e)
	return packet
}

func NewICEBindingRequest(localUfrag, remoteUfrag string, remotePwd []byte, priority uint32, controlling bool, tieBreaker uint64, nominate bool) ([]byte, [12]byte, error) {
	var tx [12]byte
	if len(localUfrag) == 0 || len(remoteUfrag) == 0 || len(remotePwd) < 16 || priority == 0 || (nominate && !controlling) {
		return nil, tx, ErrICESTUN
	}
	if _, err := rand.Read(tx[:]); err != nil {
		return nil, tx, err
	}
	p := make([]byte, 20)
	binary.BigEndian.PutUint16(p[:2], stunBindingRequest)
	binary.BigEndian.PutUint32(p[4:8], stunMagicCookie)
	copy(p[8:20], tx[:])
	p = appendICEAttr(p, stunUsername, []byte(remoteUfrag+":"+localUfrag))
	var value [4]byte
	binary.BigEndian.PutUint32(value[:], priority)
	p = appendICEAttr(p, icePriority, value[:])
	var role [8]byte
	binary.BigEndian.PutUint64(role[:], tieBreaker)
	roleType := iceRoleControlled
	if controlling {
		roleType = iceRoleControlling
	}
	p = appendICEAttr(p, roleType, role[:])
	if nominate {
		p = appendICEAttr(p, iceUseCandidate, nil)
	}
	return finishICESTUN(p, remotePwd), tx, nil
}

func ParseICEBindingRequest(p []byte, expectedUsername string, localPwd []byte) (ICECheck, error) {
	var c ICECheck
	typ, tx, err := parseSTUNHeader(p)
	if err != nil || typ != stunBindingRequest || len(localPwd) < 16 {
		return c, ErrICESTUN
	}
	c.TransactionID = tx
	var username string
	var hasRole, hasPriority, hasMI, hasFP bool
	miStart := -1
	fpStart := -1
	for off := 20; off < len(p); {
		if off+4 > len(p) {
			return c, ErrICESTUN
		}
		t := binary.BigEndian.Uint16(p[off : off+2])
		n := int(binary.BigEndian.Uint16(p[off+2 : off+4]))
		end := off + 4 + n
		padded := off + 4 + ((n + 3) &^ 3)
		if end > len(p) || padded > len(p) {
			return c, ErrICESTUN
		}
		v := p[off+4 : end]
		switch t {
		case stunUsername:
			if username != "" {
				return c, ErrICESTUN
			}
			username = string(v)
		case icePriority:
			if n != 4 || hasPriority {
				return c, ErrICESTUN
			}
			c.Priority = binary.BigEndian.Uint32(v)
			hasPriority = true
		case iceRoleControlling, iceRoleControlled:
			if n != 8 || hasRole {
				return c, ErrICESTUN
			}
			c.Controlling = t == iceRoleControlling
			c.TieBreaker = binary.BigEndian.Uint64(v)
			hasRole = true
		case stunMessageIntegrity:
			if n != 20 || hasMI {
				return c, ErrICESTUN
			}
			miStart = off
			hasMI = true
		case iceFingerprint:
			if n != 4 || hasFP || padded != len(p) {
				return c, ErrICESTUN
			}
			fpStart = off
			hasFP = true
		case iceUseCandidate:
			if n != 0 || c.UseCandidate {
				return c, ErrICESTUN
			}
			c.UseCandidate = true
		default:
			if t < 0x8000 {
				return c, ErrICESTUN
			}
		}
		off = padded
	}
	// Every ICE attribute that affects authentication, role, or nomination must
	// be covered by MESSAGE-INTEGRITY. Only FINGERPRINT may follow it.
	if !hasMI || !hasFP || fpStart != miStart+24 || !hasRole || !hasPriority || username != expectedUsername || c.Priority == 0 || (c.UseCandidate && !c.Controlling) {
		return c, ErrICESTUN
	}
	macInput := append([]byte(nil), p[:miStart]...)
	binary.BigEndian.PutUint16(macInput[2:4], uint16(miStart-20+24))
	mac := hmac.New(sha1.New, localPwd)
	_, _ = mac.Write(macInput)
	if !hmac.Equal(mac.Sum(nil), p[miStart+4:miStart+24]) {
		return c, ErrICESTUN
	}
	fpInput := append([]byte(nil), p[:fpStart]...)
	if crc32.ChecksumIEEE(fpInput)^0x5354554e != binary.BigEndian.Uint32(p[fpStart+4:fpStart+8]) {
		return c, ErrICESTUN
	}
	c.Username = username
	return c, nil
}

func MarshalICEBindingSuccess(tx [12]byte, source *net.UDPAddr, pwd []byte) ([]byte, error) {
	if source == nil || source.IP == nil {
		return nil, ErrICESTUN
	}
	p := make([]byte, 20)
	binary.BigEndian.PutUint16(p[:2], stunBindingSuccess)
	binary.BigEndian.PutUint32(p[4:8], stunMagicCookie)
	copy(p[8:20], tx[:])
	ip4, ip6 := source.IP.To4(), source.IP.To16()
	ip := ip6
	family := byte(2)
	if ip4 != nil {
		ip = ip4
		family = 1
	}
	if ip == nil || source.Port < 1 || source.Port > 65535 {
		return nil, ErrICESTUN
	}
	v := make([]byte, 4+len(ip))
	v[1] = family
	binary.BigEndian.PutUint16(v[2:4], uint16(source.Port)^uint16(stunMagicCookie>>16))
	mask := make([]byte, 16)
	binary.BigEndian.PutUint32(mask[:4], stunMagicCookie)
	copy(mask[4:], tx[:])
	for i := range ip {
		v[4+i] = ip[i] ^ mask[i]
	}
	p = appendICEAttr(p, stunXORMappedAddress, v)
	return finishICESTUN(p, pwd), nil
}

func MarshalICEBindingRoleConflict(tx [12]byte, pwd []byte) []byte {
	p := make([]byte, 20)
	binary.BigEndian.PutUint16(p[:2], iceBindingError)
	binary.BigEndian.PutUint32(p[4:8], stunMagicCookie)
	copy(p[8:20], tx[:])
	// ERROR-CODE: class 4, number 87, reason phrase "Role Conflict".
	v := []byte{0, 0, 4, 87, 'R', 'o', 'l', 'e', ' ', 'C', 'o', 'n', 'f', 'l', 'i', 'c', 't'}
	p = appendICEAttr(p, iceErrorCode, v)
	return finishICESTUN(p, pwd)
}

func verifyICEResponse(p []byte, expectedType uint16, tx [12]byte, pwd []byte) error {
	typ, got, err := parseSTUNHeader(p)
	if err != nil || typ != expectedType || got != tx {
		return ErrICESTUN
	}
	miStart, fpStart := -1, -1
	for off := 20; off < len(p); {
		if off+4 > len(p) {
			return ErrICESTUN
		}
		t := binary.BigEndian.Uint16(p[off : off+2])
		n := int(binary.BigEndian.Uint16(p[off+2 : off+4]))
		end := off + 4 + n
		padded := off + 4 + ((n + 3) &^ 3)
		if end > len(p) || padded > len(p) {
			return ErrICESTUN
		}
		if t == stunMessageIntegrity && n == 20 {
			if miStart >= 0 {
				return ErrICESTUN
			}
			miStart = off
		}
		if t == iceFingerprint && n == 4 && padded == len(p) {
			if fpStart >= 0 {
				return ErrICESTUN
			}
			fpStart = off
		}
		off = padded
	}
	// CLP emits all response attributes before MESSAGE-INTEGRITY; permitting
	// anything between integrity and fingerprint would leave it unauthenticated.
	if miStart < 0 || fpStart != miStart+24 {
		return ErrICESTUN
	}
	q := append([]byte(nil), p[:miStart]...)
	binary.BigEndian.PutUint16(q[2:4], uint16(miStart-20+24))
	m := hmac.New(sha1.New, pwd)
	_, _ = m.Write(q)
	if !hmac.Equal(m.Sum(nil), p[miStart+4:miStart+24]) {
		return ErrICESTUN
	}
	if crc32.ChecksumIEEE(p[:fpStart])^0x5354554e != binary.BigEndian.Uint32(p[fpStart+4:fpStart+8]) {
		return ErrICESTUN
	}
	return nil
}

func ParseICEBindingError(p []byte, tx [12]byte, pwd []byte) (int, error) {
	if err := verifyICEResponse(p, iceBindingError, tx, pwd); err != nil {
		return 0, err
	}
	code := 0
	for off := 20; off < len(p); {
		t := binary.BigEndian.Uint16(p[off : off+2])
		n := int(binary.BigEndian.Uint16(p[off+2 : off+4]))
		v := p[off+4 : off+4+n]
		if t == iceErrorCode && n >= 4 {
			code = int(v[2]&7)*100 + int(v[3])
			break
		}
		off += 4 + ((n + 3) &^ 3)
	}
	if code == 0 {
		return 0, ErrICESTUN
	}
	return code, nil
}

func ParseICEBindingResponse(p []byte, tx [12]byte, pwd []byte) error {
	if err := verifyICEResponse(p, stunBindingSuccess, tx, pwd); err != nil {
		return err
	}
	for off := 20; off < len(p); {
		t := binary.BigEndian.Uint16(p[off : off+2])
		n := int(binary.BigEndian.Uint16(p[off+2 : off+4]))
		v := p[off+4 : off+4+n]
		if t == stunXORMappedAddress {
			if (n == 8 && v[1] == 1) || (n == 20 && v[1] == 2) {
				return nil
			}
			return ErrICESTUN
		}
		off += 4 + ((n + 3) &^ 3)
	}
	return ErrICESTUN
}

package rendezvous

import (
	"encoding/binary"
	"hash/crc32"
	"net"
	"testing"
)

func insertUnauthenticatedICEAttribute(packet []byte, typ uint16, value []byte) []byte {
	// ICE builders place the eight-byte FINGERPRINT last. Insert a field just
	// before it and recompute only the public CRC, leaving MESSAGE-INTEGRITY
	// intact to model an on-path packet modification.
	fingerprintStart := len(packet) - 8
	modified := append([]byte(nil), packet[:fingerprintStart]...)
	modified = appendICEAttr(modified, typ, value)
	binary.BigEndian.PutUint16(modified[2:4], uint16(len(modified)-20+8))
	newFingerprintStart := len(modified)
	modified = appendICEAttr(modified, iceFingerprint, make([]byte, 4))
	binary.BigEndian.PutUint32(modified[newFingerprintStart+4:newFingerprintStart+8], crc32.ChecksumIEEE(modified[:newFingerprintStart])^0x5354554e)
	return modified
}

func TestICEBindingRequestAndResponseAuthentication(t *testing.T) {
	alicePwd := []byte("0123456789abcdef0123456789abcdef")
	bobPwd := []byte("fedcba9876543210fedcba9876543210")
	req, tx, err := NewICEBindingRequest("aliceuf", "bobuf", bobPwd, 0x6effffff, true, 0x1020304050607080, true)
	if err != nil {
		t.Fatal(err)
	}
	if !IsSTUNMessage(req) {
		t.Fatal("request was not recognized as STUN")
	}
	check, err := ParseICEBindingRequest(req, "bobuf:aliceuf", bobPwd)
	if err != nil {
		t.Fatal(err)
	}
	if check.TransactionID != tx || !check.Controlling || !check.UseCandidate || check.Priority != 0x6effffff || check.TieBreaker != 0x1020304050607080 {
		t.Fatalf("unexpected parsed ICE request: %+v", check)
	}
	if _, err := ParseICEBindingRequest(req, "bobuf:aliceuf", alicePwd); err == nil {
		t.Fatal("accepted request with wrong ICE password")
	}
	if _, _, err := NewICEBindingRequest("aliceuf", "bobuf", bobPwd, 1, false, 1, true); err == nil {
		t.Fatal("built USE-CANDIDATE for a controlled agent")
	}
	unencryptedNomination, _, err := NewICEBindingRequest("aliceuf", "bobuf", bobPwd, 0x6effffff, true, 0x1020304050607080, false)
	if err != nil {
		t.Fatal(err)
	}
	modifiedRequest := insertUnauthenticatedICEAttribute(unencryptedNomination, iceUseCandidate, nil)
	if _, err := ParseICEBindingRequest(modifiedRequest, "bobuf:aliceuf", bobPwd); err == nil {
		t.Fatal("accepted unauthenticated USE-CANDIDATE after MESSAGE-INTEGRITY")
	}
	response, err := MarshalICEBindingSuccess(tx, &net.UDPAddr{IP: net.ParseIP("203.0.113.4"), Port: 50000}, alicePwd)
	if err != nil {
		t.Fatal(err)
	}
	if err := ParseICEBindingResponse(response, tx, alicePwd); err != nil {
		t.Fatal(err)
	}
	modifiedResponse := insertUnauthenticatedICEAttribute(response, 0x8022, []byte("forged"))
	if err := ParseICEBindingResponse(modifiedResponse, tx, alicePwd); err == nil {
		t.Fatal("accepted an unauthenticated response attribute after MESSAGE-INTEGRITY")
	}
	if err := ParseICEBindingResponse(response, tx, bobPwd); err == nil {
		t.Fatal("accepted response with wrong password")
	}
	response[len(response)-1] ^= 1
	if err := ParseICEBindingResponse(response, tx, alicePwd); err == nil {
		t.Fatal("accepted response with invalid fingerprint")
	}
	conflict := MarshalICEBindingRoleConflict(tx, alicePwd)
	if code, err := ParseICEBindingError(conflict, tx, alicePwd); err != nil || code != 487 {
		t.Fatalf("role conflict response: code=%d err=%v", code, err)
	}
	if _, err := ParseICEBindingError(conflict, tx, bobPwd); err == nil {
		t.Fatal("accepted role conflict with wrong password")
	}
}

func TestICEPeerRoleConflictTieBreak(t *testing.T) {
	cases := []struct {
		name                 string
		local                bool
		localTie, remoteTie  uint64
		wantRole, wantReject bool
	}{
		{"controlling wins", true, 9, 8, true, true},
		{"controlling yields", true, 8, 9, false, false},
		{"controlled wins", false, 9, 8, true, false},
		{"controlled yields", false, 8, 9, false, true},
		{"equal controlling tie", true, 9, 9, true, true},
		{"equal controlled tie", false, 9, 9, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			role, reject := ResolveICEPeerRoleConflict(tc.local, tc.localTie, tc.remoteTie)
			if role != tc.wantRole || reject != tc.wantReject {
				t.Fatalf("role=%t reject=%t; want %t %t", role, reject, tc.wantRole, tc.wantReject)
			}
		})
	}
}

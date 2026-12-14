package wire

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newTestAuthenticatedCipherPair(t *testing.T, a, b Identity, sid [16]byte, peerA, peerB string) (*Cipher, *Cipher, string, string) {
	t.Helper()
	room := "MFRGGZDFMZTWQ2LKNNWG23TPOI"
	signatureA, err := a.SignEphemeral(room, peerA)
	if err != nil {
		t.Fatal(err)
	}
	signatureB, err := b.SignEphemeral(room, peerB)
	if err != nil {
		t.Fatal(err)
	}
	ca, fingerprintA, err := NewAuthenticatedCipher(a, b.Public, b.SigningPublic, signatureB, room, peerA, peerB, sid)
	if err != nil {
		t.Fatal(err)
	}
	cb, fingerprintB, err := NewAuthenticatedCipher(b, a.Public, a.SigningPublic, signatureA, room, peerB, peerA, sid)
	if err != nil {
		t.Fatal(err)
	}
	return ca, cb, fingerprintA, fingerprintB
}

func TestPersistentIdentitySignsEphemeralCallKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "identity.key")
	a, err := LoadOrCreateIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	b, err := LoadOrCreateIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(a.SigningPublic) != string(b.SigningPublic) {
		t.Fatal("persistent signing identity changed after reload")
	}
	if string(a.Public) == string(b.Public) {
		t.Fatal("ephemeral X25519 key was reused across loads")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 5+32 {
		t.Fatalf("identity file has %d bytes; want version marker plus a 32-byte seed", info.Size())
	}
	identityB, err := LoadOrCreateIdentity(filepath.Join(t.TempDir(), "peer-b.key"))
	if err != nil {
		t.Fatal(err)
	}

	room, peerA, peerB := "MFRGGZDFMZTWQ2LKNNWG23TPOI", "peer-a", "peer-b"
	signatureA, err := a.SignEphemeral(room, peerA)
	if err != nil {
		t.Fatal(err)
	}
	signatureB, err := identityB.SignEphemeral(room, peerB)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyIdentitySignature(a.SigningPublic, a.Public, signatureA, room, peerA); err != nil {
		t.Fatalf("valid signature was rejected: %v", err)
	}
	if err := VerifyIdentitySignature(a.SigningPublic, a.Public, signatureA, room, peerB); err == nil {
		t.Fatal("signature was accepted for another signaling peer ID")
	}
	if err := VerifyIdentitySignature(a.SigningPublic, a.Public, signatureA, "another-room", peerA); err == nil {
		t.Fatal("signature was accepted for another room")
	}
	other, err := NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyIdentitySignature(other.SigningPublic, a.Public, signatureA, room, peerA); err == nil {
		t.Fatal("signature was accepted under another identity")
	}

	var sid [16]byte
	sid[0] = 9
	ca, fingerprintA, err := NewAuthenticatedCipher(a, identityB.Public, identityB.SigningPublic, signatureB, room, peerA, peerB, sid)
	if err != nil {
		t.Fatal(err)
	}
	cb, fingerprintB, err := NewAuthenticatedCipher(identityB, a.Public, a.SigningPublic, signatureA, room, peerB, peerA, sid)
	if err != nil {
		t.Fatal(err)
	}
	if fingerprintA == fingerprintB {
		t.Fatal("different peer identities unexpectedly share the same identity fingerprint")
	}
	header, err := NewHeader(TypeData, 0, sid, 1, time.Now(), 5)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := ca.Seal(header, []byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	opened, err := cb.Open(sealed)
	if err != nil || string(opened.Payload) != "hello" {
		t.Fatalf("authenticated peers could not exchange ciphertext: %q, %v", opened.Payload, err)
	}

	modified := append([]byte(nil), signatureB...)
	modified[0] ^= 0x80
	if _, _, err := NewAuthenticatedCipher(a, identityB.Public, identityB.SigningPublic, modified, room, peerA, peerB, sid); err == nil {
		t.Fatal("tampered session-key signature was accepted")
	}
}

func TestPersistentIdentityRejectsCorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "identity.key")
	if err := os.WriteFile(path, []byte("not-an-identity"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateIdentity(path); err == nil {
		t.Fatal("corrupt identity file was replaced silently")
	}
}

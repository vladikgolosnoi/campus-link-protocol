package wire

import (
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

var ErrIdentity = errors.New("invalid CLP/10 peer identity")

var identityFileMagic = []byte{'C', 'L', 'P', 'I', 1}

// LoadOrCreateIdentity keeps a stable Ed25519 identity on disk while creating
// a fresh X25519 key for each process. The file contains only the Ed25519 seed.
func LoadOrCreateIdentity(path string) (Identity, error) {
	if path == "" {
		return Identity{}, ErrIdentity
	}
	identity, err := loadIdentity(path)
	if err == nil {
		return identity, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return Identity{}, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return Identity{}, fmt.Errorf("create identity directory: %w", err)
	}
	_, signingPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return Identity{}, err
	}
	defer clear(signingPrivate)
	record := append(append([]byte(nil), identityFileMagic...), signingPrivate.Seed()...)
	defer clear(record)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		return loadIdentity(path)
	}
	if err != nil {
		return Identity{}, fmt.Errorf("create identity file: %w", err)
	}
	_, writeErr := file.Write(record)
	syncErr := file.Sync()
	closeErr := file.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil {
		_ = os.Remove(path)
		return Identity{}, errors.Join(writeErr, syncErr, closeErr)
	}
	return loadIdentity(path)
}

func loadIdentity(path string) (Identity, error) {
	record, err := os.ReadFile(path)
	if err != nil {
		return Identity{}, err
	}
	defer clear(record)
	if len(record) != len(identityFileMagic)+ed25519.SeedSize || string(record[:len(identityFileMagic)]) != string(identityFileMagic) {
		return Identity{}, ErrIdentity
	}
	signingPrivate := ed25519.NewKeyFromSeed(record[len(identityFileMagic):])
	signingPublic := append(ed25519.PublicKey(nil), signingPrivate.Public().(ed25519.PublicKey)...)
	x25519Private, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return Identity{}, err
	}
	return Identity{
		Private: x25519Private, Public: append([]byte(nil), x25519Private.PublicKey().Bytes()...),
		SigningPrivate: signingPrivate, SigningPublic: signingPublic,
	}, nil
}

// SignEphemeral binds a call's ephemeral X25519 key to the caller's stable
// identity, room token, and fresh signaling peer ID.
func (i Identity) SignEphemeral(room, peerID string) ([]byte, error) {
	if len(i.Public) != 32 || len(i.SigningPrivate) != ed25519.PrivateKeySize || room == "" || peerID == "" {
		return nil, ErrIdentity
	}
	return ed25519.Sign(i.SigningPrivate, ephemeralIdentityTranscript(room, peerID, i.Public)), nil
}

func VerifyIdentitySignature(identityPublic, ephemeralPublic, signature []byte, room, peerID string) error {
	if len(identityPublic) != ed25519.PublicKeySize || len(ephemeralPublic) != 32 || len(signature) != ed25519.SignatureSize || room == "" || peerID == "" {
		return ErrIdentity
	}
	if !ed25519.Verify(ed25519.PublicKey(identityPublic), ephemeralIdentityTranscript(room, peerID, ephemeralPublic), signature) {
		return ErrIdentity
	}
	return nil
}

// SignRegistrationKey binds a short-lived UDP-authentication key to the
// persistent identity and ephemeral X25519 call key.
func (i Identity) SignRegistrationKey(registrationPublic []byte, room, peerID string) ([]byte, error) {
	if len(i.Public) != 32 || len(i.SigningPrivate) != ed25519.PrivateKeySize || len(registrationPublic) != ed25519.PublicKeySize || room == "" || peerID == "" {
		return nil, ErrIdentity
	}
	return ed25519.Sign(i.SigningPrivate, registrationKeyTranscript(i.SigningPublic, i.Public, registrationPublic, room, peerID)), nil
}

func VerifyRegistrationKey(identityPublic, ephemeralPublic, registrationPublic, signature []byte, room, peerID string) error {
	if len(identityPublic) != ed25519.PublicKeySize || len(ephemeralPublic) != 32 || len(registrationPublic) != ed25519.PublicKeySize || len(signature) != ed25519.SignatureSize || room == "" || peerID == "" {
		return ErrIdentity
	}
	if !ed25519.Verify(ed25519.PublicKey(identityPublic), registrationKeyTranscript(identityPublic, ephemeralPublic, registrationPublic, room, peerID), signature) {
		return ErrIdentity
	}
	return nil
}

func registrationKeyTranscript(identityPublic, ephemeralPublic, registrationPublic []byte, room, peerID string) []byte {
	transcript := make([]byte, 0, len(room)+len(peerID)+len(identityPublic)+len(ephemeralPublic)+len(registrationPublic)+40)
	transcript = append(transcript, []byte("CLP/10 UDP registration key\x00")...)
	transcript = append(transcript, []byte(room)...)
	transcript = append(transcript, 0)
	transcript = append(transcript, []byte(peerID)...)
	transcript = append(transcript, 0)
	transcript = append(transcript, identityPublic...)
	transcript = append(transcript, ephemeralPublic...)
	transcript = append(transcript, registrationPublic...)
	return transcript
}

// IdentityFingerprint returns the short, human-shareable SHA-256 fingerprint
// of a stable identity public key.
func IdentityFingerprint(publicKey []byte) (string, error) {
	if len(publicKey) != ed25519.PublicKeySize {
		return "", ErrIdentity
	}
	fingerprint := sha256.Sum256(publicKey)
	return hex.EncodeToString(fingerprint[:12]), nil
}

// NewAuthenticatedCipher authenticates the remote ephemeral key with its
// Ed25519 identity and mixes both signing keys into the session key schedule.
func NewAuthenticatedCipher(identity Identity, remoteEphemeral, remoteSigningPublic, remoteSignature []byte, room, localID, remoteID string, sid [16]byte) (*Cipher, string, error) {
	if len(identity.SigningPublic) != ed25519.PublicKeySize {
		return nil, "", ErrIdentity
	}
	if err := VerifyIdentitySignature(remoteSigningPublic, remoteEphemeral, remoteSignature, room, remoteID); err != nil {
		return nil, "", ErrIdentity
	}
	identityKeys := [][]byte{
		append([]byte(nil), identity.SigningPublic...),
		append([]byte(nil), remoteSigningPublic...),
	}
	if string(identityKeys[0]) > string(identityKeys[1]) {
		identityKeys[0], identityKeys[1] = identityKeys[1], identityKeys[0]
	}
	identityContext := append(identityKeys[0], identityKeys[1]...)
	cipher, _, err := newCipher(identity, remoteEphemeral, sid, localID, remoteID, identityContext)
	if err != nil {
		return nil, "", err
	}
	fingerprint, err := IdentityFingerprint(remoteSigningPublic)
	if err != nil {
		return nil, "", err
	}
	return cipher, fingerprint, nil
}

func ephemeralIdentityTranscript(room, peerID string, publicKey []byte) []byte {
	transcript := make([]byte, 0, len(room)+len(peerID)+len(publicKey)+32)
	transcript = append(transcript, []byte("CLP/10 ephemeral identity\x00")...)
	transcript = append(transcript, []byte(room)...)
	transcript = append(transcript, 0)
	transcript = append(transcript, []byte(peerID)...)
	transcript = append(transcript, 0)
	transcript = append(transcript, publicKey...)
	return transcript
}

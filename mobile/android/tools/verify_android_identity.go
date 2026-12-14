package main

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"

	"campus-protocol/wire"
)

type identityFixture struct {
	Room                  string `json:"room"`
	PeerID                string `json:"peerId"`
	PublicKey             string `json:"publicKey"`
	IdentityKey           string `json:"identityKey"`
	IdentitySignature     string `json:"identitySignature"`
	RegistrationKey       string `json:"registrationKey"`
	RegistrationSignature string `json:"registrationSignature"`
}

func decode(value string) []byte {
	bytes, err := hex.DecodeString(value)
	if err != nil {
		panic(err)
	}
	return bytes
}

func main() {
	if len(os.Args) != 2 {
		panic("usage: verify_android_identity <fixture.json>")
	}
	data, err := os.ReadFile(os.Args[1])
	if err != nil {
		panic(err)
	}
	var fixture identityFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		panic(err)
	}
	if err := wire.VerifyIdentitySignature(decode(fixture.IdentityKey), decode(fixture.PublicKey), decode(fixture.IdentitySignature), fixture.Room, fixture.PeerID); err != nil {
		panic(fmt.Errorf("Go rejected Android identity signature: %w", err))
	}
	if err := wire.VerifyRegistrationKey(decode(fixture.IdentityKey), decode(fixture.PublicKey), decode(fixture.RegistrationKey), decode(fixture.RegistrationSignature), fixture.Room, fixture.PeerID); err != nil {
		panic(fmt.Errorf("Go rejected Android registration signature: %w", err))
	}
	fmt.Println("Ed25519 interop passed: Go verified both Android identity signatures.")
}

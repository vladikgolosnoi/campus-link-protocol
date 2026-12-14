package main

import (
	"crypto/ecdh"
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"os"
	"time"

	"campus-protocol/wire"
)

func main() {
	room := "MFRGGZDFMZTWQ2LKNNWG23TPOI"
	idA, idB := "00112233445566778899aabbccddeeff", "ffeeddccbbaa99887766554433221100"
	identityA, err := identity(0x11, 0x31)
	check(err)
	identityB, err := identity(0x22, 0x42)
	check(err)
	signatureA, err := identityA.SignEphemeral(room, idA)
	check(err)
	signatureB, err := identityB.SignEphemeral(room, idB)
	check(err)
	var sid [16]byte
	for i := range sid { sid[i] = byte(0xa0 + i) }
	cipherB, _, err := wire.NewAuthenticatedCipher(identityB, identityA.Public, identityA.SigningPublic, signatureA, room, idB, idA, sid)
	check(err)
	header, err := wire.NewHeader(wire.TypePing, 0, sid, 1, time.Unix(0, 0), len("CLP/10-Go-vector"))
	check(err)
	packet, err := cipherB.Seal(header, []byte("CLP/10-Go-vector"))
	check(err)
	epochHeader, err := wire.NewHeader(wire.TypePing, 0, sid, 1_048_577, time.Unix(0, 0), len("CLP/10-Go-epoch-1"))
	check(err)
	epochPacket, err := cipherB.Seal(epochHeader, []byte("CLP/10-Go-epoch-1"))
	check(err)
	values := map[string]string{
		"room": room, "idA": idA, "idB": idB, "sid": hex.EncodeToString(sid[:]),
		"xPrivateA": hex.EncodeToString(identityA.Private.Bytes()), "edSeedA": hex.EncodeToString(identityA.SigningPrivate.Seed()),
		"xPublicA": hex.EncodeToString(identityA.Public), "edPublicA": hex.EncodeToString(identityA.SigningPublic),
		"xPublicB": hex.EncodeToString(identityB.Public), "edPublicB": hex.EncodeToString(identityB.SigningPublic),
		"signatureB": hex.EncodeToString(signatureB), "packetB": hex.EncodeToString(packet), "packetBEpoch1": hex.EncodeToString(epochPacket),
		"clear": "CLP/10-Go-vector",
	}
	for key, value := range values { fmt.Printf("%s=%s\n", key, value) }
}

func identity(xByte, edByte byte) (wire.Identity, error) {
	xseed := make([]byte, 32); for i := range xseed { xseed[i] = xByte }
	xkey, err := ecdh.X25519().NewPrivateKey(xseed); if err != nil { return wire.Identity{}, err }
	seed := make([]byte, ed25519.SeedSize); for i := range seed { seed[i] = edByte }
	signing := ed25519.NewKeyFromSeed(seed)
	return wire.Identity{Private: xkey, Public: xkey.PublicKey().Bytes(), SigningPrivate: signing, SigningPublic: signing.Public().(ed25519.PublicKey)}, nil
}

func check(err error) { if err != nil { fmt.Fprintln(os.Stderr, err); os.Exit(1) } }

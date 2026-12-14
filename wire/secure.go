package wire

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"sort"
	"sync"
)

var ErrReplay = errors.New("replayed CLP packet")

type Identity struct {
	Private        *ecdh.PrivateKey
	Public         []byte
	SigningPrivate ed25519.PrivateKey
	SigningPublic  ed25519.PublicKey
}

func NewIdentity() (Identity, error) {
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return Identity{}, err
	}
	pub, signingKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return Identity{}, err
	}
	return Identity{Private: key, Public: append([]byte(nil), key.PublicKey().Bytes()...), SigningPrivate: signingKey, SigningPublic: pub}, nil
}

// Cipher uses independent forward-ratcheting traffic keys in each direction.
type Cipher struct {
	tx  *trafficKeySchedule
	rx  *trafficKeySchedule
	sid [16]byte
}

type trafficKeySchedule struct {
	mu          sync.Mutex
	chain       [32]byte // ratchets forward; previous chain keys are discarded
	sid         [16]byte
	keys        map[uint32]cipher.AEAD
	current     uint32
	initialized bool
}

var ErrKeyEpochTooFar = errors.New("CLP packet key epoch is too far ahead")
var ErrKeyEpochExpired = errors.New("CLP packet key epoch has expired")

const maxForwardEpochJump = 64

func newCipher(identity Identity, remotePublic []byte, sid [16]byte, localID, remoteID string, identityContext []byte) (*Cipher, string, error) {
	remote, err := ecdh.X25519().NewPublicKey(remotePublic)
	if err != nil {
		return nil, "", fmt.Errorf("invalid peer key: %w", err)
	}
	secret, err := identity.Private.ECDH(remote)
	if err != nil {
		return nil, "", err
	}
	ids := []string{localID, remoteID}
	sort.Strings(ids)
	context := append(append([]byte("campus-link-v10\x00"), sid[:]...), []byte(ids[0]+"\x00"+ids[1])...)
	context = append(context, identityContext...)
	material := hkdfSHA256(secret, sid[:], context, 64)
	localIsLo := localID == ids[0]
	var txRoot, rxRoot []byte
	if localIsLo {
		txRoot, rxRoot = material[:32], material[32:]
	} else {
		txRoot, rxRoot = material[32:], material[:32]
	}
	publicKeys := [][]byte{append([]byte(nil), identity.Public...), append([]byte(nil), remotePublic...)}
	sort.Slice(publicKeys, func(i, j int) bool { return string(publicKeys[i]) < string(publicKeys[j]) })
	fingerprint := sha256.Sum256(append(publicKeys[0], publicKeys[1]...))
	tx := newTrafficKeySchedule(txRoot, sid)
	rx := newTrafficKeySchedule(rxRoot, sid)
	clear(secret)
	clear(material)
	return &Cipher{tx: tx, rx: rx, sid: sid}, fmt.Sprintf("%x", fingerprint[:12]), nil
}

func newTrafficKeySchedule(root []byte, sid [16]byte) *trafficKeySchedule {
	schedule := &trafficKeySchedule{sid: sid, keys: make(map[uint32]cipher.AEAD, 2)}
	copy(schedule.chain[:], root)
	return schedule
}

func epochMaterial(chain []byte, sid [16]byte, epoch uint32) ([]byte, []byte) {
	var epochBytes [4]byte
	binary.BigEndian.PutUint32(epochBytes[:], epoch)
	keyInfo := append([]byte("campus-link-v10 traffic epoch key\x00"), epochBytes[:]...)
	nextInfo := append([]byte("campus-link-v10 traffic epoch ratchet\x00"), epochBytes[:]...)
	return hkdfSHA256(chain, sid[:], keyInfo, 32), hkdfSHA256(chain, sid[:], nextInfo, 32)
}

func (s *trafficKeySchedule) aead(epoch uint32) (cipher.AEAD, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if aead, ok := s.keys[epoch]; ok {
		return aead, nil
	}
	if s.initialized && epoch < s.current {
		return nil, ErrKeyEpochExpired
	}
	if (!s.initialized && uint64(epoch) > maxForwardEpochJump) || (s.initialized && uint64(epoch)-uint64(s.current) > maxForwardEpochJump) {
		return nil, ErrKeyEpochTooFar
	}
	chain := s.chain
	defer clear(chain[:])
	start := uint32(0)
	if s.initialized {
		start = s.current + 1
	}
	var result cipher.AEAD
	for e := start; ; e++ {
		key, next := epochMaterial(chain[:], s.sid, e)
		derived, err := aesGCM(key)
		clear(key)
		if err != nil {
			clear(next)
			return nil, err
		}
		chain = [32]byte(next)
		clear(next)
		if e == epoch {
			result = derived
			s.current, s.chain, s.initialized = e, chain, true
			s.keys[e] = derived
			break
		}
		if e+1 == epoch {
			s.keys[e] = derived
		}
	}
	for cached := range s.keys {
		if cached < s.current && s.current-cached > 1 {
			delete(s.keys, cached)
		}
	}
	return result, nil
}

func (s *trafficKeySchedule) open(epoch uint32, nonce, ciphertext, aad []byte) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if aead, ok := s.keys[epoch]; ok {
		return aead.Open(nil, nonce, ciphertext, aad)
	}
	if s.initialized && epoch < s.current {
		return nil, ErrKeyEpochExpired
	}
	if (!s.initialized && uint64(epoch) > maxForwardEpochJump) || (s.initialized && uint64(epoch)-uint64(s.current) > maxForwardEpochJump) {
		return nil, ErrKeyEpochTooFar
	}
	chain := s.chain
	defer clear(chain[:])
	start := uint32(0)
	if s.initialized {
		start = s.current + 1
	}
	var currentAEAD, previousAEAD cipher.AEAD
	var nextChain [32]byte
	for e := start; ; e++ {
		key, next := epochMaterial(chain[:], s.sid, e)
		aead, err := aesGCM(key)
		clear(key)
		if err != nil {
			clear(next)
			return nil, err
		}
		chain = [32]byte(next)
		clear(next)
		if e == epoch {
			currentAEAD = aead
			nextChain = chain
			break
		}
		if e+1 == epoch {
			previousAEAD = aead
		}
	}
	oldPrevious := s.keys[epoch-1]
	plain, err := currentAEAD.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		clear(chain[:])
		clear(nextChain[:])
		return nil, err
	}
	// Commit the ratchet only after AEAD authentication. An unauthenticated
	// packet with a large sequence number cannot advance or desynchronize RX.
	clear(s.chain[:])
	s.chain = nextChain
	s.current = epoch
	s.initialized = true
	s.keys = map[uint32]cipher.AEAD{epoch: currentAEAD}
	if epoch > 0 {
		if previousAEAD != nil {
			s.keys[epoch-1] = previousAEAD
		} else if oldPrevious != nil {
			s.keys[epoch-1] = oldPrevious
		}
	}
	clear(chain[:])
	return plain, nil
}

func aesGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func (c *Cipher) Seal(h Header, plaintext []byte) ([]byte, error) {
	if h.SessionID != c.sid || h.Length != uint16(len(plaintext)) {
		return nil, ErrMalformed
	}
	aad, err := h.MarshalBinary()
	if err != nil {
		return nil, err
	}
	aead, err := c.tx.aead(h.KeyEpoch)
	if err != nil {
		return nil, err
	}
	return append(aad, aead.Seal(nil, nonce(c.sid, h.Sequence), plaintext, aad)...), nil
}

func (c *Cipher) Open(datagram []byte) (Frame, error) {
	if len(datagram) < HeaderSize+AuthTagSize || len(datagram) > MaxDatagram {
		return Frame{}, ErrMalformed
	}
	h, err := ParseHeader(datagram)
	if err != nil {
		return Frame{}, err
	}
	if h.SessionID != c.sid || len(datagram) != HeaderSize+int(h.Length)+AuthTagSize {
		return Frame{}, ErrMalformed
	}
	aad := datagram[:HeaderSize]
	plain, err := c.rx.open(h.KeyEpoch, nonce(c.sid, h.Sequence), datagram[HeaderSize:], aad)
	if err != nil {
		return Frame{}, err
	}
	return Frame{Header: h, Payload: plain}, nil
}

func nonce(sid [16]byte, seq uint64) []byte {
	n := make([]byte, 12)
	copy(n[:4], sid[:4])
	binary.BigEndian.PutUint64(n[4:], seq)
	return n
}

// ReplayWindow rejects duplicates and packets older than the most recent 64.
type ReplayWindow struct {
	max         uint64
	bits        uint64
	initialized bool
}

func (w *ReplayWindow) Accept(seq uint64) bool {
	if !w.initialized {
		w.max, w.bits, w.initialized = seq, 1, true
		return true
	}
	if seq > w.max {
		delta := seq - w.max
		if delta >= 64 {
			w.bits = 1
		} else {
			w.bits = w.bits<<delta | 1
		}
		w.max = seq
		return true
	}
	delta := w.max - seq
	if delta >= 64 || w.bits&(uint64(1)<<delta) != 0 {
		return false
	}
	w.bits |= uint64(1) << delta
	return true
}

func hkdfSHA256(secret, salt, info []byte, n int) []byte {
	var mac hash.Hash = hmac.New(sha256.New, salt)
	_, _ = mac.Write(secret)
	prk := mac.Sum(nil)
	out := make([]byte, 0, n)
	var prev []byte
	for i := byte(1); len(out) < n; i++ {
		mac = hmac.New(sha256.New, prk)
		_, _ = mac.Write(prev)
		_, _ = mac.Write(info)
		_, _ = mac.Write([]byte{i})
		prev = mac.Sum(nil)
		out = append(out, prev...)
	}
	return out[:n]
}

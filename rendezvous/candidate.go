package rendezvous

import (
	"crypto/sha256"
	"encoding/base32"
	"fmt"
	"net"
	"sort"
	"strings"
)

const (
	CandidateHost            = "host"
	CandidateServerReflexive = "srflx"
	CandidatePeerReflexive   = "prflx"
	CandidateRelay           = "relay"
)

// Candidate carries ICE-style attributes over CLP signaling. CLP currently
// uses one UDP component and one wildcard socket, so foundations describe the
// socket/type/base that produced each advertised address.
type Candidate struct {
	Address    string `json:"address"`
	Foundation string `json:"foundation"`
	Component  uint16 `json:"component"`
	Priority   uint32 `json:"priority"`
	Type       string `json:"type"`
	Transport  string `json:"transport"`
}

// NewCandidate creates a validated UDP candidate with the RFC 8445 priority
// structure and a stable foundation for its type and base.
func NewCandidate(address, candidateType, base string, localPreference uint16) (Candidate, error) {
	addr, err := net.ResolveUDPAddr("udp", address)
	if err != nil || addr.IP == nil || addr.Port < 1 || addr.Port > 65535 || addr.IP.IsUnspecified() || addr.IP.IsMulticast() {
		return Candidate{}, fmt.Errorf("invalid candidate address")
	}
	typePreference, validType := candidateTypePreference(candidateType)
	if !validType {
		return Candidate{}, fmt.Errorf("invalid candidate type")
	}
	if localPreference == 0 {
		localPreference = 1
	}
	if base == "" {
		base = addr.IP.String()
	}
	foundationInput := strings.Join([]string{candidateType, "udp", base}, "\x00")
	digest := sha256.Sum256([]byte(foundationInput))
	foundation := strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(digest[:10]))
	priority := (typePreference << 24) | (uint32(localPreference) << 8) | (256 - 1) // component 1
	return Candidate{Address: addr.String(), Foundation: foundation, Component: 1, Priority: priority, Type: candidateType, Transport: "udp"}, nil
}

func candidateTypePreference(candidateType string) (uint32, bool) {
	switch candidateType {
	case CandidateHost:
		return 126, true
	case CandidatePeerReflexive:
		return 110, true
	case CandidateServerReflexive:
		return 100, true
	case CandidateRelay:
		return 0, true
	default:
		return 0, false
	}
}

// ValidCandidatePriority checks whether the type, local preference, and
// component encoded in a CLP candidate's ICE priority are internally valid.
func ValidCandidatePriority(candidate Candidate) bool {
	typePreference, ok := candidateTypePreference(candidate.Type)
	if !ok {
		return false
	}
	// CLP uses only component 1. Its RFC 8445 priority therefore has the
	// candidate type preference in the top byte, a nonzero local preference,
	// and 255 in the component field.
	return candidate.Priority>>24 == typePreference && (candidate.Priority>>8)&0xffff != 0 && candidate.Priority&0xff == 255
}

// CandidatePairPriority implements the RFC 8445 pair ordering rule.
func CandidatePairPriority(local, remote uint32, controlling bool) uint64 {
	g, d := local, remote
	if !controlling {
		g, d = remote, local
	}
	low, high := g, d
	if low > high {
		low, high = high, low
	}
	tieBreaker := uint64(0)
	if g > d {
		tieBreaker = 1
	}
	return (uint64(low) << 32) + (uint64(high) << 1) + tieBreaker
}

// CandidatePairFoundation combines the two candidate foundations into the
// bounded identifier used to group checklist alternatives.
func CandidatePairFoundation(local, remote string) string {
	digest := sha256.Sum256([]byte(local + "\x00" + remote))
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(digest[:10]))
}

func candidateAddresses(candidates []Candidate) []string {
	addresses := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		addresses = append(addresses, candidate.Address)
	}
	return addresses
}

func cleanCandidateInfo(info []Candidate, addresses []string) []Candidate {
	byAddress := make(map[string]Candidate, len(info))
	for _, candidate := range info {
		parsed, err := NewCandidate(candidate.Address, candidate.Type, candidate.Foundation, 1)
		if err != nil || candidate.Transport != "udp" || candidate.Component != 1 || !ValidCandidatePriority(candidate) || len(candidate.Foundation) == 0 || len(candidate.Foundation) > 32 {
			continue
		}
		parsed.Foundation = candidate.Foundation
		parsed.Priority = candidate.Priority
		byAddress[parsed.Address] = parsed
	}
	out := make([]Candidate, 0, min(len(addresses), 16))
	seen := make(map[string]struct{}, len(addresses))
	for _, raw := range addresses {
		if len(raw) > 128 {
			continue
		}
		addr, err := net.ResolveUDPAddr("udp", raw)
		if err != nil || addr.IP == nil {
			continue
		}
		canonical := addr.String()
		if _, ok := seen[canonical]; ok {
			continue
		}
		seen[canonical] = struct{}{}
		candidate, ok := byAddress[canonical]
		if !ok {
			candidateType := CandidateHost
			preference := uint16(65535)
			if !addr.IP.IsPrivate() && !addr.IP.IsLoopback() {
				candidateType = CandidateServerReflexive
			}
			fallback, fallbackErr := NewCandidate(canonical, candidateType, canonical, preference)
			if fallbackErr != nil {
				continue
			}
			candidate = fallback
		}
		out = append(out, candidate)
		if len(out) == 16 {
			break
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Priority > out[j].Priority })
	return out
}

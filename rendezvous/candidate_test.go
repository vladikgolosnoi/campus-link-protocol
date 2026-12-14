package rendezvous

import "testing"

func TestCandidatePriorityFoundationAndLegacyFallback(t *testing.T) {
	hostA, err := NewCandidate("192.168.1.10:5000", CandidateHost, "192.168.1.10", 65535)
	if err != nil {
		t.Fatal(err)
	}
	hostB, err := NewCandidate("192.168.1.10:5001", CandidateHost, "192.168.1.10", 65535)
	if err != nil {
		t.Fatal(err)
	}
	srflx, err := NewCandidate("203.0.113.4:6000", CandidateServerReflexive, "coordinator-udp", 65535)
	if err != nil {
		t.Fatal(err)
	}
	if hostA.Foundation != hostB.Foundation || hostA.Priority != hostB.Priority || hostA.Priority <= srflx.Priority {
		t.Fatalf("unexpected candidate foundation or priority: hostA=%+v hostB=%+v srflx=%+v", hostA, hostB, srflx)
	}
	cleaned := cleanCandidateInfo([]Candidate{hostA, srflx}, []string{srflx.Address, hostA.Address, "bad", hostA.Address})
	if len(cleaned) != 2 || cleaned[0].Address != hostA.Address || cleaned[0].Foundation != hostA.Foundation || cleaned[1].Address != srflx.Address {
		t.Fatalf("cleanCandidateInfo did not preserve priorities and metadata: %+v", cleaned)
	}
	legacy := cleanCandidateInfo(nil, []string{"192.168.1.11:5000"})
	if len(legacy) != 1 || legacy[0].Type != CandidateHost || legacy[0].Foundation == "" {
		t.Fatalf("legacy address fallback = %+v", legacy)
	}
}

func TestCandidateInfoRejectsPriorityThatDisagreesWithType(t *testing.T) {
	host, err := NewCandidate("192.168.1.20:5000", CandidateHost, "192.168.1.20", 50000)
	if err != nil {
		t.Fatal(err)
	}
	tampered := host
	tampered.Priority = uint32(100)<<24 | uint32(50000)<<8 | 255 // srflx preference on a host candidate
	cleaned := cleanCandidateInfo([]Candidate{tampered}, []string{host.Address})
	if len(cleaned) != 1 {
		t.Fatalf("legacy fallback candidate missing: %+v", cleaned)
	}
	if cleaned[0].Foundation == host.Foundation || cleaned[0].Priority == tampered.Priority {
		t.Fatalf("invalid metadata was retained instead of rebuilding a safe fallback: %+v", cleaned[0])
	}
	if !ValidCandidatePriority(host) {
		t.Fatalf("valid host candidate priority rejected: %#x", host.Priority)
	}
}

func TestCandidatePairPriorityUsesControllingPerspective(t *testing.T) {
	local, remote := uint32(0x6effffff), uint32(0x64ffffff)
	controlling := CandidatePairPriority(local, remote, true)
	controlled := CandidatePairPriority(local, remote, false)
	if controlling == controlled || controlling <= controlled {
		t.Fatalf("pair priority did not account for controlling role: controlling=%x controlled=%x", controlling, controlled)
	}
	if got := CandidatePairFoundation("local-a", "remote-b"); got == "" || len(got) > 32 || got == CandidatePairFoundation("local-b", "remote-b") {
		t.Fatalf("pair foundations are not stable and pair-specific: %q", got)
	}
}

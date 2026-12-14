package main

import (
	"net"
	"testing"
	"time"

	"campus-protocol/rendezvous"
)

func TestPeerCandidateSetReplaceAndDeduplicate(t *testing.T) {
	set := newPeerCandidateSet([]string{"127.0.0.1:9000", "invalid", "127.0.0.1:9000", "[::1]:9001"})
	if got := set.addresses(); len(got) != 2 {
		t.Fatalf("addresses() returned %v, want two unique valid candidates", got)
	}
	if !set.contains("127.0.0.1:9000") || !set.contains("[::1]:9001") || set.contains("127.0.0.1:9002") {
		t.Fatal("candidate allowlist does not match normalized candidate addresses")
	}
	set.replace([]string{"192.0.2.10:5000"})
	if set.contains("127.0.0.1:9000") || !set.contains("192.0.2.10:5000") {
		t.Fatal("replace() retained a stale candidate or lost the new candidate")
	}
}

func TestChecklistFreezesAlternativesByFoundationAndUnfreezesAfterSuccess(t *testing.T) {
	first, err := rendezvous.NewCandidate("8.8.8.8:9000", rendezvous.CandidateHost, "host-base-a", 65535)
	if err != nil {
		t.Fatal(err)
	}
	alternate, err := rendezvous.NewCandidate("8.8.8.8:9001", rendezvous.CandidateHost, "host-base-a", 65534)
	if err != nil {
		t.Fatal(err)
	}
	otherFoundation, err := rendezvous.NewCandidate("1.1.1.1:9000", rendezvous.CandidateHost, "host-base-b", 65533)
	if err != nil {
		t.Fatal(err)
	}
	set := newPeerCandidateSetWithInfo([]string{first.Address, alternate.Address, otherFoundation.Address}, []rendezvous.Candidate{first, alternate, otherFoundation}, nil, 0)
	set.mu.RLock()
	firstState := set.pairs[first.Address].state
	alternateState := set.pairs[alternate.Address].state
	otherState := set.pairs[otherFoundation.Address].state
	set.mu.RUnlock()
	if firstState != candidateWaiting || alternateState != candidateFrozen || otherState != candidateWaiting {
		t.Fatalf("initial foundation states = first:%d alternate:%d other:%d", firstState, alternateState, otherState)
	}
	var token [8]byte
	token[0] = 3
	now := time.Now()
	if !set.startCheck(first.Address, token, now) || !set.confirmCheck(first.Address, token[:], now.Add(time.Millisecond)) {
		t.Fatal("could not establish first pair")
	}
	set.mu.RLock()
	alternateState = set.pairs[alternate.Address].state
	set.mu.RUnlock()
	if alternateState != candidateWaiting {
		t.Fatalf("same-foundation alternate state = %d, want Waiting", alternateState)
	}
}

func TestCandidatePairsUseRouteLocalPriorityAndRoleAwarePairPriority(t *testing.T) {
	local, err := rendezvous.NewCandidate("10.10.0.2:4000", rendezvous.CandidateHost, "local-base", 60000)
	if err != nil {
		t.Fatal(err)
	}
	remote, err := rendezvous.NewCandidate("192.0.2.10:5000", rendezvous.CandidateHost, "remote-base", 50000)
	if err != nil {
		t.Fatal(err)
	}
	set := newPeerCandidateSetWithInfo([]string{remote.Address}, []rendezvous.Candidate{remote}, []rendezvous.Candidate{local}, 4000)
	set.setRole(true)
	pair := set.pairs[remote.Address]
	wantControlling := rendezvous.CandidatePairPriority(pair.localPriority, remote.Priority, true)
	if pair.localPriority == 0 || pair.localAddress == "" || pair.priority != wantControlling || pair.foundation == remote.Foundation {
		t.Fatalf("candidate pair did not use a local route and combined foundation: %+v", pair)
	}
	set.setRole(false)
	wantControlled := rendezvous.CandidatePairPriority(pair.localPriority, remote.Priority, false)
	if pair.priority != wantControlled || pair.priority == wantControlling {
		t.Fatalf("role change did not recompute pair priority: got %x want %x", pair.priority, wantControlled)
	}
}

func TestChecklistRetriesFailedRemoteCandidateOnAlternateLocalInterface(t *testing.T) {
	localA, err := rendezvous.NewCandidate("10.10.0.2:4000", rendezvous.CandidateHost, "local-a", 60000)
	if err != nil {
		t.Fatal(err)
	}
	localB, err := rendezvous.NewCandidate("10.20.0.2:4000", rendezvous.CandidateHost, "local-b", 59000)
	if err != nil {
		t.Fatal(err)
	}
	remote, err := rendezvous.NewCandidate("192.0.2.10:5000", rendezvous.CandidateHost, "remote-a", 50000)
	if err != nil {
		t.Fatal(err)
	}
	set := newPeerCandidateSetWithInfo([]string{remote.Address}, []rendezvous.Candidate{remote}, []rendezvous.Candidate{localA, localB}, 4000)
	set.mu.Lock()
	pair := set.pairs[remote.Address]
	firstLocal := pair.localAddress
	if len(pair.localAlternates) == 0 {
		set.mu.Unlock()
		t.Fatal("candidate pair did not retain an alternate local interface")
	}
	pair.state, pair.attempts, pair.lastCheck = candidateInProgress, 7, time.Now().Add(-time.Minute)
	set.mu.Unlock()
	due := set.dueChecks(time.Now())
	if len(due) != 1 || due[0] != remote.Address {
		t.Fatalf("fallback candidate checks = %v", due)
	}
	set.mu.RLock()
	pair = set.pairs[remote.Address]
	gotLocal, gotPriority, gotFoundation := pair.localAddress, pair.localPriority, pair.foundation
	set.mu.RUnlock()
	if gotLocal == firstLocal || gotPriority == 0 || gotFoundation == "" {
		t.Fatalf("fallback did not activate an alternate pair: first=%q got=%+v", firstLocal, pair)
	}
}

func TestFullChecklistCreatesIndependentLocalRemotePairStates(t *testing.T) {
	localA, err := rendezvous.NewCandidate("10.10.0.2:4000", rendezvous.CandidateHost, "local-a", 60000)
	if err != nil {
		t.Fatal(err)
	}
	localB, err := rendezvous.NewCandidate("10.20.0.2:4000", rendezvous.CandidateHost, "local-b", 59000)
	if err != nil {
		t.Fatal(err)
	}
	remoteA, err := rendezvous.NewCandidate("192.0.2.10:5000", rendezvous.CandidateHost, "remote-a", 50000)
	if err != nil {
		t.Fatal(err)
	}
	remoteB, err := rendezvous.NewCandidate("198.51.100.10:5000", rendezvous.CandidateHost, "remote-b", 49000)
	if err != nil {
		t.Fatal(err)
	}
	set := newPeerCandidateSetWithInfo(
		[]string{remoteA.Address, remoteB.Address},
		[]rendezvous.Candidate{remoteA, remoteB},
		[]rendezvous.Candidate{localA, localB},
		4000,
	)
	if len(set.checkList) != 4 {
		t.Fatalf("candidate checklist has %d pairs, want 2x2 Cartesian product", len(set.checkList))
	}
	var first candidatePairRef
	for _, ref := range set.checkList {
		if ref.RemoteAddress == remoteA.Address {
			first = ref
			break
		}
	}
	if first.RemoteAddress == "" {
		t.Fatal("checklist has no pair for first remote candidate")
	}
	otherLocal := localA.Address
	if first.LocalCandidateAddress == localA.Address {
		otherLocal = localB.Address
	}
	other := candidatePairRef{RemoteAddress: remoteA.Address, LocalCandidateAddress: otherLocal}
	set.mu.RLock()
	firstPair, otherPair := set.checkPairs[candidatePairKey(first)], set.checkPairs[candidatePairKey(other)]
	set.mu.RUnlock()
	if firstPair == nil || otherPair == nil || firstPair == otherPair {
		t.Fatal("the same remote candidate does not have independent local-pair state")
	}
	if !set.beginPairCheck(first, time.Now()) || !set.markPairSucceeded(first, time.Now()) {
		t.Fatal("could not establish a checklist pair")
	}
	set.mu.RLock()
	firstState, otherState := firstPair.state, otherPair.state
	set.mu.RUnlock()
	if firstState != candidateSucceeded || otherState == candidateSucceeded {
		t.Fatalf("pair states changed together: selected=%d alternate=%d", firstState, otherState)
	}
	set.setRole(true)
	if !set.nominatePair(first) || !set.shouldNominatePair(first) || set.shouldNominatePair(other) {
		t.Fatal("nomination did not remain bound to the exact succeeded local/remote pair")
	}
	if !set.confirmPairNomination(first) || set.shouldNominatePair(first) {
		t.Fatal("authenticated nomination reply did not confirm the selected pair")
	}
}

func TestNominatedPairConsentExpiryAndRecovery(t *testing.T) {
	now := time.Now()
	set := newPeerCandidateSet([]string{"127.0.0.1:9000"})
	set.setRole(true)
	ref := set.checkList[0]
	if !set.beginPairCheck(ref, now) || !set.markPairSucceeded(ref, now) {
		t.Fatal("could not establish candidate pair")
	}
	if !set.nominatePair(ref) || !set.confirmPairNomination(ref) || !set.isNominatedPair(ref) {
		t.Fatal("could not confirm the nominated pair")
	}
	for attempt := 1; attempt <= maxCandidateChecks; attempt++ {
		dueAt := now.Add(time.Duration(attempt) * 2 * time.Second)
		due := set.duePairChecks(dueAt)
		if len(due) != 1 || candidatePairKey(due[0]) != candidatePairKey(ref) {
			t.Fatalf("consent refresh %d candidates = %v", attempt, due)
		}
		if !set.beginPairCheck(ref, dueAt) {
			t.Fatalf("could not send consent refresh %d", attempt)
		}
	}
	expiredAt := now.Add(time.Duration(maxCandidateChecks+1) * 2 * time.Second)
	if due := set.duePairChecks(expiredAt); len(due) != 0 {
		t.Fatalf("expired pair still has due checks: %v", due)
	}
	set.mu.RLock()
	expiredState := set.checkPairs[candidatePairKey(ref)].state
	set.mu.RUnlock()
	if expiredState != candidateFailed || !set.isNominatedPair(ref) {
		t.Fatalf("consent expiry state=%d nominated=%v", expiredState, set.isNominatedPair(ref))
	}
	retryAt := expiredAt.Add(5 * time.Second)
	due := set.duePairChecks(retryAt)
	if len(due) != 1 || candidatePairKey(due[0]) != candidatePairKey(ref) {
		t.Fatalf("expired nominated pair did not become retryable: %v", due)
	}
	if !set.beginPairCheck(ref, retryAt) || !set.markPairSucceeded(ref, retryAt.Add(time.Millisecond)) {
		t.Fatal("recovered pair did not become valid again")
	}
	if best, ok := set.bestSucceededPair(retryAt.Add(2 * time.Millisecond)); !ok || candidatePairKey(best) != candidatePairKey(ref) {
		t.Fatalf("recovered nominated pair was not usable: %v %v", best, ok)
	}
}

func TestICEPairRejectsResponseFromPreviousRetryGeneration(t *testing.T) {
	now := time.Now()
	set := newPeerCandidateSet([]string{"127.0.0.1:9000"})
	ref := set.checkList[0]
	if !set.beginPairCheck(ref, now) {
		t.Fatal("could not start first ICE check cycle")
	}
	oldGeneration, active := set.pairResponseGeneration(ref)
	if !active {
		t.Fatal("first ICE check cycle was not active")
	}
	set.mu.Lock()
	pair := set.checkPairs[candidatePairKey(ref)]
	pair.state, pair.lastCheck = candidateFailed, now
	set.mu.Unlock()
	if _, active := set.pairResponseGeneration(ref); active {
		t.Fatal("accepted an ICE response while the pair had failed")
	}
	if due := set.duePairChecks(now.Add(5 * time.Second)); len(due) != 1 {
		t.Fatalf("failed pair did not enter its retry cycle: %v", due)
	}
	if !set.beginPairCheck(ref, now.Add(5*time.Second)) {
		t.Fatal("could not start second ICE check cycle")
	}
	newGeneration, active := set.pairResponseGeneration(ref)
	if !active || newGeneration == oldGeneration {
		t.Fatalf("retry generation active=%v value=%d, old=%d", active, newGeneration, oldGeneration)
	}
}

func TestTriggeredCheckPreservesInFlightICETransaction(t *testing.T) {
	now := time.Now()
	set := newPeerCandidateSet([]string{"127.0.0.1:9000"})
	ref := set.checkList[0]
	if !set.beginPairCheck(ref, now) {
		t.Fatal("could not start connectivity check")
	}
	oldGeneration, active := set.pairResponseGeneration(ref)
	if !active {
		t.Fatal("initial transaction is not active")
	}

	set.triggerPairCheck(ref, now.Add(time.Millisecond))
	if generation, active := set.pairResponseGeneration(ref); !active || generation != oldGeneration {
		t.Fatalf("triggered check invalidated in-flight response: active=%v generation=%d want=%d", active, generation, oldGeneration)
	}
	set.mu.RLock()
	pair := set.checkPairs[candidatePairKey(ref)]
	state, attempts, lastCheck := pair.state, pair.attempts, pair.lastCheck
	set.mu.RUnlock()
	if state != candidateInProgress || attempts != 1 || !lastCheck.Equal(now) {
		t.Fatalf("triggered check reset active pair: state=%d attempts=%d lastCheck=%v", state, attempts, lastCheck)
	}

	due := set.duePairChecks(now.Add(2 * time.Millisecond))
	if len(due) != 1 || candidatePairKey(due[0]) != candidatePairKey(ref) {
		t.Fatalf("triggered check was not scheduled: %v", due)
	}
	if !set.beginPairCheck(ref, now.Add(2*time.Millisecond)) {
		t.Fatal("could not start queued triggered check")
	}
	if generation, active := set.pairResponseGeneration(ref); !active || generation != oldGeneration {
		t.Fatalf("triggered send invalidated first in-flight response: active=%v generation=%d want=%d", active, generation, oldGeneration)
	}
}

func TestLocalCandidateRouteUsesLoopbackForLoopbackPeer(t *testing.T) {
	advertised, err := rendezvous.NewCandidate("10.10.0.2:4000", rendezvous.CandidateHost, "local-base", 60000)
	if err != nil {
		t.Fatal(err)
	}
	remote, err := net.ResolveUDPAddr("udp", "127.0.0.1:5000")
	if err != nil {
		t.Fatal(err)
	}
	set := &peerCandidateSet{localCandidates: []rendezvous.Candidate{advertised}, localPort: 4000}
	local := set.localCandidateFor(remote)
	addr, err := net.ResolveUDPAddr("udp", local.Address)
	if err != nil || addr == nil || !addr.IP.IsLoopback() || addr.Port != 4000 {
		t.Fatalf("loopback route candidate = %+v, err=%v", local, err)
	}
}

func TestTriggeredCheckGetsPacingPriorityAndIgnoresSucceededPairs(t *testing.T) {
	now := time.Now()
	set := newPeerCandidateSet([]string{"8.8.8.8:9000", "127.0.0.1:9001"})
	set.triggerCheck("8.8.8.8:9000", now)
	due := set.dueChecks(now)
	if len(due) != 2 || due[0] != "8.8.8.8:9000" {
		t.Fatalf("triggered check was not placed first: %v", due)
	}
	var token [8]byte
	token[0] = 1
	if !set.startCheck(due[0], token, now) {
		t.Fatal("could not start triggered check")
	}
	if !set.confirmCheck(due[0], token[:], now) {
		t.Fatal("triggered check did not confirm")
	}
	due = set.dueChecks(now.Add(time.Millisecond))
	if len(due) != 1 || due[0] != "127.0.0.1:9001" {
		t.Fatalf("remaining paced checks = %v", due)
	}
	if !set.startCheck(due[0], token, now) || !set.confirmCheck(due[0], token[:], now) {
		t.Fatal("could not confirm normal check")
	}
	set.triggerCheck(due[0], now.Add(time.Second))
	if checks := set.dueChecks(now.Add(time.Second)); len(checks) != 0 {
		t.Fatalf("succeeded pair was unnecessarily retriggered: %v", checks)
	}
}

func TestSuccessfulOrdinaryCheckRemovesQueuedTrigger(t *testing.T) {
	now := time.Now()
	set := newPeerCandidateSet([]string{"8.8.8.8:9000", "127.0.0.1:9001"})
	address := "8.8.8.8:9000"
	set.triggerCheck(address, now)
	if !set.markSucceeded(address, now) {
		t.Fatal("could not mark candidate pair succeeded")
	}
	due := set.dueChecks(now.Add(time.Millisecond))
	if len(due) != 1 || due[0] != "127.0.0.1:9001" {
		t.Fatalf("stale trigger was not removed: %v", due)
	}
}

func TestUSECandidateWaitsForTriggeredCheckSuccess(t *testing.T) {
	now := time.Now()
	set := newPeerCandidateSet([]string{"8.8.8.8:9000"})
	set.setRole(false)
	if set.acceptNomination("8.8.8.8:9000", now) {
		t.Fatal("accepted nomination before a successful connectivity check")
	}
	if due := set.dueChecks(now); len(due) != 1 || due[0] != "8.8.8.8:9000" {
		t.Fatalf("nominated pair was not triggered: %v", due)
	}
	var token [8]byte
	token[0] = 2
	if !set.startCheck("8.8.8.8:9000", token, now) || !set.confirmCheck("8.8.8.8:9000", token[:], now) {
		t.Fatal("triggered check did not succeed")
	}
	if !set.completeTriggeredNomination("8.8.8.8:9000", now.Add(time.Millisecond)) {
		t.Fatal("did not accept nomination after check success")
	}
	if set.completeTriggeredNomination("8.8.8.8:9000", now.Add(2*time.Millisecond)) {
		t.Fatal("completed a triggered nomination more than once")
	}
}

func TestControllingNominationRequiresMatchingCandidateResponse(t *testing.T) {
	address := "192.0.2.10:5000"
	set := newPeerCandidateSet([]string{address})
	set.setRole(true)
	if !set.markSucceeded(address, time.Now()) || !set.nominate(address) {
		t.Fatal("could not nominate a succeeded candidate")
	}
	if set.confirmNomination("192.0.2.11:5000") {
		t.Fatal("confirmed nomination for a different candidate")
	}
	if !set.confirmNomination(address) || set.shouldNominate(address) {
		t.Fatal("matching response did not confirm and stop nomination retries")
	}
}

func TestCandidateChecklistConfirmsCurrentNonceAndSelectsPriority(t *testing.T) {
	now := time.Now()
	set := newPeerCandidateSet([]string{"8.8.8.8:9000", "127.0.0.1:9001"})
	addresses := set.addresses()
	if len(addresses) != 2 || addresses[0] != "127.0.0.1:9001" {
		t.Fatalf("candidate priority order = %v", addresses)
	}
	var tokenA, tokenB [8]byte
	tokenA[0], tokenB[0] = 1, 2
	if !set.startCheck("8.8.8.8:9000", tokenA, now) || !set.startCheck("127.0.0.1:9001", tokenB, now) {
		t.Fatal("could not start checks for known candidate pairs")
	}
	if set.confirmCheck("127.0.0.1:9001", tokenA[:], now.Add(time.Millisecond)) {
		t.Fatal("accepted a response with the wrong transaction token")
	}
	if !set.confirmCheck("8.8.8.8:9000", tokenA[:], now.Add(2*time.Millisecond)) || !set.confirmCheck("127.0.0.1:9001", tokenB[:], now.Add(3*time.Millisecond)) {
		t.Fatal("valid connectivity response was not accepted")
	}
	if best, ok := set.bestSucceeded(now.Add(4 * time.Millisecond)); !ok || best != "127.0.0.1:9001" {
		t.Fatalf("best succeeded candidate = %q, %v", best, ok)
	}
}

func TestCandidateChecklistAcceptsDelayedResponseFromEarlierRetry(t *testing.T) {
	now := time.Now()
	set := newPeerCandidateSet([]string{"8.8.8.8:9000"})
	var first, retry, stale [8]byte
	first[0], retry[0], stale[0] = 1, 2, 3
	address := "8.8.8.8:9000"
	if !set.startCheck(address, first, now) {
		t.Fatal("could not start initial candidate check")
	}
	if due := set.dueChecks(now.Add(901 * time.Millisecond)); len(due) != 1 || due[0] != address {
		t.Fatalf("candidate retry = %v, want %s", due, address)
	}
	if !set.startCheck(address, retry, now.Add(901*time.Millisecond)) {
		t.Fatal("could not start candidate retry")
	}
	if !set.confirmCheck(address, first[:], now.Add(950*time.Millisecond)) {
		t.Fatal("valid response to the first attempt was rejected after a retry")
	}
	if set.confirmCheck(address, retry[:], now.Add(time.Second)) {
		t.Fatal("accepted a second response after the candidate pair was already confirmed")
	}
	if !set.startCheck(address, stale, now.Add(3*time.Second)) {
		t.Fatal("could not start consent refresh")
	}
	if set.confirmCheck(address, first[:], now.Add(3*time.Second)) {
		t.Fatal("accepted a stale token from the previous check series")
	}
	if !set.confirmCheck(address, stale[:], now.Add(3*time.Second)) {
		t.Fatal("did not accept the current consent-check token")
	}
}

func TestICECheckPacingAndExponentialRTO(t *testing.T) {
	if got := candidateCheckRTO(1); got != 500*time.Millisecond {
		t.Fatalf("initial RTO = %s, want 500ms", got)
	}
	if got := candidateCheckRTO(2); got != time.Second {
		t.Fatalf("second RTO = %s, want 1s", got)
	}
	if got := candidateCheckRTO(7); got != 32*time.Second {
		t.Fatalf("seventh RTO = %s, want 32s", got)
	}
	if got := candidateCheckRTOFor(1, 16); got != 800*time.Millisecond {
		t.Fatalf("initial RTO for 16 active pairs = %s, want 800ms", got)
	}
	if got := candidateCheckRTOFor(2, 16); got != 1600*time.Millisecond {
		t.Fatalf("retry RTO for 16 active pairs = %s, want 1.6s", got)
	}

	now := time.Now()
	address := "8.8.8.8:9000"
	set := newPeerCandidateSet([]string{address})
	if got := set.dueChecks(now); len(got) != 1 || got[0] != address {
		t.Fatalf("initial due checks = %v", got)
	}
	if !set.beginICECheck(address, now) {
		t.Fatal("could not begin first ICE check")
	}
	if got := set.dueChecks(now.Add(499 * time.Millisecond)); len(got) != 0 {
		t.Fatalf("check retransmitted before RTO: %v", got)
	}
	if got := set.dueChecks(now.Add(500 * time.Millisecond)); len(got) != 1 || got[0] != address {
		t.Fatalf("check not due at RTO: %v", got)
	}
	if !set.beginICECheck(address, now.Add(500*time.Millisecond)) {
		t.Fatal("could not begin retransmission")
	}
	if got := set.dueChecks(now.Add(1499 * time.Millisecond)); len(got) != 0 {
		t.Fatalf("second retransmission was early: %v", got)
	}
	if got := set.dueChecks(now.Add(1500 * time.Millisecond)); len(got) != 1 || got[0] != address {
		t.Fatalf("second retransmission not due: %v", got)
	}
}

func TestControllingRoleNominatesOnlySucceededPairs(t *testing.T) {
	now := time.Now()
	controller := newPeerCandidateSet([]string{"8.8.8.8:9000", "127.0.0.1:9001"})
	controller.setRole(true)
	var token [8]byte
	token[0] = 9
	selected := "8.8.8.8:9000"
	if controller.nominate(selected) || controller.shouldNominate(selected) {
		t.Fatal("nominated a candidate before its connectivity check succeeded")
	}
	if !controller.startCheck(selected, token, now) || !controller.confirmCheck(selected, token[:], now) {
		t.Fatal("could not establish candidate pair")
	}
	if !controller.nominate(selected) || !controller.shouldNominate(selected) || controller.nominate(selected) {
		t.Fatal("controlling peer did not retain the selected nomination")
	}
	if controller.nominate("192.0.2.1:7000") {
		t.Fatal("nominated an unknown candidate")
	}
	controller.setRole(false)
	if controller.shouldNominate(selected) || controller.nominate(selected) {
		t.Fatal("controlled role retained authority to nominate")
	}
	if !controller.acceptNomination(selected, now.Add(time.Second)) {
		t.Fatal("controlled peer did not accept an authenticated nomination for a known candidate")
	}
	if controller.acceptNomination("192.0.2.1:7000", now.Add(2*time.Second)) {
		t.Fatal("accepted a nomination for an unknown candidate")
	}
}

func TestCandidateConsentRefreshAndExpiry(t *testing.T) {
	now := time.Now()
	set := newPeerCandidateSet([]string{"8.8.8.8:9000"})
	var token [8]byte
	token[0] = 9
	if !set.startCheck("8.8.8.8:9000", token, now) || !set.confirmCheck("8.8.8.8:9000", token[:], now.Add(50*time.Millisecond)) {
		t.Fatal("could not establish candidate pair")
	}
	if got := set.dueChecks(now.Add(1900 * time.Millisecond)); len(got) != 0 {
		t.Fatalf("consent refreshed too early: %v", got)
	}
	if got := set.dueChecks(now.Add(2100 * time.Millisecond)); len(got) != 1 || got[0] != "8.8.8.8:9000" {
		t.Fatalf("consent refresh candidates = %v", got)
	}
	if best, ok := set.bestSucceeded(now.Add(5 * time.Second)); !ok || best != "8.8.8.8:9000" {
		t.Fatalf("recent consent = %q, %v", best, ok)
	}
	if _, ok := set.bestSucceeded(now.Add(7 * time.Second)); ok {
		t.Fatal("stale candidate consent was retained")
	}
}

func TestChecklistFallsBackToRecentlyConfirmedLowerPriorityPair(t *testing.T) {
	now := time.Now()
	set := newPeerCandidateSet([]string{"8.8.8.8:9000", "127.0.0.1:9001"})
	var publicToken, hostToken [8]byte
	publicToken[0], hostToken[0] = 1, 2
	if !set.startCheck("8.8.8.8:9000", publicToken, now) || !set.confirmCheck("8.8.8.8:9000", publicToken[:], now) {
		t.Fatal("could not confirm public candidate")
	}
	if !set.startCheck("127.0.0.1:9001", hostToken, now.Add(7*time.Second)) || !set.confirmCheck("127.0.0.1:9001", hostToken[:], now.Add(7*time.Second)) {
		t.Fatal("could not confirm fallback host candidate")
	}
	if best, ok := set.bestSucceeded(now.Add(7 * time.Second)); !ok || best != "127.0.0.1:9001" {
		t.Fatalf("fallback candidate = %q, %v", best, ok)
	}
}

func TestAuthenticatedPeerReflexiveCandidateIsBoundedAndChecked(t *testing.T) {
	set := newPeerCandidateSet([]string{"8.8.8.8:9000", "127.0.0.1:9001"})
	learned, err := net.ResolveUDPAddr("udp", "1.2.3.4:54321")
	if err != nil {
		t.Fatal(err)
	}
	if !set.addPeerReflexive(learned) || !set.contains(learned.String()) {
		t.Fatal("authenticated peer-reflexive candidate was not added")
	}
	if set.addPeerReflexive(learned) {
		t.Fatal("duplicate peer-reflexive candidate was added")
	}
	addresses := set.addresses()
	if len(addresses) != 3 || addresses[0] != "127.0.0.1:9001" || addresses[1] != learned.String() {
		t.Fatalf("peer-reflexive priority/order = %v", addresses)
	}
	now := time.Now()
	var token [8]byte
	token[0] = 77
	if !set.startCheck(learned.String(), token, now) || set.confirmCheck(learned.String(), []byte("wrong!!!"), now) {
		t.Fatal("peer-reflexive candidate was not checked with its current token")
	}
	if !set.confirmCheck(learned.String(), token[:], now.Add(time.Millisecond)) {
		t.Fatal("valid peer-reflexive connectivity response was rejected")
	}
	if best, ok := set.bestSucceeded(now.Add(2 * time.Millisecond)); !ok || best != learned.String() {
		t.Fatalf("selected peer-reflexive candidate = %q, %v", best, ok)
	}
}

func TestPeerReflexiveCandidateRejectsInvalidAndEnforcesLimit(t *testing.T) {
	set := newPeerCandidateSet(nil)
	if set.addPeerReflexive(nil) || set.addPeerReflexive(&net.UDPAddr{IP: net.IPv4zero, Port: 1000}) || set.addPeerReflexive(&net.UDPAddr{IP: net.IPv4(224, 0, 0, 1), Port: 1000}) {
		t.Fatal("invalid peer-reflexive candidate was accepted")
	}
	for i := 1; i <= maxPeerCandidates; i++ {
		addr := &net.UDPAddr{IP: net.IPv4(10, byte(i>>8), byte(i), 1), Port: 1000 + i}
		if !set.addPeerReflexive(addr) {
			t.Fatalf("candidate %d was unexpectedly rejected", i)
		}
	}
	if set.addPeerReflexive(&net.UDPAddr{IP: net.IPv4(10, 0, 0, 100), Port: 9000}) || len(set.addresses()) != maxPeerCandidates {
		t.Fatal("peer-reflexive candidate limit was not enforced")
	}
}

func TestPeerReflexiveCandidateUsesAuthenticatedICEPriority(t *testing.T) {
	set := newPeerCandidateSet(nil)
	addr, err := net.ResolveUDPAddr("udp", "203.0.113.12:54321")
	if err != nil {
		t.Fatal(err)
	}
	const remotePriority = uint32(0x6effff00)
	if set.addPeerReflexiveWithPriority(addr, 0) {
		t.Fatal("accepted a peer-reflexive candidate with zero ICE PRIORITY")
	}
	if !set.addPeerReflexiveWithPriority(addr, remotePriority) {
		t.Fatal("did not add a candidate with authenticated ICE PRIORITY")
	}
	pair := set.pairs[addr.String()]
	if pair.remotePriority != remotePriority || pair.priority != rendezvous.CandidatePairPriority(pair.localPriority, remotePriority, false) {
		t.Fatalf("peer-reflexive pair ignored ICE PRIORITY: %+v", pair)
	}
}

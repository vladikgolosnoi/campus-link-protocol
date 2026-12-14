package main

import (
	"bytes"
	"fmt"
	"net"
	"sort"
	"sync"
	"time"

	"campus-protocol/rendezvous"
)

// peerCandidateSet safely publishes coordinator updates to the connectivity
// check loop and packet reader without sharing a mutable slice or map.
type peerCandidateSet struct {
	mu                  sync.RWMutex
	list                []string
	triggered           []string
	allowed             map[string]struct{}
	pairs               map[string]*candidatePair
	checkList           []candidatePairRef
	checkPairs          map[string]*candidatePair
	checkTriggered      []candidatePairRef
	checkNominated      candidatePairRef
	checkNominationSet  bool
	checkNominationOkay bool
	localCandidates     []rendezvous.Candidate
	localPort           int
	controlling         bool
	nominated           string
	nominationConfirmed bool
}

// candidatePairRef identifies one exact local/remote candidate combination.
type candidatePairRef struct {
	RemoteAddress         string
	LocalCandidateAddress string
}

func candidatePairKey(ref candidatePairRef) string {
	return ref.RemoteAddress + "\x00" + ref.LocalCandidateAddress
}

func (s *peerCandidateSet) pairRef(remoteAddress, localCandidateAddress string) (candidatePairRef, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ref := candidatePairRef{RemoteAddress: remoteAddress, LocalCandidateAddress: localCandidateAddress}
	key := candidatePairKey(ref)
	if s.checkPairs[key] == nil {
		return candidatePairRef{}, false
	}
	for _, candidatePair := range s.checkList {
		if candidatePairKey(candidatePair) == key {
			return candidatePair, true
		}
	}
	return ref, true
}

type candidatePairState uint8

const (
	candidateFrozen candidatePairState = iota
	candidateWaiting
	candidateInProgress
	candidateSucceeded
	candidateFailed
)

const (
	maxPeerCandidates     = 32
	maxSignaledCandidates = 16
	maxCandidatePairs     = maxPeerCandidates * maxSignaledCandidates
	maxCandidateChecks    = 7
	iceInitialRTO         = 500 * time.Millisecond
	iceTa                 = 50 * time.Millisecond
)

type candidatePair struct {
	address           string
	localAddress      string
	localAlternates   []rendezvous.Candidate
	foundation        string
	remoteFoundation  string
	priority          uint64
	localPriority     uint32
	remotePriority    uint32
	state             candidatePairState
	checkGeneration   uint64
	attempts          uint8
	lastCheck         time.Time
	lastSuccess       time.Time
	tokens            [maxCandidateChecks][8]byte
	tokenCount        uint8
	nominationPending bool
}

func newPeerCandidateSet(candidates []string) *peerCandidateSet {
	s := &peerCandidateSet{}
	s.replace(candidates)
	return s
}

func newPeerCandidateSetWithInfo(candidates []string, info, localInfo []rendezvous.Candidate, localPort int) *peerCandidateSet {
	s := &peerCandidateSet{localCandidates: append([]rendezvous.Candidate(nil), localInfo...), localPort: localPort}
	s.replaceWithInfo(candidates, info)
	return s
}

func (s *peerCandidateSet) replace(candidates []string) {
	s.replaceWithInfo(candidates, nil)
}

func (s *peerCandidateSet) replaceWithInfo(candidates []string, info []rendezvous.Candidate) {
	s.mu.RLock()
	controlling := s.controlling
	s.mu.RUnlock()
	list := make([]string, 0, min(len(candidates), maxSignaledCandidates))
	allowed := make(map[string]struct{}, min(len(candidates), maxSignaledCandidates))
	pairs := make(map[string]*candidatePair, min(len(candidates), maxSignaledCandidates))
	checkPairs := make(map[string]*candidatePair)
	checkList := make([]candidatePairRef, 0, min(len(candidates)*max(1, len(s.localCandidates)), maxCandidatePairs))
	infoByAddress := make(map[string]rendezvous.Candidate, len(info))
	for _, candidate := range info {
		addr, err := net.ResolveUDPAddr("udp", candidate.Address)
		if err != nil || candidate.Component != 1 || candidate.Transport != "udp" || !rendezvous.ValidCandidatePriority(candidate) || candidate.Foundation == "" {
			continue
		}
		infoByAddress[addr.String()] = candidate
	}
	for _, candidate := range candidates {
		if len(list) == maxSignaledCandidates {
			break
		}
		if len(candidate) > 128 {
			continue
		}
		addr, err := net.ResolveUDPAddr("udp", candidate)
		if err != nil {
			continue
		}
		canonical := addr.String()
		if _, duplicate := allowed[canonical]; duplicate {
			continue
		}
		allowed[canonical] = struct{}{}
		list = append(list, canonical)
		metadata, ok := infoByAddress[canonical]
		if !ok {
			candidateType := rendezvous.CandidateHost
			if !addr.IP.IsPrivate() && !addr.IP.IsLoopback() {
				candidateType = rendezvous.CandidateServerReflexive
			}
			metadata, _ = rendezvous.NewCandidate(canonical, candidateType, canonical, 65535)
		}
		local := s.localCandidateFor(addr)
		pair := &candidatePair{
			address: canonical, localAddress: local.Address, remoteFoundation: metadata.Foundation, foundation: rendezvous.CandidatePairFoundation(local.Foundation, metadata.Foundation),
			localPriority: local.Priority, remotePriority: metadata.Priority, state: candidateFrozen,
		}
		for _, alternate := range s.localCandidatesFor(addr) {
			if alternate.Address != pair.localAddress {
				pair.localAlternates = append(pair.localAlternates, alternate)
			}
		}
		pair.priority = rendezvous.CandidatePairPriority(pair.localPriority, pair.remotePriority, controlling)
		pairs[canonical] = pair
		locals := s.localCandidatesFor(addr)
		if len(locals) == 0 {
			locals = []rendezvous.Candidate{local}
		}
		for _, localCandidate := range locals {
			if len(checkList) == maxCandidatePairs {
				break
			}
			ref := candidatePairRef{RemoteAddress: canonical, LocalCandidateAddress: localCandidate.Address}
			localFoundation := localCandidate.Foundation
			if localFoundation == "" {
				localFoundation = "clp-local-default"
			}
			cp := &candidatePair{
				address: canonical, localAddress: localCandidate.Address,
				foundation:       rendezvous.CandidatePairFoundation(localFoundation, metadata.Foundation),
				remoteFoundation: metadata.Foundation, localPriority: localCandidate.Priority,
				remotePriority: metadata.Priority, state: candidateFrozen,
			}
			cp.priority = rendezvous.CandidatePairPriority(cp.localPriority, cp.remotePriority, controlling)
			key := candidatePairKey(ref)
			checkPairs[key] = cp
			checkList = append(checkList, ref)
		}
	}
	s.mu.Lock()
	// The ICE role may change while candidate metadata is being normalized.
	// Recompute priorities from the role held under this lock before publishing
	// either checklist, rather than publishing values from the earlier snapshot.
	controlling = s.controlling
	for _, pair := range pairs {
		pair.priority = rendezvous.CandidatePairPriority(pair.localPriority, pair.remotePriority, controlling)
	}
	for _, pair := range checkPairs {
		pair.priority = rendezvous.CandidatePairPriority(pair.localPriority, pair.remotePriority, controlling)
	}
	for address, pair := range pairs {
		if old := s.pairs[address]; old != nil && old.remoteFoundation == pair.remoteFoundation {
			pair.state, pair.attempts, pair.lastCheck, pair.lastSuccess, pair.checkGeneration = old.state, old.attempts, old.lastCheck, old.lastSuccess, old.checkGeneration
			pair.tokens, pair.tokenCount = old.tokens, old.tokenCount
			pair.nominationPending = old.nominationPending
			if old.localAddress != "" {
				pair.localAddress, pair.localPriority, pair.priority = old.localAddress, old.localPriority, old.priority
				pair.localAlternates = append([]rendezvous.Candidate(nil), old.localAlternates...)
			}
		}
	}
	for _, ref := range checkList {
		key := candidatePairKey(ref)
		if old := s.checkPairs[key]; old != nil {
			fresh := checkPairs[key]
			fresh.state, fresh.attempts, fresh.lastCheck, fresh.lastSuccess, fresh.checkGeneration = old.state, old.attempts, old.lastCheck, old.lastSuccess, old.checkGeneration
			fresh.tokens, fresh.tokenCount = old.tokens, old.tokenCount
			fresh.nominationPending = old.nominationPending
			checkPairs[key] = fresh
		}
	}
	triggered := make([]string, 0, len(s.triggered))
	for _, address := range s.triggered {
		if _, ok := allowed[address]; ok {
			triggered = append(triggered, address)
		}
	}
	sort.SliceStable(list, func(i, j int) bool { return pairs[list[i]].priority > pairs[list[j]].priority })
	s.list = list
	s.triggered = triggered
	s.allowed = allowed
	s.pairs = pairs
	s.checkList = checkList
	s.checkPairs = checkPairs
	filteredTriggered := make([]candidatePairRef, 0, len(s.checkTriggered))
	for _, ref := range s.checkTriggered {
		if checkPairs[candidatePairKey(ref)] != nil {
			filteredTriggered = append(filteredTriggered, ref)
		}
	}
	s.checkTriggered = filteredTriggered
	if s.checkNominationSet && checkPairs[candidatePairKey(s.checkNominated)] == nil {
		s.checkNominated = candidatePairRef{}
		s.checkNominationSet = false
		s.checkNominationOkay = false
	}
	s.sortCheckListLocked()
	s.unfreezeCheckPairsLocked()
	s.unfreezeAvailableLocked()
	if _, remains := allowed[s.nominated]; !remains {
		s.nominated = ""
	}
	s.mu.Unlock()
}

// localCandidatesFor returns every usable same-family local candidate for a
// remote address, ordered by route preference and then candidate priority.
func (s *peerCandidateSet) localCandidatesFor(remote *net.UDPAddr) []rendezvous.Candidate {
	if remote == nil {
		return nil
	}
	byAddress := make(map[string]rendezvous.Candidate)
	for _, candidate := range s.localCandidates {
		if candidate.Type != rendezvous.CandidateHost && candidate.Type != rendezvous.CandidateServerReflexive {
			continue
		}
		addr, err := net.ResolveUDPAddr("udp", candidate.Address)
		if err != nil || addr.IP == nil || (addr.IP.To4() == nil) != (remote.IP.To4() == nil) {
			continue
		}
		if previous, exists := byAddress[addr.String()]; !exists || candidate.Priority > previous.Priority {
			byAddress[addr.String()] = candidate
		}
	}
	candidates := make([]rendezvous.Candidate, 0, len(byAddress))
	for _, candidate := range byAddress {
		candidates = append(candidates, candidate)
	}
	preferred := s.localCandidateFor(remote)
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].Address == candidates[j].Address {
			return candidates[i].Priority > candidates[j].Priority
		}
		if candidates[i].Address == preferred.Address {
			return true
		}
		if candidates[j].Address == preferred.Address {
			return false
		}
		return candidates[i].Priority > candidates[j].Priority
	})
	return candidates
}

func (s *peerCandidateSet) unfreezeCheckPairsLocked() {
	active := make(map[string]bool)
	for _, pair := range s.checkPairs {
		if pair.state == candidateWaiting || pair.state == candidateInProgress {
			active[pair.foundation] = true
		}
	}
	for _, ref := range s.checkList {
		pair := s.checkPairs[candidatePairKey(ref)]
		if pair.state == candidateFrozen && !active[pair.foundation] {
			pair.state = candidateWaiting
			active[pair.foundation] = true
		}
	}
}

func (s *peerCandidateSet) sortCheckListLocked() {
	sort.SliceStable(s.checkList, func(i, j int) bool {
		return s.checkPairs[candidatePairKey(s.checkList[i])].priority > s.checkPairs[candidatePairKey(s.checkList[j])].priority
	})
}

func (s *peerCandidateSet) beginPairCheck(ref candidatePairRef, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	pair := s.checkPairs[candidatePairKey(ref)]
	if pair == nil || pair.state == candidateFailed {
		return false
	}
	if pair.state != candidateSucceeded {
		pair.state = candidateInProgress
	}
	if pair.attempts < maxCandidateChecks {
		pair.attempts++
	}
	pair.lastCheck = now
	return true
}

func (s *peerCandidateSet) pairLocalPriority(ref candidatePairRef) uint32 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if pair := s.checkPairs[candidatePairKey(ref)]; pair != nil {
		return pair.localPriority
	}
	return 0
}

func (s *peerCandidateSet) pairPriority(ref candidatePairRef) uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if pair := s.checkPairs[candidatePairKey(ref)]; pair != nil {
		return pair.priority
	}
	return 0
}

func (s *peerCandidateSet) triggerPairCheck(ref candidatePairRef, now time.Time) {
	s.mu.Lock()
	if pair := s.checkPairs[candidatePairKey(ref)]; pair != nil {
		switch pair.state {
		case candidateFrozen:
			pair.state, pair.lastCheck, pair.attempts = candidateWaiting, now, 0
		case candidateFailed:
			// An authenticated inbound check is a fresh reason to probe the
			// pair. Start a new cycle so responses from the failed cycle stay stale.
			pair.state, pair.lastCheck, pair.attempts = candidateWaiting, now, 0
			pair.checkGeneration++
		case candidateWaiting, candidateInProgress, candidateSucceeded:
			// Keep any outstanding transaction alive. In particular, resetting
			// In-Progress to Waiting here would make its valid response look stale.
		default:
			return
		}
		for _, queued := range s.checkTriggered {
			if candidatePairKey(queued) == candidatePairKey(ref) {
				s.mu.Unlock()
				return
			}
		}
		s.checkTriggered = append(s.checkTriggered, ref)
	}
	s.mu.Unlock()
}

func (s *peerCandidateSet) markPairSucceeded(ref candidatePairRef, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	pair := s.checkPairs[candidatePairKey(ref)]
	if pair == nil {
		return false
	}
	pair.state, pair.lastSuccess, pair.lastCheck, pair.attempts = candidateSucceeded, now, now, 0
	pair.tokenCount = 0
	s.unfreezeCheckPairsFoundationLocked(pair.foundation)
	s.removeTriggeredPairLocked(ref)
	return true
}

func (s *peerCandidateSet) unfreezeCheckPairsFoundationLocked(foundation string) {
	for _, pair := range s.checkPairs {
		if pair.foundation == foundation && pair.state == candidateFrozen {
			pair.state = candidateWaiting
		}
	}
}

func (s *peerCandidateSet) removeTriggeredPairLocked(ref candidatePairRef) {
	for i, queued := range s.checkTriggered {
		if candidatePairKey(queued) == candidatePairKey(ref) {
			s.checkTriggered = append(s.checkTriggered[:i], s.checkTriggered[i+1:]...)
			return
		}
	}
}

func (s *peerCandidateSet) duePairChecks(now time.Time) []candidatePairRef {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unfreezeCheckPairsLocked()
	active := 0
	for _, pair := range s.checkPairs {
		if pair.state == candidateWaiting || pair.state == candidateInProgress {
			active++
		}
	}
	if active < 1 {
		active = 1
	}
	due := make([]candidatePairRef, 0, len(s.checkList))
	queued := make(map[string]struct{}, len(s.checkTriggered))
	for _, ref := range s.checkTriggered {
		key := candidatePairKey(ref)
		if s.checkPairs[key] != nil {
			due = append(due, ref)
			queued[key] = struct{}{}
		}
	}
	s.checkTriggered = nil
	for _, ref := range s.checkList {
		key := candidatePairKey(ref)
		if _, ok := queued[key]; ok {
			continue
		}
		pair := s.checkPairs[key]
		switch pair.state {
		case candidateWaiting:
			due = append(due, ref)
		case candidateInProgress:
			if now.Sub(pair.lastCheck) >= candidateCheckRTOFor(int(pair.attempts), active) {
				if pair.attempts >= maxCandidateChecks {
					pair.state, pair.lastCheck = candidateFailed, now
				} else {
					due = append(due, ref)
				}
			}
		case candidateSucceeded:
			if now.Sub(pair.lastCheck) >= 2*time.Second {
				if pair.attempts >= maxCandidateChecks {
					pair.state, pair.lastCheck = candidateFailed, now
				} else {
					due = append(due, ref)
				}
			}
		case candidateFailed:
			if now.Sub(pair.lastCheck) >= 5*time.Second {
				pair.state, pair.attempts = candidateWaiting, 0
				pair.checkGeneration++
				due = append(due, ref)
			}
		}
	}
	return due
}

// pairResponseGeneration identifies the active retry cycle for an ICE pair.
// A response from a previous cycle must not resurrect a pair after its checks
// already timed out and restarted.
func (s *peerCandidateSet) pairResponseGeneration(ref candidatePairRef) (uint64, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	pair := s.checkPairs[candidatePairKey(ref)]
	if pair == nil || (pair.state != candidateInProgress && pair.state != candidateSucceeded) {
		return 0, false
	}
	return pair.checkGeneration, true
}

func (s *peerCandidateSet) activePairGenerations() map[string]uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	active := make(map[string]uint64)
	for key, pair := range s.checkPairs {
		if pair.state == candidateInProgress || pair.state == candidateSucceeded {
			active[key] = pair.checkGeneration
		}
	}
	return active
}

func (s *peerCandidateSet) nominatePair(ref candidatePairRef) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	pair := s.checkPairs[candidatePairKey(ref)]
	if !s.controlling || pair == nil || pair.state != candidateSucceeded {
		return false
	}
	changed := !s.checkNominationSet || candidatePairKey(s.checkNominated) != candidatePairKey(ref)
	s.checkNominated, s.checkNominationSet = ref, true
	if changed {
		s.checkNominationOkay = false
	}
	return changed
}

func (s *peerCandidateSet) shouldNominatePair(ref candidatePairRef) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.controlling && s.checkNominationSet && candidatePairKey(s.checkNominated) == candidatePairKey(ref) && !s.checkNominationOkay
}

func (s *peerCandidateSet) confirmPairNomination(ref candidatePairRef) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.controlling && s.checkNominationSet && candidatePairKey(s.checkNominated) == candidatePairKey(ref) {
		s.checkNominationOkay = true
		return true
	}
	return false
}

func (s *peerCandidateSet) isNominatedPair(ref candidatePairRef) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.checkNominationSet && candidatePairKey(s.checkNominated) == candidatePairKey(ref)
}

func (s *peerCandidateSet) acceptPairNomination(ref candidatePairRef, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.controlling {
		return false
	}
	pair := s.checkPairs[candidatePairKey(ref)]
	if pair == nil {
		return false
	}
	if pair.state != candidateSucceeded {
		pair.nominationPending = true
		return false
	}
	changed := !s.checkNominationSet || candidatePairKey(s.checkNominated) != candidatePairKey(ref)
	pair.lastSuccess, pair.attempts, pair.tokenCount, pair.nominationPending = now, 0, 0, false
	s.removeTriggeredPairLocked(ref)
	s.checkNominated, s.checkNominationSet = ref, true
	if changed {
		s.checkNominationOkay = true
	}
	return changed
}

func (s *peerCandidateSet) completePairNomination(ref candidatePairRef, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.controlling {
		return false
	}
	pair := s.checkPairs[candidatePairKey(ref)]
	if pair == nil || pair.state != candidateSucceeded || !pair.nominationPending {
		return false
	}
	changed := !s.checkNominationSet || candidatePairKey(s.checkNominated) != candidatePairKey(ref)
	pair.nominationPending, pair.lastSuccess = false, now
	s.removeTriggeredPairLocked(ref)
	s.checkNominated, s.checkNominationSet, s.checkNominationOkay = ref, true, true
	return changed
}

func (s *peerCandidateSet) bestSucceededPair(now time.Time) (candidatePairRef, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, ref := range s.checkList {
		pair := s.checkPairs[candidatePairKey(ref)]
		if pair.state == candidateSucceeded && now.Sub(pair.lastSuccess) <= 6*time.Second {
			return ref, true
		}
	}
	return candidatePairRef{}, false
}

func (s *peerCandidateSet) unfreezeAvailableLocked() {
	active := make(map[string]bool)
	for _, pair := range s.pairs {
		if pair.state == candidateWaiting || pair.state == candidateInProgress {
			active[pair.foundation] = true
		}
	}
	for _, address := range s.list {
		pair := s.pairs[address]
		if pair.state == candidateFrozen && !active[pair.foundation] {
			pair.state = candidateWaiting
			active[pair.foundation] = true
		}
	}
}

func (s *peerCandidateSet) unfreezeFoundationLocked(foundation string) {
	for _, pair := range s.pairs {
		if pair.foundation == foundation && pair.state == candidateFrozen {
			pair.state = candidateWaiting
		}
	}
}

func (s *peerCandidateSet) localCandidateFor(remote *net.UDPAddr) rendezvous.Candidate {
	if len(s.localCandidates) == 0 && s.localPort == 0 {
		return rendezvous.Candidate{Foundation: "clp-local-default", Component: 1, Priority: uint32(126)<<24 | uint32(65535)<<8 | 255, Type: rendezvous.CandidateHost, Transport: "udp"}
	}
	var routeIP net.IP
	if remote != nil {
		if conn, err := net.DialUDP("udp", nil, remote); err == nil {
			if local, ok := conn.LocalAddr().(*net.UDPAddr); ok {
				routeIP = local.IP
			}
			_ = conn.Close()
		}
	}
	var familyFallback rendezvous.Candidate
	for _, candidate := range s.localCandidates {
		if candidate.Type != rendezvous.CandidateHost {
			continue
		}
		addr, err := net.ResolveUDPAddr("udp", candidate.Address)
		if err != nil || addr.IP == nil || remote != nil && (addr.IP.To4() == nil) != (remote.IP.To4() == nil) {
			continue
		}
		if familyFallback.Priority < candidate.Priority {
			familyFallback = candidate
		}
		if routeIP != nil && addr.IP.Equal(routeIP) {
			return candidate
		}
	}
	if routeIP != nil && s.localPort > 0 {
		address := net.JoinHostPort(routeIP.String(), fmt.Sprint(s.localPort))
		if candidate, err := rendezvous.NewCandidate(address, rendezvous.CandidateHost, routeIP.String(), 65535); err == nil {
			return candidate
		}
	}
	if familyFallback.Priority != 0 {
		return familyFallback
	}
	return rendezvous.Candidate{Foundation: "clp-local-default", Component: 1, Priority: uint32(126)<<24 | uint32(65535)<<8 | 255, Type: rendezvous.CandidateHost, Transport: "udp"}
}

func (s *peerCandidateSet) localPriority(address string) uint32 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if pair := s.pairs[address]; pair != nil && pair.localPriority != 0 {
		return pair.localPriority
	}
	return uint32(126)<<24 | uint32(65535)<<8 | 255
}

func (s *peerCandidateSet) localCandidateAddress(address string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if pair := s.pairs[address]; pair != nil {
		return pair.localAddress
	}
	return ""
}

func (s *peerCandidateSet) setRole(controlling bool) {
	s.mu.Lock()
	if s.controlling != controlling {
		s.nominated = ""
		s.nominationConfirmed = false
		s.checkNominationSet = false
		s.checkNominationOkay = false
	}
	s.controlling = controlling
	for _, pair := range s.pairs {
		pair.priority = rendezvous.CandidatePairPriority(pair.localPriority, pair.remotePriority, controlling)
	}
	for _, pair := range s.checkPairs {
		pair.priority = rendezvous.CandidatePairPriority(pair.localPriority, pair.remotePriority, controlling)
	}
	sort.SliceStable(s.list, func(i, j int) bool { return s.pairs[s.list[i]].priority > s.pairs[s.list[j]].priority })
	s.sortCheckListLocked()
	s.unfreezeAvailableLocked()
	s.unfreezeCheckPairsLocked()
	s.mu.Unlock()
}

func (s *peerCandidateSet) isControlling() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.controlling
}

func (s *peerCandidateSet) nominate(address string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	pair := s.pairs[address]
	if !s.controlling || pair == nil || pair.state != candidateSucceeded {
		return false
	}
	changed := s.nominated != address
	s.nominated = address
	if changed {
		s.nominationConfirmed = false
	}
	return changed
}

func (s *peerCandidateSet) shouldNominate(address string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.controlling && address != "" && s.nominated == address && !s.nominationConfirmed
}

func (s *peerCandidateSet) confirmNomination(address string) bool {
	s.mu.Lock()
	confirmed := false
	if s.controlling && s.nominated == address {
		s.nominationConfirmed = true
		confirmed = true
	}
	s.mu.Unlock()
	return confirmed
}

func (s *peerCandidateSet) triggerCheck(address string, now time.Time) {
	s.mu.Lock()
	if pair := s.pairs[address]; pair != nil && pair.state != candidateSucceeded {
		pair.state, pair.lastCheck, pair.attempts = candidateWaiting, now, 0
		for _, queued := range s.triggered {
			if queued == address {
				s.mu.Unlock()
				return
			}
		}
		s.triggered = append(s.triggered, address)
	}
	s.mu.Unlock()
}

func (s *peerCandidateSet) removeTriggeredLocked(address string) {
	for i, queued := range s.triggered {
		if queued == address {
			s.triggered = append(s.triggered[:i], s.triggered[i+1:]...)
			return
		}
	}
}

// acceptNomination validates a nomination from the controlling peer. The
// caller must first authenticate the packet and verify that the source is an
// advertised or authenticated peer-reflexive candidate.
func (s *peerCandidateSet) acceptNomination(address string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.controlling {
		return false
	}
	pair := s.pairs[address]
	if pair == nil {
		return false
	}
	if pair.state != candidateSucceeded {
		pair.nominationPending = true
		return false
	}
	changed := s.nominated != address
	pair.lastSuccess = now
	pair.attempts = 0
	pair.tokenCount = 0
	pair.nominationPending = false
	s.removeTriggeredLocked(address)
	s.nominated = address
	if changed {
		s.nominationConfirmed = true
	}
	return changed
}

func (s *peerCandidateSet) completeTriggeredNomination(address string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.controlling {
		return false
	}
	pair := s.pairs[address]
	if pair == nil || pair.state != candidateSucceeded || !pair.nominationPending {
		return false
	}
	changed := s.nominated != address
	pair.nominationPending = false
	s.removeTriggeredLocked(address)
	pair.lastSuccess = now
	s.nominated = address
	if changed {
		s.nominationConfirmed = true
	}
	return changed
}

// addPeerReflexive records an address learned from an authenticated direct
// packet. It is not nominated until a fresh token ping/pong succeeds.
func (s *peerCandidateSet) addPeerReflexive(addr *net.UDPAddr) bool {
	return s.addPeerReflexiveWithPriority(addr, peerReflexivePriority())
}

func (s *peerCandidateSet) addPeerReflexiveWithPriority(addr *net.UDPAddr, remotePriority uint32) bool {
	if addr == nil || addr.IP == nil || addr.Port <= 0 || addr.Port > 65535 || addr.IP.IsUnspecified() || addr.IP.IsMulticast() {
		return false
	}
	if remotePriority == 0 {
		return false
	}
	canonical := addr.String()
	if len(canonical) > 128 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.allowed[canonical]; exists || len(s.list) >= maxPeerCandidates {
		return false
	}
	metadata, _ := rendezvous.NewCandidate(canonical, rendezvous.CandidatePeerReflexive, canonical, 65535)
	local := s.localCandidateFor(addr)
	pair := &candidatePair{
		address: canonical, localAddress: local.Address, remoteFoundation: metadata.Foundation, foundation: rendezvous.CandidatePairFoundation(local.Foundation, metadata.Foundation),
		localPriority: local.Priority, remotePriority: remotePriority, state: candidateWaiting,
	}
	pair.priority = rendezvous.CandidatePairPriority(pair.localPriority, pair.remotePriority, s.controlling)
	s.allowed[canonical] = struct{}{}
	s.pairs[canonical] = pair
	s.list = append(s.list, canonical)
	sort.SliceStable(s.list, func(i, j int) bool { return s.pairs[s.list[i]].priority > s.pairs[s.list[j]].priority })
	locals := s.localCandidatesFor(addr)
	if len(locals) == 0 {
		locals = []rendezvous.Candidate{local}
	}
	for _, localCandidate := range locals {
		if len(s.checkList) >= maxCandidatePairs {
			break
		}
		ref := candidatePairRef{RemoteAddress: canonical, LocalCandidateAddress: localCandidate.Address}
		cp := &candidatePair{address: canonical, localAddress: localCandidate.Address, remoteFoundation: metadata.Foundation, foundation: rendezvous.CandidatePairFoundation(localCandidate.Foundation, metadata.Foundation), localPriority: localCandidate.Priority, remotePriority: remotePriority, state: candidateFrozen}
		cp.priority = rendezvous.CandidatePairPriority(cp.localPriority, cp.remotePriority, s.controlling)
		s.checkPairs[candidatePairKey(ref)] = cp
		s.checkList = append(s.checkList, ref)
	}
	s.sortCheckListLocked()
	s.unfreezeCheckPairsLocked()
	return true
}

func (s *peerCandidateSet) addresses() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]string(nil), s.list...)
}

func (s *peerCandidateSet) contains(address string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.allowed[address]
	return ok
}

func peerReflexivePriority() uint32 {
	return uint32(110)<<24 | 0x00ffff00 | 0xff
}

// dueChecks returns candidate pairs that need an initial connectivity check,
// retransmission, or consent refresh.
func (s *peerCandidateSet) dueChecks(now time.Time) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unfreezeAvailableLocked()
	due := make([]string, 0, len(s.list))
	activePairs := 0
	for _, pair := range s.pairs {
		if pair.state == candidateWaiting || pair.state == candidateInProgress {
			activePairs++
		}
	}
	if activePairs < 1 {
		activePairs = 1
	}
	queued := make(map[string]struct{}, len(s.triggered))
	for _, address := range s.triggered {
		if _, ok := s.pairs[address]; ok {
			due = append(due, address)
			queued[address] = struct{}{}
		}
	}
	s.triggered = nil
	for _, address := range s.list {
		if _, ok := queued[address]; ok {
			continue
		}
		pair := s.pairs[address]
		switch pair.state {
		case candidateWaiting:
			due = append(due, address)
		case candidateInProgress:
			if now.Sub(pair.lastCheck) >= candidateCheckRTOFor(int(pair.attempts), activePairs) {
				if pair.attempts >= 7 {
					if len(pair.localAlternates) > 0 {
						local := pair.localAlternates[0]
						pair.localAddress = local.Address
						pair.localAlternates = pair.localAlternates[1:]
						pair.localPriority = local.Priority
						pair.foundation = rendezvous.CandidatePairFoundation(local.Foundation, pair.remoteFoundation)
						pair.priority = rendezvous.CandidatePairPriority(pair.localPriority, pair.remotePriority, s.controlling)
						pair.state, pair.attempts, pair.lastCheck = candidateWaiting, 0, now
						due = append(due, address)
					} else {
						pair.state = candidateFailed
						pair.lastCheck = now
					}
				} else {
					due = append(due, address)
				}
			}
		case candidateSucceeded:
			if now.Sub(pair.lastCheck) >= 2*time.Second {
				due = append(due, address)
			}
		case candidateFailed:
			if now.Sub(pair.lastCheck) >= 5*time.Second {
				pair.state = candidateWaiting
				pair.attempts = 0
				due = append(due, address)
			}
		}
	}
	sort.SliceStable(s.list, func(i, j int) bool { return s.pairs[s.list[i]].priority > s.pairs[s.list[j]].priority })
	return due
}

// candidateCheckRTOFor follows RFC 8445's initial RTO estimate for the
// current single checklist and applies exponential retransmission backoff.
// activePairs is the count of Waiting and In-Progress pairs in that checklist.
func candidateCheckRTOFor(attempts, activePairs int) time.Duration {
	if activePairs < 1 {
		activePairs = 1
	}
	base := max(iceInitialRTO, iceTa*time.Duration(activePairs))
	if attempts < 1 {
		attempts = 1
	}
	for i := 1; i < attempts; i++ {
		base *= 2
	}
	return base
}

// candidateCheckRTO returns the single-active-pair RTO used by unit helpers.
func candidateCheckRTO(attempts int) time.Duration {
	return candidateCheckRTOFor(attempts, 1)
}

// beginICECheck advances the checklist when an ICE Binding request is sent.
// This prevents a Waiting pair from being emitted on every scheduler tick.
func (s *peerCandidateSet) beginICECheck(address string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	pair := s.pairs[address]
	if pair == nil || pair.state == candidateFailed {
		return false
	}
	if pair.state != candidateSucceeded {
		pair.state = candidateInProgress
		pair.attempts++
	}
	pair.lastCheck = now
	return true
}

func (s *peerCandidateSet) startCheck(address string, token [8]byte, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	pair := s.pairs[address]
	if pair == nil {
		return false
	}
	if pair.state == candidateSucceeded {
		pair.tokenCount = 0
	} else {
		pair.state = candidateInProgress
		pair.attempts++
	}
	if pair.tokenCount == maxCandidateChecks {
		copy(pair.tokens[:], pair.tokens[1:])
		pair.tokenCount--
	}
	pair.tokens[pair.tokenCount] = token
	pair.tokenCount++
	pair.lastCheck = now
	return true
}

func (s *peerCandidateSet) confirmCheck(address string, token []byte, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	pair := s.pairs[address]
	if pair == nil || (pair.state != candidateInProgress && pair.state != candidateSucceeded) || len(token) != len(pair.tokens[0]) {
		return false
	}
	matched := false
	for i := uint8(0); i < pair.tokenCount; i++ {
		if bytes.Equal(token, pair.tokens[i][:]) {
			matched = true
			break
		}
	}
	if !matched {
		return false
	}
	pair.state = candidateSucceeded
	s.unfreezeFoundationLocked(pair.foundation)
	pair.lastSuccess = now
	pair.attempts = 0
	pair.tokenCount = 0
	s.removeTriggeredLocked(address)
	return true
}

func (s *peerCandidateSet) markSucceeded(address string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	pair := s.pairs[address]
	if pair == nil {
		return false
	}
	pair.state, pair.lastSuccess, pair.lastCheck, pair.attempts = candidateSucceeded, now, now, 0
	s.unfreezeFoundationLocked(pair.foundation)
	s.removeTriggeredLocked(address)
	return true
}

func (s *peerCandidateSet) priority(address string) uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if pair := s.pairs[address]; pair != nil {
		return pair.priority
	}
	return 0
}

func (s *peerCandidateSet) bestSucceeded(now time.Time) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, address := range s.list {
		pair := s.pairs[address]
		if pair.state == candidateSucceeded && now.Sub(pair.lastSuccess) <= 6*time.Second {
			return address, true
		}
	}
	return "", false
}

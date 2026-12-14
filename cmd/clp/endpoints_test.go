package main

import (
	"net"
	"testing"

	"campus-protocol/rendezvous"
)

func TestLocalUDPEndpointsBindTheAddressTheyAdvertise(t *testing.T) {
	endpoints := openLocalUDPEndpoints(4)
	if len(endpoints) == 0 {
		t.Skip("no bindable non-loopback local interface")
	}
	defer closeLocalUDPEndpoints(endpoints)
	for _, endpoint := range endpoints {
		address, err := net.ResolveUDPAddr("udp", endpoint.candidate.Address)
		if err != nil {
			t.Fatalf("candidate address %q: %v", endpoint.candidate.Address, err)
		}
		bound, ok := endpoint.conn.LocalAddr().(*net.UDPAddr)
		if !ok || !bound.IP.Equal(address.IP) || bound.Port != address.Port {
			t.Fatalf("advertised candidate %v does not match bound socket %v", address, endpoint.conn.LocalAddr())
		}
		if !rendezvous.ValidCandidatePriority(endpoint.candidate) || endpoint.candidate.Type != rendezvous.CandidateHost {
			t.Fatalf("invalid host candidate metadata: %+v", endpoint.candidate)
		}
		if selected := localEndpointForIP(endpoints, address.IP); selected != endpoint.conn {
			t.Fatalf("route to %s selected socket %v, want %v", address.IP, selected, endpoint.conn)
		}
	}
}

package main

import (
	"net"

	"campus-protocol/rendezvous"
)

type localUDPEndpoint struct {
	conn      *net.UDPConn
	candidate rendezvous.Candidate
}

// openLocalUDPEndpoints binds an independent UDP socket on each usable local
// interface. The wildcard coordinator socket remains separate for STUN
// registration and relay, while direct candidate checks/media can use the
// interface-specific source address and port they advertised.
func openLocalUDPEndpoints(limit int) []localUDPEndpoint {
	if limit <= 0 {
		return nil
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	endpoints := make([]localUDPEndpoint, 0, min(limit, len(interfaces)))
	seen := make(map[string]struct{})
	for _, intf := range interfaces {
		if intf.Flags&net.FlagUp == 0 || intf.Flags&net.FlagLoopback != 0 {
			continue
		}
		addresses, err := intf.Addrs()
		if err != nil {
			continue
		}
		for _, raw := range addresses {
			ip, _, err := net.ParseCIDR(raw.String())
			if err != nil || ip == nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
				continue
			}
			if ip.To4() != nil {
				ip = ip.To4()
			} else {
				ip = ip.To16()
			}
			key := ip.String()
			if _, ok := seen[key]; ok {
				continue
			}
			network := "udp6"
			if ip.To4() != nil {
				network = "udp4"
			}
			conn, err := net.ListenUDP(network, &net.UDPAddr{IP: ip})
			if err != nil {
				continue
			}
			candidate, err := rendezvous.NewCandidate(conn.LocalAddr().String(), rendezvous.CandidateHost, key, uint16(65535-min(intf.Index, 65534)))
			if err != nil {
				_ = conn.Close()
				continue
			}
			seen[key] = struct{}{}
			endpoints = append(endpoints, localUDPEndpoint{conn: conn, candidate: candidate})
			if len(endpoints) == limit {
				return endpoints
			}
		}
	}
	return endpoints
}

func closeLocalUDPEndpoints(endpoints []localUDPEndpoint) {
	for _, endpoint := range endpoints {
		if endpoint.conn != nil {
			_ = endpoint.conn.Close()
		}
	}
}

func localEndpointForIP(endpoints []localUDPEndpoint, ip net.IP) *net.UDPConn {
	if ip == nil {
		return nil
	}
	for _, endpoint := range endpoints {
		local, ok := endpoint.conn.LocalAddr().(*net.UDPAddr)
		if ok && local.IP.Equal(ip) {
			return endpoint.conn
		}
	}
	return nil
}

func localEndpointForCandidate(endpoints []localUDPEndpoint, address string) *net.UDPConn {
	for _, endpoint := range endpoints {
		if endpoint.candidate.Address == address {
			return endpoint.conn
		}
	}
	return nil
}

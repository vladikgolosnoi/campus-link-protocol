// natlab provides two independent user-space UDP NAT gateways for CLP's
// loopback integration tests. It models endpoint-independent UDP mappings and
// translates packets between private client sockets and separate 127/8
// external addresses without requiring Docker, WSL, or firewall changes.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
)

type mapping struct {
	owner    int
	internal *net.UDPAddr
	public   *net.UDPConn
	direct   sync.Once
}

type lab struct {
	coordinator *net.UDPAddr
	gateways    [2]*net.UDPConn
	publicIPs   [2]net.IP
	mu          sync.Mutex
	byInternal  map[string]*mapping
}

func main() {
	coordinatorText := flag.String("coordinator", "127.0.0.1:8788", "CLP coordinator UDP address")
	port := flag.Int("port", 39000, "shared UDP gateway port")
	publicA := flag.String("public-a", "127.0.0.2", "first NAT external loopback address")
	publicB := flag.String("public-b", "127.0.0.3", "second NAT external loopback address")
	flag.Parse()
	coordinator, err := net.ResolveUDPAddr("udp4", *coordinatorText)
	if err != nil {
		fatal(err)
	}
	tips := [2]net.IP{net.ParseIP(*publicA).To4(), net.ParseIP(*publicB).To4()}
	if tips[0] == nil || tips[1] == nil || tips[0].Equal(tips[1]) || *port < 1 || *port > 65535 {
		fatal(fmt.Errorf("invalid NAT gateway configuration"))
	}
	r := &lab{coordinator: coordinator, publicIPs: tips, byInternal: make(map[string]*mapping)}
	for i, ip := range tips {
		gateway, listenErr := net.ListenUDP("udp4", &net.UDPAddr{IP: ip, Port: *port})
		if listenErr != nil {
			fatal(listenErr)
		}
		r.gateways[i] = gateway
		go r.serveGateway(i, gateway)
	}
	fmt.Printf("NATLAB_READY gateways=%s,%s coordinator=%s\n", r.gateways[0].LocalAddr(), r.gateways[1].LocalAddr(), coordinator)

	stop := make(chan struct{})
	var stopOnce sync.Once
	requestStop := func() { stopOnce.Do(func() { close(stop) }) }
	go func() {
		scanner := bufio.NewScanner(os.Stdin)
		for scanner.Scan() {
			if strings.TrimSpace(scanner.Text()) == "/quit" {
				requestStop()
				return
			}
		}
	}()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	select {
	case <-stop:
	case <-signals:
	}
	signal.Stop(signals)
	for _, gateway := range r.gateways {
		_ = gateway.Close()
	}
	r.mu.Lock()
	for _, m := range r.byInternal {
		_ = m.public.Close()
	}
	r.mu.Unlock()
}

func (r *lab) serveGateway(owner int, gateway *net.UDPConn) {
	buffer := make([]byte, 65535)
	for {
		n, source, err := gateway.ReadFromUDP(buffer)
		if err != nil {
			return
		}
		m := r.getMapping(owner, source)
		if _, err := m.public.WriteToUDP(buffer[:n], r.coordinator); err != nil {
			fmt.Fprintf(os.Stderr, "NATLAB gateway forward: %v\n", err)
		}
	}
}

func (r *lab) getMapping(owner int, internal *net.UDPAddr) *mapping {
	key := internal.String()
	r.mu.Lock()
	if existing := r.byInternal[key]; existing != nil {
		r.mu.Unlock()
		return existing
	}
	public, err := net.ListenUDP("udp4", &net.UDPAddr{IP: r.publicIPs[owner]})
	if err != nil {
		r.mu.Unlock()
		fatal(err)
	}
	m := &mapping{owner: owner, internal: cloneUDPAddr(internal), public: public}
	r.byInternal[key] = m
	r.mu.Unlock()
	fmt.Printf("NATLAB mapping private=%s external=%s\n", internal, public.LocalAddr())
	go r.serveMapping(m)
	return m
}

func (r *lab) serveMapping(destination *mapping) {
	buffer := make([]byte, 65535)
	for {
		n, source, err := destination.public.ReadFromUDP(buffer)
		if err != nil {
			return
		}
		packet := append([]byte(nil), buffer[:n]...)
		if sameUDP(source, r.coordinator) {
			// STUN and coordinator relay packets must appear to come from the
			// gateway address configured by the CLP client.
			_, _ = r.gateways[destination.owner].WriteToUDP(packet, destination.internal)
			continue
		}
		// A direct packet exposes the sender’s external UDP tuple. Look it up
		// in the opposite gateway’s mapping table, just as a reachable peer
		// would; never invent a mapping from an unauthenticated packet.
		sourceMapping := r.findMapping(source)
		if sourceMapping == nil || sourceMapping.owner == destination.owner {
			continue
		}
		destination.direct.Do(func() {
			fmt.Printf("NATLAB direct ingress private=%s public=%s from-private=%s via-public=%s\n", destination.internal, destination.public.LocalAddr(), source, sourceMapping.public.LocalAddr())
		})
		_, _ = sourceMapping.public.WriteToUDP(packet, destination.internal)
	}
}

func (r *lab) findMapping(internal *net.UDPAddr) *mapping {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.byInternal[internal.String()]
}

func sameUDP(a, b net.Addr) bool {
	aa, okA := a.(*net.UDPAddr)
	bb, okB := b.(*net.UDPAddr)
	return okA && okB && aa.Port == bb.Port && aa.IP.Equal(bb.IP)
}

func cloneUDPAddr(addr *net.UDPAddr) *net.UDPAddr {
	return &net.UDPAddr{IP: append(net.IP(nil), addr.IP...), Port: addr.Port, Zone: addr.Zone}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "NATLAB:", err)
	os.Exit(1)
}

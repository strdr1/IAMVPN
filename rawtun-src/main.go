// rawtun carries UDP datagrams inside a non-TCP/UDP IP protocol (UDP-Lite, GRE, SCTP, ...).
//
// Why: some ISPs' DPI boxes drop TCP, UDP and ICMP to a server's IP (an "IP block") but still
// pass other IP protocols both ways. A UDP-based VPN (hysteria2/tuic/wireguard) runs through
// this wrapper unchanged:
//
//	client app -> UDP 127.0.0.1:LISTEN -> [rawtun client] == ip proto N ==> [rawtun server] -> UDP FORWARD
//
// The client probes every protocol in -proto (default 136,47,132,253) and uses the first that
// the server answers, so a blocked protocol is skipped automatically. Both ends need raw
// sockets (admin on Windows, root on Linux). The server listens on all listed protocols at once.
package main

import (
	"encoding/binary"
	"flag"
	"log"
	mrand "math/rand"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	mode    = flag.String("mode", "", "client | server")
	proto   = flag.String("proto", "136,47,132,253", "IP protocol numbers to try, in order (client) / listen on (server)")
	server  = flag.String("server", "", "client: server IPv4 address")
	listen  = flag.String("listen", "127.0.0.1:44300", "client: local UDP address the VPN app connects to")
	bind    = flag.String("bind", "0.0.0.0", "local IPv4 address for the raw socket (client: the physical NIC)")
	forward = flag.String("forward", "127.0.0.1:443", "server: UDP address of the real VPN service")
	idle    = flag.Duration("idle", 3*time.Minute, "server: drop a client after this much silence")
	debug   = flag.Bool("debug", false, "server: log every received packet's header")
	stripe  = flag.Int("stripe", 1, "client: spread packets over up to N working protocols (1 = use one)")
)

// Wire header, shaped as a UDP-Lite header so NAT boxes that track ports keep working:
// source port, destination port, checksum coverage (8 = header only), checksum (unused).
// The source port carries the client's session id, so several flows/clients stay apart.
// Two id values are reserved for the liveness probe (never used as a real session id).
const (
	hdrLen    = 8
	probeID   = 0xFFFE // client -> server: "are you there?"
	probeAck  = 0xFFFF // server -> client: "yes"
	probePort = 7      // dport of a probe packet
	idMin     = 1024   // smallest session id a client picks
)

func putHdr(b []byte, sport, dport uint16) {
	binary.BigEndian.PutUint16(b[0:], sport)
	binary.BigEndian.PutUint16(b[2:], dport)
	binary.BigEndian.PutUint16(b[4:], hdrLen)
	binary.BigEndian.PutUint16(b[6:], 0xFFFF)
}

// parseProtos reads "136,132,140-150": single numbers and inclusive ranges, 1..255,
// skipping TCP/UDP/ICMP (which the wrapper exists to avoid) and duplicates.
func parseProtos(s string) []int {
	var out []int
	seen := map[int]bool{}
	add := func(n int) {
		if n > 0 && n < 256 && n != 1 && n != 6 && n != 17 && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if a, b, ok := strings.Cut(p, "-"); ok {
			lo, e1 := strconv.Atoi(strings.TrimSpace(a))
			hi, e2 := strconv.Atoi(strings.TrimSpace(b))
			if e1 == nil && e2 == nil {
				for n := lo; n <= hi; n++ {
					add(n)
				}
			}
			continue
		}
		if n, err := strconv.Atoi(p); err == nil {
			add(n)
		}
	}
	return out
}

func main() {
	flag.Parse()
	protos := parseProtos(*proto)
	if len(protos) == 0 {
		log.Fatal("-proto: no valid protocol numbers")
	}
	switch *mode {
	case "client":
		runClient(protos)
	case "server":
		runServer(protos)
	default:
		log.Fatal("-mode must be client or server")
	}
}

// ── Client ──────────────────────────────────────────────────────────────

// path is one IP protocol the client sends on. With -stripe > 1 the client keeps several
// and deals packets out round-robin over the live ones, so throttling or blocking one
// protocol costs only its share of the traffic.
type path struct {
	proto  int
	raw    *net.IPConn
	lastRx atomic.Int64 // unix nanos of the last packet (data or probe ack) from the server
}

func runClient(protos []int) {
	srv := net.ParseIP(*server)
	if srv == nil {
		log.Fatal("client: -server must be an IPv4 address")
	}
	want := *stripe
	if want < 1 {
		want = 1
	}
	paths := pickPaths(srv, protos, want)
	laddr, err := net.ResolveUDPAddr("udp4", *listen)
	if err != nil {
		log.Fatal(err)
	}
	udp, err := net.ListenUDP("udp4", laddr)
	if err != nil {
		log.Fatal(err)
	}
	_ = udp.SetReadBuffer(4 << 20)
	_ = udp.SetWriteBuffer(4 << 20)
	var names []string
	for _, p := range paths {
		names = append(names, strconv.Itoa(p.proto))
	}
	log.Printf("client: %s <-> %s over proto %s", *listen, srv, strings.Join(names, ","))

	// Each local UDP peer (one per VPN connection) gets its own session id = wire source port.
	var mu sync.Mutex
	byAddr := map[string]uint16{}
	byID := map[uint16]*net.UDPAddr{}
	// Random first session id: the server keys sessions by client IP + id, and several
	// clients behind one NAT (two PCs, a re-launched client while the server still holds
	// the old session) must not share an id, or their replies get mixed up.
	next := uint16(idMin + mrand.Intn(probeID-idMin))
	dst := &net.IPAddr{IP: srv}

	// Per-path keepalive: keeps NAT state warm and tells which paths are alive.
	go func() {
		p := make([]byte, hdrLen)
		putHdr(p, probeID, probePort)
		every := 20 * time.Second
		if len(paths) > 1 {
			every = 5 * time.Second
		}
		for range time.Tick(every) {
			for _, pt := range paths {
				_, _ = pt.raw.WriteToIP(p, dst)
			}
		}
	}()

	for _, pt := range paths { // server -> app, one reader per protocol
		go func(pt *path) {
			buf := make([]byte, 65535)
			for {
				n, from, err := pt.raw.ReadFromIP(buf)
				if err != nil {
					log.Fatalf("raw read (proto %d): %v", pt.proto, err)
				}
				if !from.IP.Equal(srv) || n < hdrLen {
					continue
				}
				pt.lastRx.Store(time.Now().UnixNano())
				id := binary.BigEndian.Uint16(buf[2:]) // server echoes our id as destination port
				if id == probeAck {
					continue
				}
				mu.Lock()
				peer := byID[id]
				mu.Unlock()
				if peer != nil {
					_, _ = udp.WriteToUDP(buf[hdrLen:n], peer)
				}
			}
		}(pt)
	}

	// Live paths: heard from within deadAfter. If none is, use all (the server may just be quiet).
	const deadAfter = int64(20 * time.Second)
	var rr uint32
	live := make([]*path, 0, len(paths))
	pick := func() *path {
		if len(paths) == 1 {
			return paths[0]
		}
		now := time.Now().UnixNano()
		live = live[:0]
		for _, p := range paths {
			if now-p.lastRx.Load() < deadAfter {
				live = append(live, p)
			}
		}
		if len(live) == 0 {
			live = append(live, paths...)
		}
		rr++
		return live[rr%uint32(len(live))]
	}

	buf := make([]byte, 65535)
	for { // app -> server
		n, peer, err := udp.ReadFromUDP(buf[hdrLen:])
		if err != nil {
			log.Fatalf("udp read: %v", err)
		}
		key := peer.String()
		mu.Lock()
		id, ok := byAddr[key]
		if !ok {
			id = next
			next++
			if next >= probeID {
				next = idMin
			}
			if old := byID[id]; old != nil {
				delete(byAddr, old.String())
			}
			byAddr[key] = id
			byID[id] = peer
		}
		mu.Unlock()
		putHdr(buf, id, 443)
		pt := pick()
		if _, err := pt.raw.WriteToIP(buf[:hdrLen+n], dst); err != nil {
			log.Printf("raw write (proto %d): %v", pt.proto, err)
		}
	}
}

// pickPaths probes every protocol in the list at once and returns up to max of those the
// server answers, in list order. If none answer (old single-protocol server, lost replies),
// it falls back to the first protocol so a working server is still tried.
func pickPaths(srv net.IP, protos []int, max int) []*path {
	dst := &net.IPAddr{IP: srv}
	probe := make([]byte, hdrLen)
	putHdr(probe, probeID, probePort)
	var all []*path
	for _, p := range protos {
		raw, err := net.ListenIP("ip4:"+strconv.Itoa(p), &net.IPAddr{IP: net.ParseIP(*bind)})
		if err != nil {
			log.Printf("probe proto %d: %v", p, err)
			continue
		}
		_ = raw.SetReadBuffer(4 << 20)
		_ = raw.SetWriteBuffer(4 << 20)
		all = append(all, &path{proto: p, raw: raw})
	}
	if len(all) == 0 {
		log.Fatal("raw socket: none could be opened (needs admin/root and -bind <NIC IPv4>)")
	}
	var wg sync.WaitGroup
	deadline := time.Now().Add(1500 * time.Millisecond)
	for _, pt := range all {
		wg.Add(1)
		go func(pt *path) {
			defer wg.Done()
			buf := make([]byte, 1500)
			_ = pt.raw.SetReadDeadline(deadline)
			for {
				n, from, err := pt.raw.ReadFromIP(buf)
				if err != nil {
					return
				}
				if from.IP.Equal(srv) && n >= hdrLen && binary.BigEndian.Uint16(buf[2:]) == probeAck {
					pt.lastRx.Store(time.Now().UnixNano())
					return
				}
			}
		}(pt)
	}
	for i := 0; i < 3; i++ {
		for _, pt := range all {
			_, _ = pt.raw.WriteToIP(probe, dst)
		}
		time.Sleep(120 * time.Millisecond)
	}
	wg.Wait()

	var ok []*path
	for _, pt := range all {
		_ = pt.raw.SetReadDeadline(time.Time{})
		if pt.lastRx.Load() != 0 && len(ok) < max {
			log.Printf("probe: proto %d works", pt.proto)
			ok = append(ok, pt)
			continue
		}
		if pt.lastRx.Load() == 0 {
			log.Printf("probe: proto %d no answer", pt.proto)
		}
		pt.raw.Close()
	}
	if len(ok) == 0 {
		log.Printf("probe: none answered, falling back to proto %d", all[0].proto)
		raw, err := net.ListenIP("ip4:"+strconv.Itoa(all[0].proto), &net.IPAddr{IP: net.ParseIP(*bind)})
		if err != nil {
			log.Fatalf("raw socket (proto %d): %v", all[0].proto, err)
		}
		_ = raw.SetReadBuffer(4 << 20)
		_ = raw.SetWriteBuffer(4 << 20)
		ok = []*path{{proto: all[0].proto, raw: raw}}
	}
	return ok
}

// ── Server ──────────────────────────────────────────────────────────────

type session struct {
	conn *net.UDPConn
	seen time.Time
	// Protocols the client used recently: replies are dealt out over them (striping).
	pmu    sync.Mutex
	protos map[int]time.Time
	rr     uint32
	// Destination address used in the UDP-Lite pseudo-header of replies (see csumDst()).
	csum atomic.Pointer[net.IP]
}

// ── UDP-Lite checksums, for clients that use a real kernel UDP-Lite socket ──
//
// A raw-socket client (Windows rawtun) ignores the checksum field. An Android app cannot open
// raw sockets, but it can open an ordinary UDP-Lite datagram socket (IP protocol 136), and
// then the phone's kernel verifies the checksum of everything we send back. The checksum
// covers a pseudo-header with both IP addresses, and NAT boxes come in two kinds:
//   - they understand UDP-Lite and fix the checksum when rewriting the address ("standard":
//     we compute it against the client's public address), or
//   - they rewrite only the IP header ("compensated": we compute it against the client's
//     private address, which the client reports, so it is valid after the rewrite).
// The client asks for both variants ("RTUNH"), sees which one its kernel accepts and tells
// us ("RTUNM"). Control packets travel to destination port probePort.

var localIPs sync.Map // client IP string -> our source IP toward it

func localIPFor(client net.IP) net.IP {
	if v, ok := localIPs.Load(client.String()); ok {
		return v.(net.IP)
	}
	ip := net.IPv4zero
	if c, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: client, Port: 9}); err == nil {
		ip = c.LocalAddr().(*net.UDPAddr).IP.To4()
		c.Close()
	}
	localIPs.Store(client.String(), ip)
	return ip
}

// seal writes the 8-byte header with a valid UDP-Lite checksum (coverage: header only).
// pkt is the whole datagram (header + payload); src/dst are the pseudo-header addresses.
// seal fills the 8-byte UDP-Lite header with FULL checksum coverage (the whole datagram),
// so a receiving kernel accepts it with the default UDPLITE_RECV_CSCOV of 0 (= full). Partial
// coverage (header only) needs the peer to lower its RECV_CSCOV, which not every stack honours
// for larger packets, so we just checksum everything.
func seal(pkt []byte, sport, dport uint16, src, dst net.IP) {
	binary.BigEndian.PutUint16(pkt[0:], sport)
	binary.BigEndian.PutUint16(pkt[2:], dport)
	// Full, explicit coverage: coverage field = total length, checksum over the whole datagram.
	// Partial coverage (header only) works for tiny control packets but a receiving kernel drops
	// larger partial-coverage datagrams, so cover everything.
	cov := len(pkt)
	if cov > 0xFFFF {
		cov = 0xFFFF
	}
	binary.BigEndian.PutUint16(pkt[4:], uint16(cov))
	pkt[6], pkt[7] = 0, 0
	var sum uint32
	add := func(b []byte) {
		for i := 0; i+1 < len(b); i += 2 {
			sum += uint32(b[i])<<8 | uint32(b[i+1])
		}
		if len(b)&1 == 1 {
			sum += uint32(b[len(b)-1]) << 8
		}
	}
	add(src.To4())
	add(dst.To4())
	sum += 136
	sum += uint32(len(pkt))
	add(pkt)
	for sum>>16 != 0 {
		sum = sum&0xFFFF + sum>>16
	}
	c := ^uint16(sum)
	if c == 0 {
		c = 0xFFFF
	}
	binary.BigEndian.PutUint16(pkt[6:], c)
}

func runServer(protos []int) {
	fwd, err := net.ResolveUDPAddr("udp4", *forward)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("server: proto %v -> %s", protos, fwd)

	var mu sync.Mutex
	sessions := map[string]*session{} // key: client IP + session id

	go func() { // expire idle sessions
		for range time.Tick(30 * time.Second) {
			mu.Lock()
			for k, s := range sessions {
				if time.Since(s.seen) > *idle {
					s.conn.Close()
					delete(sessions, k)
				}
			}
			mu.Unlock()
		}
	}()

	conns := map[int]*net.IPConn{}
	for _, p := range protos {
		network := "ip4:" + strconv.Itoa(p)
		raw, err := net.ListenIP(network, &net.IPAddr{IP: net.ParseIP(*bind)})
		if err != nil {
			log.Printf("listen %s (needs root): %v", network, err)
			continue
		}
		_ = raw.SetReadBuffer(4 << 20)
		_ = raw.SetWriteBuffer(4 << 20)
		conns[p] = raw
	}
	var wg sync.WaitGroup
	for p, raw := range conns {
		wg.Add(1)
		go func(p int, raw *net.IPConn) {
			defer wg.Done()
			serveProto(p, raw, conns, fwd, &mu, sessions)
		}(p, raw)
	}
	wg.Wait()
	log.Fatal("server: no raw socket could be opened")
}

// replyConn picks the raw socket for the next reply of a session: round-robin over the
// protocols the client sent on within the last 20 s (just the one for a single-path client).
func (s *session) replyConn(conns map[int]*net.IPConn, fallback *net.IPConn) *net.IPConn {
	s.pmu.Lock()
	defer s.pmu.Unlock()
	if len(s.protos) <= 1 {
		for p := range s.protos {
			if c := conns[p]; c != nil {
				return c
			}
		}
		return fallback
	}
	now := time.Now()
	var live []int
	for p, t := range s.protos {
		if now.Sub(t) < 20*time.Second {
			live = append(live, p)
		} else if now.Sub(t) > time.Minute {
			delete(s.protos, p)
		}
	}
	if len(live) == 0 {
		return fallback
	}
	sort.Ints(live)
	s.rr++
	if c := conns[live[s.rr%uint32(len(live))]]; c != nil {
		return c
	}
	return fallback
}

func (s *session) markProto(p int) {
	s.pmu.Lock()
	if s.protos == nil {
		s.protos = map[int]time.Time{}
	}
	s.protos[p] = time.Now()
	s.pmu.Unlock()
}

func serveProto(proto int, raw *net.IPConn, conns map[int]*net.IPConn, fwd *net.UDPAddr,
	mu *sync.Mutex, sessions map[string]*session) {
	network := "ip4:" + strconv.Itoa(proto)
	// Checksum mode chosen by a client before its session exists: key -> private IP.
	modes := map[string]net.IP{}
	buf := make([]byte, 65535)
	for {
		n, from, err := raw.ReadFromIP(buf)
		if err != nil {
			log.Printf("%s read: %v", network, err)
			return
		}
		if n < hdrLen {
			continue
		}
		client := append(net.IP(nil), from.IP.To4()...)
		id := binary.BigEndian.Uint16(buf[0:])
		dport := binary.BigEndian.Uint16(buf[2:])
		key := client.String() + "/" + strconv.Itoa(int(id))
		src := localIPFor(client)
		dst := &net.IPAddr{IP: client}
		body := buf[hdrLen:n]

		if *debug {
			head := n
			if head > 24 {
				head = 24
			}
			log.Printf("rx %s on %s n=%d sport=%d dport=%d hdr=% x", client, network, n, id, dport, buf[:head])
		}

		// Control packets from kernel-socket clients.
		if dport == probePort && len(body) >= 5 && string(body[:4]) == "RTUN" {
			switch body[4] {
			case 'H': // hello + private IPv4: answer with both checksum variants
				if len(body) < 9 {
					continue
				}
				priv := append(net.IP(nil), body[5:9]...)
				a := append(make([]byte, hdrLen), "RTUNA"...)
				seal(a, probePort, id, src, client)
				_, _ = raw.WriteToIP(a, dst)
				b := append(make([]byte, hdrLen), "RTUNB"...)
				seal(b, probePort, id, src, priv)
				_, _ = raw.WriteToIP(b, dst)
			case 'M': // mode: 0 standard, 1 compensated (+ private IPv4)
				if len(body) < 10 {
					continue
				}
				cs := client
				if body[5] == 1 {
					cs = append(net.IP(nil), body[6:10]...)
				}
				mu.Lock()
				modes[key] = cs
				if s := sessions[key]; s != nil {
					s.csum.Store(&cs)
				}
				mu.Unlock()
				k := append(make([]byte, hdrLen), "RTUNK"...)
				seal(k, probePort, id, src, cs)
				_, _ = raw.WriteToIP(k, dst)
				log.Printf("client %s on %s: checksum against %s", key, network, cs)
			}
			continue
		}
		// Liveness probe of raw-socket clients: answer on the same protocol.
		if id == probeID {
			ack := make([]byte, hdrLen)
			seal(ack, probePort, probeAck, src, client)
			_, _ = raw.WriteToIP(ack, dst)
			continue
		}
		mu.Lock()
		s := sessions[key]
		if s == nil {
			conn, err := net.DialUDP("udp4", nil, fwd)
			if err != nil {
				mu.Unlock()
				log.Printf("dial %s: %v", fwd, err)
				continue
			}
			_ = conn.SetReadBuffer(4 << 20)
			_ = conn.SetWriteBuffer(4 << 20)
			s = &session{conn: conn}
			s.markProto(proto)
			cs := client
			if m := modes[key]; m != nil {
				cs = m
			}
			s.csum.Store(&cs)
			sessions[key] = s
			log.Printf("new session %s on %s", key, network)
			go func(s *session, client net.IP, id uint16) { // VPN service -> client
				out := make([]byte, 65535)
				dst := &net.IPAddr{IP: client}
				src := localIPFor(client)
				for {
					m, err := s.conn.Read(out[hdrLen:])
					if err != nil {
						return
					}
					seal(out[:hdrLen+m], 443, id, src, *s.csum.Load())
					_, _ = raw.WriteToIP(out[:hdrLen+m], dst)
				}
			}(s, client, id)
		}
		s.seen = time.Now()
		mu.Unlock()
		s.markProto(proto)
		_, _ = s.conn.Write(body)
	}
}

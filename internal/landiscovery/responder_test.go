package landiscovery

import (
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func testService() service {
	return service{
		instance: "Silo",
		host:     "silo-deadbeef-123456",
		serverID: "deadbeef-0000-0000-0000-000000000000",
		port:     8080,
		ipv4:     true,
		ipv6:     true,
	}
}

func firstLocalIP(t *testing.T) (ifaceIndex int, localV4 net.IP, localV6 net.IP) {
	t.Helper()
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatalf("net.Interfaces: %v", err)
	}
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, ip := range ipsOf(addrs) {
			if ifaceIndex == 0 {
				ifaceIndex = iface.Index
			}
			if ip4 := ip.To4(); ip4 != nil && localV4 == nil {
				localV4 = ip4
			} else if ip.To4() == nil && localV6 == nil {
				localV6 = ip
			}
		}
	}
	if ifaceIndex == 0 || localV4 == nil {
		t.Fatal("expected at least one network interface with an IPv4 address")
	}
	return ifaceIndex, localV4, localV6
}

func foreignTestIPs(t *testing.T) (net.IP, net.IP) {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatalf("net.InterfaceAddrs: %v", err)
	}
	local := map[netip.Addr]bool{}
	for _, ip := range ipsOf(addrs) {
		if a, ok := netip.AddrFromSlice(ip); ok {
			local[a.Unmap()] = true
		}
	}
	candidates4 := []net.IP{net.IPv4(198, 51, 100, 1), net.IPv4(203, 0, 113, 1), net.IPv4(192, 0, 2, 1)}
	var foreign4 net.IP
	for _, ip := range candidates4 {
		if a, ok := netip.AddrFromSlice(ip); ok && !local[a.Unmap()] {
			foreign4 = ip.To4()
			break
		}
	}
	candidates6 := []net.IP{net.ParseIP("2001:db8::1"), net.ParseIP("2001:db8::2")}
	var foreign6 net.IP
	for _, ip := range candidates6 {
		if a, ok := netip.AddrFromSlice(ip); ok && !local[a.Unmap()] {
			foreign6 = ip
			break
		}
	}
	if foreign4 == nil || foreign6 == nil {
		t.Fatal("could not pick non-local test IPs")
	}
	return foreign4, foreign6
}

func packMsg(t *testing.T, msg *dns.Msg) []byte {
	t.Helper()
	msg.Compress = true
	b, err := msg.Pack()
	if err != nil {
		t.Fatalf("pack dns msg: %v", err)
	}
	return b
}

func newTestResponder(svc service, active bool) *responder {
	return &responder{
		svc:      svc,
		active:   active,
		served:   map[int]net.Interface{},
		members:  map[int]bool{},
		conflict: make(chan struct{}, 1),
		lastSent: map[sentKey]time.Time{},
		addrs:    map[int][]net.IP{},
	}
}

func drainConflict(r *responder) bool {
	select {
	case <-r.conflicts():
		return true
	default:
		return false
	}
}

func addressResponsePacket(t *testing.T, name string, ip net.IP, ttl uint32, count int) []byte {
	t.Helper()
	msg := responseMsg()
	msg.Answer = make([]dns.RR, count)
	for i := range count {
		msg.Answer[i] = &dns.A{Hdr: header(name, dns.TypeA, ttl, true), A: ip}
	}
	return packMsg(t, msg)
}

func TestHandleManyAddressRecords(t *testing.T) {
	ifIndex, localV4, localV6 := firstLocalIP(t)
	foreignV4, foreignV6 := foreignTestIPs(t)
	svc := testService()
	src := &net.UDPAddr{IP: localV4, Port: mdnsPort}

	const recordCount = 500

	// Build two packets of identical RR count: one has 1 matching A record + 499
	// unrelated A records; the other has 500 matching A records.
	controlMsg := responseMsg()
	controlMsg.Answer = make([]dns.RR, recordCount)
	controlMsg.Answer[0] = &dns.A{Hdr: header(svc.hostName(), dns.TypeA, hostTTL, true), A: localV4}
	for i := 1; i < recordCount; i++ {
		controlMsg.Answer[i] = &dns.A{Hdr: header("other.local.", dns.TypeA, hostTTL, true), A: localV4}
	}
	controlPacket := packMsg(t, controlMsg)
	floodPacket := addressResponsePacket(t, svc.hostName(), localV4, hostTTL, recordCount)
	goodbyePacket := addressResponsePacket(t, svc.hostName(), localV4, 0, recordCount)

	r := newTestResponder(svc, true)
	oneEnumAllocs := testing.AllocsPerRun(5, func() { _, _ = net.InterfaceAddrs() })
	if oneEnumAllocs < 1 {
		t.Fatalf("expected net.InterfaceAddrs to allocate, got %v", oneEnumAllocs)
	}

	controlAllocs := testing.AllocsPerRun(5, func() { r.handle(controlPacket, ifIndex, src, false, true) })
	floodAllocs := testing.AllocsPerRun(5, func() { r.handle(floodPacket, ifIndex, src, false, true) })
	goodbyeAllocs := testing.AllocsPerRun(5, func() { r.handle(goodbyePacket, ifIndex, src, false, true) })
	t.Logf("allocs: oneEnum=%v goodbye=%v control=%v flood=%v", oneEnumAllocs, goodbyeAllocs, controlAllocs, floodAllocs)
	if delta := floodAllocs - controlAllocs; delta >= oneEnumAllocs {
		t.Fatalf("handling %d local A records did extra interface enumerations: flood=%v control=%v delta=%v (one InterfaceAddrs=%v)",
			recordCount, floodAllocs, controlAllocs, delta, oneEnumAllocs)
	}
	if drainConflict(r) {
		t.Fatal("all-local A records should not signal a conflict")
	}
	if goodbyeAllocs >= controlAllocs {
		t.Fatalf("TTL=0 records should not enumerate interfaces lazily: goodbye=%v control=%v", goodbyeAllocs, controlAllocs)
	}

	// 499 local A records followed by 1 foreign A record must still signal conflict.
	foreignMsg := responseMsg()
	foreignMsg.Answer = make([]dns.RR, recordCount)
	for i := 0; i < recordCount-1; i++ {
		foreignMsg.Answer[i] = &dns.A{Hdr: header(svc.hostName(), dns.TypeA, hostTTL, true), A: localV4}
	}
	foreignMsg.Answer[recordCount-1] = &dns.A{Hdr: header(svc.hostName(), dns.TypeA, hostTTL, true), A: foreignV4}
	r.handle(packMsg(t, foreignMsg), ifIndex, src, false, true)
	if !drainConflict(r) {
		t.Fatal("expected foreign A record to signal a conflict")
	}

	// Local IPv6 (when present) must not conflict; foreign IPv6 must conflict.
	if localV6 != nil {
		v6Local := responseMsg()
		v6Local.Answer = []dns.RR{&dns.AAAA{Hdr: header(svc.hostName(), dns.TypeAAAA, hostTTL, true), AAAA: localV6}}
		r.handle(packMsg(t, v6Local), ifIndex, src, true, true)
		if drainConflict(r) {
			t.Fatal("local AAAA record should not signal a conflict")
		}
	}
	v6Foreign := responseMsg()
	v6Foreign.Answer = []dns.RR{&dns.AAAA{Hdr: header(svc.hostName(), dns.TypeAAAA, hostTTL, true), AAAA: foreignV6}}
	r.handle(packMsg(t, v6Foreign), ifIndex, src, true, true)
	if !drainConflict(r) {
		t.Fatal("expected foreign AAAA record to signal a conflict")
	}

	// While inactive (for example during initial probing), handle must not run
	// active conflict checks or signal a conflict.
	inactive := newTestResponder(svc, false)
	inactive.probing = svc
	inactive.probes = make(chan *dns.Msg, 16)
	inactiveAllocs := testing.AllocsPerRun(5, func() {
		inactive.handle(floodPacket, ifIndex, src, false, true)
		select {
		case <-inactive.probes:
		default:
		}
	})
	if inactiveAllocs >= controlAllocs {
		t.Fatalf("inactive responder should not enumerate interfaces in handle: inactive=%v control=%v",
			inactiveAllocs, controlAllocs)
	}
	if drainConflict(inactive) {
		t.Fatal("inactive responder must not signal active conflict")
	}
}

func TestProbeManyAddressRecords(t *testing.T) {
	_, localV4, _ := firstLocalIP(t)
	foreignV4, _ := foreignTestIPs(t)
	svc := testService()

	const recordCount = 500

	runProbeWithMsg := func(msg *dns.Msg) (probeResult, uint64) {
		r := newTestResponder(svc, false)
		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				r.mu.Lock()
				ch := r.probes
				r.mu.Unlock()
				if ch != nil {
					ch <- msg
					return
				}
				runtime.Gosched()
			}
		}()

		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		res, err := r.probe(t.Context(), svc)
		runtime.ReadMemStats(&after)
		<-done
		if err != nil {
			t.Fatalf("probe failed: %v", err)
		}
		return res, after.Mallocs - before.Mallocs
	}

	oneEnumAllocs := testing.AllocsPerRun(5, func() {
		_, _ = net.InterfaceAddrs()
	})

	// Include a foreign SRV so probe exits cleanly after one probeInterval (250ms).
	foreignSRV := &dns.SRV{
		Hdr:    header(svc.instanceName(), dns.TypeSRV, serviceTTL, true),
		Port:   uint16(svc.port),
		Target: "other-host.local.",
	}

	controlMsg := responseMsg()
	controlMsg.Answer = make([]dns.RR, recordCount+1)
	controlMsg.Answer[0] = &dns.A{Hdr: header(svc.hostName(), dns.TypeA, hostTTL, true), A: localV4}
	for i := 1; i < recordCount; i++ {
		controlMsg.Answer[i] = &dns.A{Hdr: header("other.local.", dns.TypeA, hostTTL, true), A: localV4}
	}
	controlMsg.Answer[recordCount] = foreignSRV

	floodMsg := responseMsg()
	floodMsg.Answer = make([]dns.RR, recordCount+1)
	for i := 0; i < recordCount; i++ {
		floodMsg.Answer[i] = &dns.A{Hdr: header(svc.hostName(), dns.TypeA, hostTTL, true), A: localV4}
	}
	floodMsg.Answer[recordCount] = foreignSRV

	// Warm up before measuring.
	resControl, controlMallocs := runProbeWithMsg(controlMsg)
	if !resControl.instanceTaken || resControl.hostTaken {
		t.Fatalf("unexpected control probe result: %+v", resControl)
	}

	resFlood, floodMallocs := runProbeWithMsg(floodMsg)
	if !resFlood.instanceTaken || resFlood.hostTaken {
		t.Fatalf("unexpected flood probe result: %+v", resFlood)
	}
	t.Logf("probe mallocs: oneEnum=%v control=%d flood=%d", oneEnumAllocs, controlMallocs, floodMallocs)

	// Allow modest runtime variance, while still catching per-record InterfaceAddrs
	// (which causes ~499 * oneEnumAllocs extra allocations on unfixed code).
	if floodMallocs > controlMallocs+uint64(10*oneEnumAllocs) {
		t.Fatalf("probe enumerated interfaces per address record: floodMallocs=%d controlMallocs=%d oneEnum=%v",
			floodMallocs, controlMallocs, oneEnumAllocs)
	}

	// A foreign A record during probe must mark hostTaken.
	foreignMsg := responseMsg()
	foreignMsg.Answer = []dns.RR{
		&dns.A{Hdr: header(svc.hostName(), dns.TypeA, hostTTL, true), A: foreignV4},
	}
	resForeign, _ := runProbeWithMsg(foreignMsg)
	if !resForeign.hostTaken || resForeign.instanceTaken {
		t.Fatalf("expected foreign host record to set hostTaken, got %+v", resForeign)
	}
}

func TestConflictsShortCircuitAndAccuracy(t *testing.T) {
	svc := testService()
	localIP := net.IPv4(192, 0, 2, 10)
	foreignIP := net.IPv4(192, 0, 2, 99)

	t.Run("stops after first foreign host and SRV conflict", func(t *testing.T) {
		msg := responseMsg()
		msg.Answer = append(msg.Answer,
			&dns.SRV{Hdr: header(svc.instanceName(), dns.TypeSRV, serviceTTL, true), Port: 9999, Target: "other.local."},
			&dns.A{Hdr: header(svc.hostName(), dns.TypeA, hostTTL, true), A: foreignIP},
		)
		for i := 0; i < 500; i++ {
			msg.Answer = append(msg.Answer, &dns.A{Hdr: header(svc.hostName(), dns.TypeA, hostTTL, true), A: localIP})
		}

		calls := 0
		inst, host := svc.conflicts(msg, func(ip net.IP) bool {
			calls++
			return ip.Equal(localIP)
		})
		if !inst || !host {
			t.Fatalf("expected (true, true), got (%v, %v)", inst, host)
		}
		if calls != 1 {
			t.Fatalf("expected isLocal to be called once before short-circuiting, got %d", calls)
		}
	})

	t.Run("skips goodbye and unrelated records without checking addresses", func(t *testing.T) {
		msg := responseMsg()
		for i := 0; i < 250; i++ {
			msg.Answer = append(msg.Answer,
				&dns.A{Hdr: header(svc.hostName(), dns.TypeA, 0, true), A: foreignIP},
				&dns.A{Hdr: header("other.local.", dns.TypeA, hostTTL, true), A: foreignIP},
			)
		}
		calls := 0
		inst, host := svc.conflicts(msg, func(net.IP) bool {
			calls++
			return false
		})
		if inst || host {
			t.Fatalf("expected (false, false), got (%v, %v)", inst, host)
		}
		if calls != 0 {
			t.Fatalf("expected 0 isLocal calls, got %d", calls)
		}
	})
}

func TestAnswerNoDuplicatesAndKnownAnswer(t *testing.T) {
	svc := testService()
	ips := []net.IP{net.IPv4(192, 0, 2, 10), net.ParseIP("2001:db8::10")}

	t.Run("repeated questions do not duplicate answers or extras", func(t *testing.T) {
		query := new(dns.Msg)
		for i := 0; i < 500; i++ {
			query.Question = append(query.Question,
				dns.Question{Name: serviceDomain, Qtype: dns.TypePTR, Qclass: dns.ClassINET},
				dns.Question{Name: servicesEnumerate, Qtype: dns.TypePTR, Qclass: dns.ClassINET},
				dns.Question{Name: svc.instanceName(), Qtype: dns.TypeANY, Qclass: dns.ClassINET},
				dns.Question{Name: svc.hostName(), Qtype: dns.TypeANY, Qclass: dns.ClassINET},
			)
		}

		resp := svc.answer(query, ips)
		if resp == nil {
			t.Fatal("expected non-nil response")
		}
		// 1 PTR + 1 enum PTR + 1 SRV + 1 TXT + 1 A + 1 AAAA = 6 unique answers, 0 extras.
		if len(resp.Answer) != 6 {
			t.Fatalf("expected 6 unique answers, got %d", len(resp.Answer))
		}
		seen := map[string]bool{}
		for _, rr := range resp.Answer {
			key := rr.String()
			if seen[key] {
				t.Fatalf("duplicate answer record: %s", key)
			}
			seen[key] = true
		}
		if len(resp.Extra) != 0 {
			t.Fatalf("expected 0 extras when all records are in Answer, got %d", len(resp.Extra))
		}
	})

	t.Run("many PTR questions with many known answers", func(t *testing.T) {
		query := new(dns.Msg)
		for i := 0; i < 500; i++ {
			query.Question = append(query.Question, dns.Question{Name: serviceDomain, Qtype: dns.TypePTR, Qclass: dns.ClassINET})
			query.Answer = append(query.Answer, &dns.PTR{
				Hdr: header(serviceDomain, dns.TypePTR, serviceTTL, false),
				Ptr: fmt.Sprintf("Other-%d.%s", i, serviceDomain),
			})
		}

		resp := svc.answer(query, ips)
		if resp == nil {
			t.Fatal("expected non-nil response when our PTR is not in known answers")
		}
		if len(resp.Answer) != 1 {
			t.Fatalf("expected 1 PTR answer, got %d", len(resp.Answer))
		}
		// SRV + TXT + A + AAAA = 4 extras.
		if len(resp.Extra) != 4 {
			t.Fatalf("expected 4 extra records, got %d", len(resp.Extra))
		}

		// Appending our own PTR with >= half TTL suppresses the answer (RFC 6762 §7.1).
		query.Answer = append(query.Answer, svc.ptr(serviceTTL/2))
		if suppressed := svc.answer(query, ips); suppressed != nil {
			t.Fatalf("expected known-answer suppression to return nil, got %d answers", len(suppressed.Answer))
		}
	})

	t.Run("partial address answer leaves other family in Extra", func(t *testing.T) {
		query := new(dns.Msg)
		query.Question = []dns.Question{
			{Name: serviceDomain, Qtype: dns.TypePTR, Qclass: dns.ClassINET},
			{Name: svc.hostName(), Qtype: dns.TypeA, Qclass: dns.ClassINET},
		}
		resp := svc.answer(query, ips)
		if resp == nil {
			t.Fatal("expected non-nil response")
		}
		if len(resp.Answer) != 2 {
			t.Fatalf("expected [PTR, A] in Answer, got %d", len(resp.Answer))
		}
		if len(resp.Extra) != 3 {
			t.Fatalf("expected [SRV, TXT, AAAA] in Extra, got %d", len(resp.Extra))
		}
	})
}

func TestLosesTiebreakManyRecords(t *testing.T) {
	svc := testService()

	// Identical own probe records must not lose the tiebreak.
	ownProbe := svc.probe([]net.IP{net.IPv4(192, 0, 2, 10)})
	if svc.losesTiebreak(ownProbe) {
		t.Fatal("identical own probe records must not lose tiebreak")
	}

	// Many authority records in one competing probe must pack each RR once, not O(N log N) times.
	query := new(dns.Msg)
	for i := 0; i < 500; i++ {
		query.Ns = append(query.Ns, &dns.TXT{
			Hdr: header(svc.instanceName(), dns.TypeTXT, serviceTTL, true),
			Txt: []string{fmt.Sprintf("v=%03d", (i*197)%500)},
		})
	}
	if !svc.losesTiebreak(query) {
		t.Fatal("expected competing TXT records with higher rdata/length to win tiebreak")
	}

	allocs := testing.AllocsPerRun(5, func() {
		_ = svc.losesTiebreak(query)
	})
	t.Logf("losesTiebreak allocs for 500 TXT records: %v", allocs)
	// Precomputing rdata once per RR uses ~1 alloc per RR (~510 total);
	// packing inside sort.Slice's comparator uses O(N log N) (~9,000+ allocs).
	if allocs > 2000 {
		t.Fatalf("losesTiebreak allocated too many objects for 500 records: %v", allocs)
	}
}

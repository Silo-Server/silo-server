package landiscovery

import (
	"fmt"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/miekg/dns"
)

var (
	local4   = net.IPv4(192, 0, 2, 10)
	local6   = net.ParseIP("2001:db8::10")
	foreign4 = net.IPv4(198, 51, 100, 1)
	foreign6 = net.ParseIP("2001:db8::99")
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

// fakeAddrs stands in for the machine's interface addresses and counts how
// often they are listed.
type fakeAddrs struct {
	ips   []net.IP
	calls int
}

func useFakeAddrs(t *testing.T, ips ...net.IP) *fakeAddrs {
	t.Helper()
	f := &fakeAddrs{ips: ips}
	prev := interfaceAddrs
	interfaceAddrs = func() ([]net.Addr, error) {
		f.calls++
		out := make([]net.Addr, len(f.ips))
		for i, ip := range f.ips {
			out[i] = &net.IPNet{IP: ip}
		}
		return out, nil
	}
	t.Cleanup(func() { interfaceAddrs = prev })
	return f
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

// hostRecords returns n address records claiming svc's host name for ip.
func hostRecords(svc service, ip net.IP, ttl uint32, n int) []dns.RR {
	out := make([]dns.RR, n)
	for i := range out {
		if ip.To4() != nil {
			out[i] = &dns.A{Hdr: header(svc.hostName(), dns.TypeA, ttl, true), A: ip}
		} else {
			out[i] = &dns.AAAA{Hdr: header(svc.hostName(), dns.TypeAAAA, ttl, true), AAAA: ip}
		}
	}
	return out
}

func responseWith(records ...[]dns.RR) *dns.Msg {
	msg := responseMsg()
	for _, rrs := range records {
		msg.Answer = append(msg.Answer, rrs...)
	}
	return msg
}

func TestHandleListsAddressesOncePerMessage(t *testing.T) {
	svc := testService()
	src := &net.UDPAddr{IP: foreign4, Port: mdnsPort}
	cases := []struct {
		name         string
		active       bool
		msg          *dns.Msg
		wantListings int
		wantConflict bool
	}{
		{"many local A records", true, responseWith(hostRecords(svc, local4, hostTTL, 500)), 1, false},
		{"goodbyes", true, responseWith(hostRecords(svc, local4, 0, 500)), 0, false},
		{"foreign A after local ones", true, responseWith(hostRecords(svc, local4, hostTTL, 499), hostRecords(svc, foreign4, hostTTL, 1)), 1, true},
		{"local AAAA", true, responseWith(hostRecords(svc, local6, hostTTL, 1)), 1, false},
		{"foreign AAAA", true, responseWith(hostRecords(svc, foreign6, hostTTL, 1)), 1, true},
		{"inactive while probing", false, responseWith(hostRecords(svc, foreign4, hostTTL, 500)), 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			addrs := useFakeAddrs(t, local4, local6)
			r := newTestResponder(svc, tc.active)
			if !tc.active {
				r.probing, r.probes = svc, make(chan *dns.Msg, 1)
			}
			r.handle(packMsg(t, tc.msg), 0, src, false, true)
			if addrs.calls != tc.wantListings {
				t.Errorf("listed interface addresses %d times, want %d", addrs.calls, tc.wantListings)
			}
			if got := drainConflict(r); got != tc.wantConflict {
				t.Errorf("conflict = %v, want %v", got, tc.wantConflict)
			}
		})
	}
}

func TestProbeListsAddressesPerMessage(t *testing.T) {
	svc := testService()
	synctest.Test(t, func(t *testing.T) {
		addrs := useFakeAddrs(t, local4)
		r := newTestResponder(svc, false)
		var res probeResult
		done := make(chan struct{})
		go func() {
			defer close(done)
			res, _ = r.probe(t.Context(), svc)
		}()
		synctest.Wait()
		r.mu.Lock()
		probes := r.probes
		r.mu.Unlock()

		// Our own records looped back, many per message, then again after an
		// address was added within the same probe round.
		probes <- responseWith(hostRecords(svc, local4, hostTTL, 500))
		synctest.Wait()
		addrs.ips = append(addrs.ips, local6)
		probes <- responseWith(hostRecords(svc, local4, hostTTL, 250), hostRecords(svc, local6, hostTTL, 250))
		<-done

		if addrs.calls != 2 {
			t.Errorf("listed interface addresses %d times for 2 messages, want 2", addrs.calls)
		}
		if res.hostTaken {
			t.Error("our own address records were taken for another host's")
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

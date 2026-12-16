package directconn

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// setterCall is one list the announcer handed the engine, and when.
type setterCall struct {
	at   time.Time
	list []netip.AddrPort
}

// recordingSetter records every list; each test asserts on the calls.
type recordingSetter struct {
	mu    sync.Mutex
	calls []setterCall
}

func (r *recordingSetter) SetAdvertisedEndpoints(list []netip.AddrPort) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, setterCall{at: time.Now(), list: slices.Clone(list)})
	return nil
}

func (r *recordingSetter) snapshot() []setterCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

// last is the list of the latest call.
func (r *recordingSetter) last(t *testing.T) []netip.AddrPort {
	t.Helper()
	calls := r.snapshot()
	if len(calls) == 0 {
		t.Fatal("the setter was never called")
	}
	return calls[len(calls)-1].list
}

// scriptedResolver answers each lookup through answer and records the names.
type scriptedResolver struct {
	answer  func(ctx context.Context, name string) ([]netip.Addr, error)
	mu      sync.Mutex
	lookups []string
}

func (r *scriptedResolver) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	if network != "ip" {
		return nil, errors.New("the announcer must look up both families with network ip")
	}
	r.mu.Lock()
	r.lookups = append(r.lookups, host)
	r.mu.Unlock()
	return r.answer(ctx, host)
}

func (r *scriptedResolver) names() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.lookups)
}

// stateRecord is one Warn record about a name's state, read from attributes only.
type stateRecord struct{ name, state string }

// recordHandler captures the announcer's Warn records.
type recordHandler struct {
	mu      sync.Mutex
	records []stateRecord
	levels  []slog.Level
}

func (h *recordHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *recordHandler) Handle(_ context.Context, r slog.Record) error {
	var rec stateRecord
	r.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "name":
			rec.name = a.Value.String()
		case "state":
			rec.state = a.Value.String()
		}
		return true
	})
	if rec.state == "" {
		return nil
	}
	h.mu.Lock()
	h.records = append(h.records, rec)
	h.levels = append(h.levels, r.Level)
	h.mu.Unlock()
	return nil
}
func (h *recordHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordHandler) WithGroup(string) slog.Handler      { return h }

func (h *recordHandler) snapshot() []stateRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, level := range h.levels {
		if level != slog.LevelWarn {
			panic("the announcer logged a state change below Warn")
		}
	}
	return slices.Clone(h.records)
}

// count is how many records name a state.
func (h *recordHandler) count(state string) int {
	n := 0
	for _, r := range h.snapshot() {
		if r.state == state {
			n++
		}
	}
	return n
}

type announceRig struct {
	setter   *recordingSetter
	resolver *scriptedResolver
	logs     *recordHandler
	a        *announcer
	start    time.Time
}

func newAnnounceRig(answer func(ctx context.Context, name string) ([]netip.Addr, error)) *announceRig {
	r := &announceRig{setter: &recordingSetter{}, resolver: &scriptedResolver{answer: answer}, logs: &recordHandler{}, start: time.Now()}
	r.a = newAnnouncer(r.setter, r.resolver, time.Now, slog.New(r.logs))
	return r
}

// at sleeps, in the bubble's fake time, to d after the rig was created.
func (r *announceRig) at(d time.Duration) {
	time.Sleep(time.Until(r.start.Add(d))) //nolint:forbidigo // Fake clock inside the synctest bubble: no wall time passes.
	synctest.Wait()
}

func addrs(list ...string) []netip.Addr {
	out := make([]netip.Addr, len(list))
	for i, s := range list {
		out[i] = netip.MustParseAddr(s)
	}
	return out
}

func addrPorts(list ...string) []netip.AddrPort {
	out := make([]netip.AddrPort, len(list))
	for i, s := range list {
		out[i] = netip.MustParseAddrPort(s)
	}
	return out
}

func answerWith(m map[string][]netip.Addr) func(context.Context, string) ([]netip.Addr, error) {
	return func(_ context.Context, name string) ([]netip.Addr, error) {
		if a, ok := m[name]; ok {
			return a, nil
		}
		return nil, errors.New("no such host")
	}
}

func TestAnnouncerAppliesLiteralsThenNames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rig := newAnnounceRig(answerWith(map[string][]netip.Addr{"home.example.net": addrs("198.51.100.4")}))
		rig.a.start(t.Context(), "home.example.net:51820,203.0.113.7:50000")
		defer rig.a.stop()
		synctest.Wait()
		calls := rig.setter.snapshot()
		want := [][]netip.AddrPort{addrPorts("203.0.113.7:50000"), addrPorts("203.0.113.7:50000", "198.51.100.4:51820")}
		if len(calls) != len(want) {
			t.Fatalf("setter calls = %v, want %v", calls, want)
		}
		for i := range want {
			if !slices.Equal(calls[i].list, want[i]) {
				t.Fatalf("setter call %d = %v, want %v", i, calls[i].list, want[i])
			}
		}
	})
}

func TestAnnouncerListChangeCancelsThePass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var ended atomic.Bool
		rig := newAnnounceRig(func(ctx context.Context, name string) ([]netip.Addr, error) {
			<-ctx.Done()
			ended.Store(true)
			<-release
			return addrs("198.51.100.9"), nil
		})
		rig.a.start(t.Context(), "old.example.net:51820")
		defer rig.a.stop()
		synctest.Wait()
		if ended.Load() {
			t.Fatal("the lookup's context ended before the list changed")
		}
		rig.a.update("203.0.113.7:50000")
		synctest.Wait()
		if !ended.Load() {
			t.Fatal("the blocked lookup's context did not end when the list changed")
		}
		if got, want := rig.setter.last(t), addrPorts("203.0.113.7:50000"); !slices.Equal(got, want) {
			t.Fatalf("setter list after the change, with the old lookup still blocked = %v, want %v", got, want)
		}
		close(release)
		synctest.Wait()
		for _, call := range rig.setter.snapshot() {
			if slices.Contains(call.list, netip.MustParseAddrPort("198.51.100.9:51820")) {
				t.Fatalf("a setter call holds the canceled pass's answer: %v", call.list)
			}
		}
	})
}

func TestAnnouncerBudgetKeepsCompletedLookups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rig := newAnnounceRig(func(ctx context.Context, name string) ([]netip.Addr, error) {
			switch name {
			case "a.example.net":
				return addrs("198.51.100.1"), nil
			case "b.example.net":
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return addrs("198.51.100.3"), nil
		})
		rig.a.start(t.Context(), "a.example.net:1,b.example.net:1,c.example.net:1")
		defer rig.a.stop()
		rig.at(11 * time.Second)
		if got, want := rig.setter.last(t), addrPorts("198.51.100.1:1", "198.51.100.3:1"); !slices.Equal(got, want) {
			t.Fatalf("pass-end setter list = %v, want a's and c's answers %v: a lookup that hangs costs the other names nothing", got, want)
		}
		got := rig.resolver.names()
		slices.Sort(got)
		if want := []string{"a.example.net", "b.example.net", "c.example.net"}; !slices.Equal(got, want) {
			t.Fatalf("lookups = %v, want %v: every name is tried in each pass", got, want)
		}
		want := []stateRecord{{"b.example.net", nameDropped}}
		if got := rig.logs.snapshot(); !slices.Equal(got, want) {
			t.Fatalf("Warn records = %v, want %v: a new name that fails logs dropped, and the names that answered log nothing", got, want)
		}
	})
}

func TestAnnouncerKeepsLastGoodAnswersForAnHour(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var rig *announceRig
		rig = newAnnounceRig(func(context.Context, string) ([]netip.Addr, error) {
			since := time.Since(rig.start)
			if since < 5*time.Minute || since >= 65*time.Minute {
				return addrs("198.51.100.4"), nil
			}
			return nil, errors.New("lookup failed")
		})
		answer := netip.MustParseAddrPort("198.51.100.4:51820")
		rig.a.start(t.Context(), "home.example.net:51820")
		defer rig.a.stop()
		rig.at(10 * time.Minute)
		if !slices.Contains(rig.setter.last(t), answer) || rig.logs.count(nameFailing) != 1 {
			t.Fatalf("at 10 min: list %v, failing records %d; want the answer kept and one failing record", rig.setter.last(t), rig.logs.count(nameFailing))
		}
		rig.at(55*time.Minute + time.Second)
		if !slices.Contains(rig.setter.last(t), answer) {
			t.Fatalf("the 55 min pass dropped the answer: %v", rig.setter.last(t))
		}
		if got := rig.logs.snapshot(); len(got) != 1 || got[0] != (stateRecord{"home.example.net", nameFailing}) {
			t.Fatalf("Warn records through 55 min = %v, want one failing record at 5 min and none from 10 to 55 min", got)
		}
		rig.at(60*time.Minute + time.Second)
		if len(rig.setter.last(t)) != 0 {
			t.Fatalf("the 60 min pass start kept the answer: %v", rig.setter.last(t))
		}
		if rig.logs.count(nameDropped) != 1 {
			t.Fatalf("dropped records after 60 min = %d, want 1", rig.logs.count(nameDropped))
		}
		rig.at(65*time.Minute + time.Second)
		if !slices.Contains(rig.setter.last(t), answer) || rig.logs.count(nameResolving) != 1 {
			t.Fatalf("at 65 min: list %v, resolving records %d; want the answer back and one resolving record", rig.setter.last(t), rig.logs.count(nameResolving))
		}
		if got := len(rig.logs.snapshot()); got != 3 {
			t.Fatalf("Warn records = %v, want failing, dropped and resolving only", rig.logs.snapshot())
		}
	})
}

func TestAnnouncerAgeRuleHoldsUnderStalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var rig *announceRig
		rig = newAnnounceRig(func(ctx context.Context, _ string) ([]netip.Addr, error) {
			if time.Since(rig.start) < time.Minute {
				return addrs("198.51.100.4"), nil
			}
			<-ctx.Done()
			return nil, ctx.Err()
		})
		answer := netip.MustParseAddrPort("198.51.100.4:51820")
		lists := []string{"home.example.net:51820,203.0.113.7:50000", "home.example.net:51820,203.0.113.8:50000"}
		rig.a.start(t.Context(), lists[0])
		defer rig.a.stop()
		// The list changes every 2 minutes with the name kept, past the hour.
		for i := 1; time.Since(rig.start) < 70*time.Minute; i++ {
			rig.at(time.Duration(2*i) * time.Minute)
			rig.a.update(lists[i%2])
			synctest.Wait()
		}
		late := 0
		for _, call := range rig.setter.snapshot() {
			if call.at.Sub(rig.start) < 60*time.Minute {
				continue
			}
			late++
			if slices.Contains(call.list, answer) {
				t.Fatalf("the call at %v holds an answer last got at 0 min: %v", call.at.Sub(rig.start), call.list)
			}
		}
		if late == 0 {
			t.Fatal("no setter call at or after 60 min; the check proves nothing")
		}
	})
}

func TestAnnouncerBoundsAndOrdersCandidates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rig := newAnnounceRig(answerWith(map[string][]netip.Addr{
			"home.example.net":  addrs("198.51.100.9", "2001:db8::9", "203.0.113.7", "2001:db8::2", "198.51.100.2", "2001:db8::5", "198.51.100.5", "2001:db8::1", "2001:db8::8", "2001:db8::3"),
			"other.example.net": addrs("192.0.2.4", "2001:db8:1::4", "192.0.2.3", "2001:db8:1::3", "192.0.2.9", "2001:db8:1::9", "192.0.2.1", "2001:db8:1::1", "2001:db8:1::2", "2001:db8:1::5"),
		}))
		rig.a.start(t.Context(), "home.example.net:51820,203.0.113.7:51820,home.example.net:51821,[2001:db8::7]:50000,other.example.net:40000")
		defer rig.a.stop()
		synctest.Wait()
		lookups := rig.resolver.names()
		slices.Sort(lookups)
		if got, want := lookups, []string{"home.example.net", "other.example.net"}; !slices.Equal(got, want) {
			t.Fatalf("lookups = %v, want one per distinct name %v", got, want)
		}
		// The two literals; then the first name's answers on its first port, IPv4
		// then IPv6, each sorted, with the answer that duplicates the literal
		// dropped; then the same on its second port; cut at 16.
		want := addrPorts(
			"203.0.113.7:51820", "[2001:db8::7]:50000",
			"198.51.100.2:51820", "198.51.100.5:51820", "198.51.100.9:51820",
			"[2001:db8::1]:51820", "[2001:db8::2]:51820", "[2001:db8::3]:51820", "[2001:db8::5]:51820", "[2001:db8::8]:51820", "[2001:db8::9]:51820",
			"198.51.100.2:51821", "198.51.100.5:51821", "198.51.100.9:51821", "203.0.113.7:51821",
			"[2001:db8::1]:51821",
		)
		if got := rig.setter.last(t); !slices.Equal(got, want) {
			t.Fatalf("setter list = %v\nwant       %v", got, want)
		}
	})
}

func TestAnnouncerDropsUnusableAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rig := newAnnounceRig(answerWith(map[string][]netip.Addr{
			"bad.example.net":  addrs("127.0.0.1", "0.0.0.0", "::", "fe80::1"),
			"good.example.net": addrs("127.0.0.1", "198.51.100.4"),
		}))
		rig.a.start(t.Context(), "bad.example.net:1,good.example.net:1")
		defer rig.a.stop()
		synctest.Wait()
		for _, call := range rig.setter.snapshot() {
			for _, ap := range call.list {
				if a := ap.Addr(); a.IsLoopback() || a.IsUnspecified() || a.IsLinkLocalUnicast() {
					t.Fatalf("an unusable answer reached the setter: %v", call.list)
				}
			}
		}
		if got, want := rig.setter.last(t), addrPorts("198.51.100.4:1"); !slices.Equal(got, want) {
			t.Fatalf("setter list = %v, want only the usable answer %v", got, want)
		}
		if got, want := rig.logs.snapshot(), []stateRecord{{"bad.example.net", nameDropped}}; !slices.Equal(got, want) {
			t.Fatalf("Warn records = %v, want %v: a name with no usable answer is a failed lookup", got, want)
		}
	})
}

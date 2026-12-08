package directconn

import (
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/darthShadow/shunpike/coordination/protocol"
	"github.com/darthShadow/shunpike/engine"
)

func liveAt(endpoint string, at time.Time) engine.LiveConfirmation {
	return engine.LiveConfirmation{Peer: protocol.NodeKey{0xD1}, Endpoint: netip.MustParseAddrPort(endpoint), LastPong: at}
}

// The classifier counts a device only when it is outside this server's
// networks. The writer confirmed in the standard library (net/netip, Addr
// IsGlobalUnicast and IsPrivate) that the documentation ranges used here pass:
// IsPrivate covers only RFC 1918 and RFC 4193, and IsGlobalUnicast excludes only
// unspecified, loopback, multicast, link-local and IPv4 broadcast addresses.
func TestOutsideSampleClassifier(t *testing.T) {
	t1 := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	stun := addrPorts("203.0.113.5:41641", "[2001:db8:ffff::5]:41641")
	lan := []netip.Prefix{netip.MustParsePrefix("192.0.2.0/25"), netip.MustParsePrefix("2001:db8:1::/64")}
	for _, tc := range []struct {
		name      string
		live      []engine.LiveConfirmation
		prefixes  []netip.Prefix
		prefixErr error
		stun      []netip.AddrPort
		want      time.Time
	}{
		{name: "an IPv4 global address counts", live: []engine.LiveConfirmation{liveAt("192.0.2.200:5000", t1)}, stun: stun, want: t1},
		{name: "an IPv6 global address counts", live: []engine.LiveConfirmation{liveAt("[2001:db8:2::40]:5000", t1)}, stun: stun, want: t1},
		{name: "an IPv4-mapped IPv6 address counts as IPv4", live: []engine.LiveConfirmation{liveAt("[::ffff:192.0.2.200]:5000", t1)}, stun: stun, want: t1},
		{name: "the latest counted pong wins", live: []engine.LiveConfirmation{liveAt("192.0.2.200:5000", t1), liveAt("[2001:db8:2::40]:5000", t2), liveAt("10.0.0.5:5000", t2.Add(time.Hour))}, stun: stun, want: t2},
		{name: "RFC 1918", live: []engine.LiveConfirmation{liveAt("10.0.0.5:5000", t1)}, stun: stun},
		{name: "carrier-grade NAT", live: []engine.LiveConfirmation{liveAt("100.64.1.2:5000", t1)}, stun: stun},
		{name: "unique local", live: []engine.LiveConfirmation{liveAt("[fd00::5]:5000", t1)}, stun: stun},
		{name: "IPv4 link-local", live: []engine.LiveConfirmation{liveAt("169.254.1.1:5000", t1)}, stun: stun},
		{name: "IPv6 link-local", live: []engine.LiveConfirmation{liveAt("[fe80::5]:5000", t1)}, stun: stun},
		{name: "loopback", live: []engine.LiveConfirmation{liveAt("127.0.0.1:5000", t1)}, stun: stun},
		{name: "an address inside an interface prefix", live: []engine.LiveConfirmation{liveAt("192.0.2.9:5000", t1)}, prefixes: lan, stun: stun},
		{name: "an IPv6 address inside an interface prefix", live: []engine.LiveConfirmation{liveAt("[2001:db8:1::40]:5000", t1)}, prefixes: lan, stun: stun},
		{name: "an address equal to a STUN endpoint's address", live: []engine.LiveConfirmation{liveAt("203.0.113.5:6000", t1)}, stun: stun},
		{name: "an IPv6 address equal to a STUN endpoint's address", live: []engine.LiveConfirmation{liveAt("[2001:db8:ffff::5]:6000", t1)}, stun: stun},
		{name: "no STUN endpoints", live: []engine.LiveConfirmation{liveAt("192.0.2.200:5000", t1)}},
		{name: "an interface read error", live: []engine.LiveConfirmation{liveAt("192.0.2.200:5000", t1)}, prefixErr: errTestInterfaces, stun: stun},
		{name: "no live confirmation", stun: stun},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := latestOutside(tc.live, tc.prefixes, tc.prefixErr, tc.stun); !got.Equal(tc.want) {
				t.Fatalf("latestOutside = %v, want %v", got, tc.want)
			}
		})
	}
}

var errTestInterfaces = errors.New("interface read failed")

// reachabilityFixture is the lifecycle fixture with a coordination service
// attached, as the replica that runs the engine, so the events worker reads live
// confirmations. A lease name puts the Redis lease in front of the first start.
func reachabilityFixture(t *testing.T, name string) *lifecycleFixture {
	t.Helper()
	f := newLifecycleFixture(t, name)
	coord, err := NewCoordination(CoordinationConfig{Store: newMemoryStore(), AuthSecret: testAuthSecret, Clock: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	f.svc.SetCoordination(coord)
	t.Cleanup(func() { _ = coord.Close() })
	return f
}

func reachabilityRow(t *testing.T, f *lifecycleFixture, refresh bool) Feature {
	t.Helper()
	status, err := f.svc.Status(t.Context(), refresh)
	if err != nil {
		t.Fatal(err)
	}
	return feature(t, status.Features, "reachability")
}

func wantRow(t *testing.T, step string, got Feature, state, reason, detail string, observed time.Time) {
	t.Helper()
	if got.State != state || got.Reason != reason || got.Detail != detail || !got.ObservedAt.Equal(observed) {
		t.Fatalf("%s: row = %s/%s detail %q observed %v; want %s/%s detail %q observed %v", step, got.State, got.Reason, got.Detail, got.ObservedAt, state, reason, detail, observed)
	}
}

// wantCandidates checks the status's endpoint candidates against a literal
// list; a nil want means the status shows none.
func wantCandidates(t *testing.T, step string, f *lifecycleFixture, want []EndpointCandidate) {
	t.Helper()
	status, err := f.svc.Status(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	got := status.EndpointCandidates
	if (got == nil) != (want == nil) || !slices.Equal(got, want) {
		t.Fatalf("%s: endpoint candidates = %+v (nil %t), want %+v (nil %t)", step, got, got == nil, want, want == nil)
	}
}

// lastReachabilityLog is the state field of the latest logged reachability row.
func lastReachabilityLog(t *testing.T, logs string) string {
	t.Helper()
	var line string
	for _, l := range strings.Split(logs, "\n") {
		if strings.Contains(l, "feature=reachability") {
			line = l
		}
	}
	if line == "" {
		t.Fatalf("no reachability row was logged:\n%s", logs)
	}
	for _, field := range strings.Fields(line) {
		if v, ok := strings.CutPrefix(field, "state="); ok {
			return v
		}
	}
	t.Fatalf("no state in the logged row %q", line)
	return ""
}

func TestReachabilityRow(t *testing.T) {
	stun := addrPorts("203.0.113.5:41641")
	const stunDetail = "203.0.113.5:41641"
	t.Run("direct off keeps the probe's row", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newLifecycleFixture(t, "disabled")
			defer f.cleanup()
			f.apply()
			wantRow(t, "direct off", reachabilityRow(t, f, false), "off", "disabled", "", time.Time{})
			wantCandidates(t, "direct off", f, nil)
		})
	})
	t.Run("no engine here", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newLifecycleFixture(t, "lease loss")
			defer f.cleanup()
			f.apply() // the fresh grant holds the engine off
			wantRow(t, "no current engine", reachabilityRow(t, f, false), "unknown", "not_measured", "", time.Time{})
			wantCandidates(t, "no current engine", f, nil)
		})
	})
	t.Run("sample, boundary and restart", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := reachabilityFixture(t, "enabled")
			defer f.cleanup()
			f.apply()
			f.initial()
			eng := f.engines[0]
			eng.setObserved(stun, nil)
			synctest.Wait()
			wantRow(t, "no outside sample", reachabilityRow(t, f, false), "unknown", "not_measured", stunDetail, time.Time{})
			wantCandidates(t, "before the engine's first list", f, nil)
			eng.setEndpoints([]engine.Endpoint{
				{Addr: netip.MustParseAddrPort("198.51.100.7:51820"), Source: engine.SourceAdvertised},
				{Addr: netip.MustParseAddrPort("203.0.113.5:41641"), Source: engine.SourceSTUN},
				{Addr: netip.MustParseAddrPort("[2001:db8::9]:41641"), Source: engine.EndpointSource(99)},
			})
			synctest.Wait()
			wantCandidates(t, "after the engine's list", f, []EndpointCandidate{
				{Endpoint: "198.51.100.7:51820", Source: "announced"},
				{Endpoint: "203.0.113.5:41641", Source: "stun"},
				{Endpoint: "[2001:db8::9]:41641", Source: "unknown"},
			})
			at := time.Now()
			eng.setObserved(stun, []engine.LiveConfirmation{liveAt("192.0.2.200:5000", at)})
			synctest.Wait()
			wantRow(t, "outside sample", reachabilityRow(t, f, false), "on", "", stunDetail, at)
			// The device goes quiet; the estimate keeps its last sample.
			eng.setObserved(stun, nil)
			synctest.Wait()
			time.Sleep(7 * 24 * time.Hour) //nolint:forbidigo // Fake clock inside the synctest bubble: no wall time passes.
			synctest.Wait()
			wantRow(t, "exactly 7 days", reachabilityRow(t, f, false), "on", "", stunDetail, at)
			time.Sleep(time.Millisecond) //nolint:forbidigo // Fake clock inside the synctest bubble: no wall time passes.
			synctest.Wait()
			wantRow(t, "7 days and 1 ms", reachabilityRow(t, f, false), "unknown", "no_outside_peer", stunDetail, at)
			// A settings restart starts a new engine and a new record.
			f.store.set("direct_connections.stun_servers", "198.51.100.1:3478")
			f.apply()
			if len(f.engines) != 2 {
				t.Fatalf("engines = %d, want a restart", len(f.engines))
			}
			wantRow(t, "after a restart", reachabilityRow(t, f, false), "unknown", "not_measured", "", time.Time{})
			wantCandidates(t, "after a restart", f, nil)
			f.engines[1].setEndpoints([]engine.Endpoint{{Addr: netip.MustParseAddrPort("192.0.2.44:41641"), Source: engine.SourceLocal}})
			synctest.Wait()
			wantCandidates(t, "the new engine's list", f, []EndpointCandidate{{Endpoint: "192.0.2.44:41641", Source: "local"}})
		})
	})
	t.Run("a closed grant fence", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := reachabilityFixture(t, "lease loss")
			defer f.cleanup()
			f.apply()
			f.advance(engineLeaseTTL)
			f.initial()
			at := time.Now()
			f.engines[0].setObserved(stun, []engine.LiveConfirmation{liveAt("192.0.2.200:5000", at)})
			synctest.Wait()
			wantRow(t, "grant open", reachabilityRow(t, f, false), "on", "", stunDetail, at)
			f.engines[0].setEndpoints([]engine.Endpoint{{Addr: netip.MustParseAddrPort("203.0.113.5:41641"), Source: engine.SourceSTUN}})
			synctest.Wait()
			wantCandidates(t, "grant open", f, []EndpointCandidate{{Endpoint: "203.0.113.5:41641", Source: "stun"}})
			// A new grant ends the engine's: the fence closes before the lifecycle
			// has torn the engine down.
			m := f.svc.replica
			m.mu.Lock()
			m.grant++
			m.mu.Unlock()
			wantRow(t, "grant changed", reachabilityRow(t, f, false), "unknown", "not_measured", "", time.Time{})
			wantCandidates(t, "grant changed", f, nil)
		})
	})
	t.Run("the check's log shows the projected row", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := reachabilityFixture(t, "enabled")
			defer f.cleanup()
			f.apply()
			f.initial()
			f.engines[0].setObserved(stun, []engine.LiveConfirmation{liveAt("192.0.2.200:5000", time.Now())})
			synctest.Wait()
			reachabilityRow(t, f, true) // a new check logs its rows
			if got := lastReachabilityLog(t, f.logs.String()); got != "on" {
				t.Fatalf("the check logged reachability %q, want on", got)
			}
		})
	})
	t.Run("the replica's log shows the projected row", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := reachabilityFixture(t, "lease loss")
			defer f.cleanup()
			f.apply()
			f.advance(engineLeaseTTL)
			f.initial()
			f.engines[0].setObserved(stun, []engine.LiveConfirmation{liveAt("192.0.2.200:5000", time.Now())})
			synctest.Wait()
			f.advance(censusInterval) // the next lease update wakes the replica's log
			if got := lastReachabilityLog(t, f.logs.String()); got != "on" {
				t.Fatalf("the replica logged reachability %q, want on", got)
			}
		})
	})
}

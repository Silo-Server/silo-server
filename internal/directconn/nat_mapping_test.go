package directconn

import (
	"context"
	"log/slog"
	"net/netip"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/darthShadow/shunpike/engine"
)

// probeFixture's probe gets an IPv4 reply on a socket of its own and reports
// varies as its mapping verdict. Behind a router that keeps the engine's port
// for every destination but maps other ports per destination, as in #6135, the
// probe reports a mapping that varies while the engine's socket, the one
// devices use, has one public endpoint.
func probeFixture(t *testing.T, name string, varies engine.Tri) *lifecycleFixture {
	t.Helper()
	f := reachabilityFixture(t, name)
	f.svc.cfg.NAT = func(context.Context, *slog.Logger, []string) (engine.NATReport, error) {
		return engine.NATReport{
			UDP: true, IPv4Probed: true, IPv4Reply: true, HasIPv4Address: true,
			GlobalIPv4:          netip.MustParseAddrPort("203.0.113.5:45513"),
			MappingVariesByDest: varies,
		}, nil
	}
	return f
}

func natMappingRow(t *testing.T, f *lifecycleFixture, refresh bool) Feature {
	t.Helper()
	status, err := f.svc.Status(t.Context(), refresh)
	if err != nil {
		t.Fatal(err)
	}
	return feature(t, status.Features, "nat_mapping")
}

func TestNATMappingRowFollowsTheEngineSocket(t *testing.T) {
	t.Run("one public endpoint for the engine's port", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := probeFixture(t, "enabled", engine.TriYes)
			defer f.cleanup()
			f.apply()
			f.initial()
			wantRow(t, "before the engine's report", natMappingRow(t, f, true), "degraded", "mapping_varies", "203.0.113.5:45513", time.Time{})
			f.engines[0].setObserved(addrPorts("203.0.113.5:8094", "[2001:db8::5]:8094"), nil)
			synctest.Wait()
			wantRow(t, "engine report", natMappingRow(t, f, false), "on", "", "203.0.113.5:8094,[2001:db8::5]:8094", time.Time{})
			wantRow(t, "a new check", natMappingRow(t, f, true), "on", "", "203.0.113.5:8094,[2001:db8::5]:8094", time.Time{})
			if got := lastFeatureLog(t, f.logs.String(), "nat_mapping"); got != "on" {
				t.Fatalf("the check logged nat_mapping %q, want on", got)
			}
		})
	})
	t.Run("the engine's port maps differently per server", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := probeFixture(t, "enabled", engine.TriYes)
			defer f.cleanup()
			f.apply()
			f.initial()
			f.engines[0].setObserved(addrPorts("203.0.113.5:8094", "203.0.113.5:12526"), nil)
			synctest.Wait()
			wantRow(t, "varying engine report", natMappingRow(t, f, false), "degraded", "mapping_varies", "203.0.113.5:8094,203.0.113.5:12526", time.Time{})
		})
	})
	t.Run("the engine's port maps differently per server, each seen once", func(t *testing.T) {
		// netcheck leaves an endpoint it saw once out of STUNEndpoints, so the
		// engine lists one. magicsock adds its local-port guess to the endpoint
		// list only when netcheck saw the mapping vary.
		synctest.Test(t, func(t *testing.T) {
			f := probeFixture(t, "enabled", engine.TriNo)
			defer f.cleanup()
			f.apply()
			f.initial()
			f.engines[0].setEndpoints([]engine.Endpoint{
				{Addr: netip.MustParseAddrPort("203.0.113.5:40001"), Source: engine.SourceSTUN},
				{Addr: netip.MustParseAddrPort("203.0.113.5:8094"), Source: engine.SourceSTUNLocalPort},
			})
			f.engines[0].setObserved(addrPorts("203.0.113.5:40001"), nil)
			synctest.Wait()
			wantRow(t, "engine verdict", natMappingRow(t, f, false), "degraded", "mapping_varies", "203.0.113.5:40001", time.Time{})
		})
	})
	t.Run("a probe without a verdict keeps its row", func(t *testing.T) {
		// One STUN reply can't show whether the mapping varies, so one engine
		// endpoint doesn't make the row on either.
		synctest.Test(t, func(t *testing.T) {
			f := probeFixture(t, "enabled", engine.TriUnknown)
			defer f.cleanup()
			f.apply()
			f.initial()
			f.engines[0].setObserved(addrPorts("203.0.113.5:8094"), nil)
			synctest.Wait()
			wantRow(t, "one reply", natMappingRow(t, f, false), "unknown", "not_measured", "203.0.113.5:45513", time.Time{})
		})
	})
	t.Run("no engine here keeps the probe's row", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := probeFixture(t, "lease loss", engine.TriYes)
			defer f.cleanup()
			f.apply() // the fresh grant holds the engine off
			wantRow(t, "no current engine", natMappingRow(t, f, true), "degraded", "mapping_varies", "203.0.113.5:45513", time.Time{})
		})
	})
}

// lastFeatureLog is the state field of the latest logged row of feature.
func lastFeatureLog(t *testing.T, logs, feature string) string {
	t.Helper()
	var line string
	for _, l := range strings.Split(logs, "\n") {
		if strings.Contains(l, "feature="+feature+" ") {
			line = l
		}
	}
	for _, field := range strings.Fields(line) {
		if v, ok := strings.CutPrefix(field, "state="); ok {
			return v
		}
	}
	t.Fatalf("no logged %s row with a state:\n%s", feature, logs)
	return ""
}

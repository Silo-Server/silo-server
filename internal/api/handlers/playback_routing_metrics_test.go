package handlers

import (
	"fmt"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/directconn"
	"github.com/Silo-Server/silo-server/internal/playback"
)

func gatherRoutingDecisionMetrics(t *testing.T) map[string]float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	counts := make(map[string]float64)
	for _, family := range families {
		if family.GetName() != "silo_playback_routing_decisions_total" {
			continue
		}
		for _, metric := range family.Metric {
			labels := make(map[string]string, len(metric.Label))
			for _, label := range metric.Label {
				labels[label.GetName()] = label.GetValue()
			}
			key := fmt.Sprintf("%s/%s/%s/%s/%s",
				labels["workload"], labels["execution"], labels["egress"], labels["outcome"], labels["reason"])
			counts[key] = metric.GetCounter().GetValue()
		}
	}
	return counts
}

func routingDecisionDelta(before, after map[string]float64) map[string]float64 {
	delta := make(map[string]float64)
	for key, val := range after {
		if diff := val - before[key]; diff != 0 {
			delta[key] = diff
		}
	}
	return delta
}

func TestDirectStartSkipsPreviewRoutingMetrics(t *testing.T) {
	for _, tc := range []struct {
		name           string
		proxies        int
		wantProxyPlans int
		wantMetricKey  string
	}{
		{
			name:           "proxy route counts once despite direct-key previews",
			proxies:        1,
			wantProxyPlans: 3, // pass-1 preview, pinned pass-2 preview, actual start
			wantMetricKey:  "direct_play/none/proxy/selected/selected",
		},
		{
			name:           "fallback to api records fallback once despite preview",
			proxies:        0,
			wantProxyPlans: 2, // pass-1 preview, actual start
			wantMetricKey:  "direct_play/none/api/selected/fallback",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &directStateV3{
				enrolled: true,
				device: directconn.DeviceDirect{
					Policy:         "automatic",
					APIReady:       true,
					ConnectionKey:  "direct:path-1",
					PathGeneration: 3,
				},
			}
			f := newDirectStartV3(t, state, tc.proxies)

			before := gatherRoutingDecisionMetrics(t)
			f.start(t)
			after := gatherRoutingDecisionMetrics(t)

			f.planner.mu.Lock()
			proxyPlans := f.planner.proxyPlans
			f.planner.mu.Unlock()
			if proxyPlans != tc.wantProxyPlans {
				t.Fatalf("fixture: proxy plan calls = %d, want %d so previews are exercised", proxyPlans, tc.wantProxyPlans)
			}

			delta := routingDecisionDelta(before, after)
			if len(delta) != 1 || delta[tc.wantMetricKey] != 1 {
				t.Fatalf("routing decision metric delta = %v, want {%q: 1}", delta, tc.wantMetricKey)
			}
		})
	}
}

func TestPlaybackProbeRedirectDoesNotRecordRoutingMetrics(t *testing.T) {
	olderProxy := probeProxyStub(t)
	handler := probeHandler(olderProxy)
	handler.DirectState = &directStateV3{enrolled: true, device: directconn.DeviceDirect{Policy: "automatic"}}

	before := gatherRoutingDecisionMetrics(t)
	_, err := handler.PlaybackProbeRedirect(probePolicyContext(config.PlaybackEgressPreferProxy), 7, 1024, "tv-1", playback.MediaTransportDirectV3)
	after := gatherRoutingDecisionMetrics(t)

	if err == nil {
		t.Fatal("PlaybackProbeRedirect err = nil, want rejection after secondary probe")
	}
	if delta := routingDecisionDelta(before, after); len(delta) != 0 {
		t.Fatalf("PlaybackProbeRedirect incremented routing decision metrics: %v", delta)
	}
}

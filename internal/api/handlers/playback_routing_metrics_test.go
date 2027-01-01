package handlers

import (
	"fmt"
	"net/http"
	"net/http/httptest"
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

func TestSelectMediaHostV3DoesNotRecordRoutingMetrics(t *testing.T) {
	state := &directStateV3{enrolled: true, device: directconn.DeviceDirect{Policy: "automatic", APIReady: true, ConnectionKey: "direct:path-1", PathGeneration: 3}}

	for _, tc := range []struct {
		name     string
		proxies  int
		delivery playback.DeliveryV3
		method   playback.PlayMethod
		wantHost mediaHostV3
	}{
		{"identity proxy", 1, playback.DeliveryOriginalHTTPV3, playback.PlayDirect, mediaHostProxy},
		{"identity fallback api", 0, playback.DeliveryOriginalHTTPV3, playback.PlayDirect, mediaHostAPI},
		{"hls fallback api", 0, playback.DeliveryTranscodeHLSV3, playback.PlayTranscode, mediaHostAPI},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDirectStartV3(t, state, tc.proxies)
			req := httptest.NewRequest(http.MethodPost, "/api/v2/playback/start", nil)
			result := playback.PlannerResultV3{
				PlayMethod: tc.method,
				Plan:       &playback.PlanV3{Delivery: tc.delivery},
			}

			before := gatherRoutingDecisionMetrics(t)
			host, ok := f.handler.selectMediaHostV3(req, mediaAuthModeV3{}, result)
			after := gatherRoutingDecisionMetrics(t)

			if !ok || host != tc.wantHost {
				t.Fatalf("selectMediaHostV3 = (%v, %v), want (%v, true)", host, ok, tc.wantHost)
			}
			if delta := routingDecisionDelta(before, after); len(delta) != 0 {
				t.Fatalf("selectMediaHostV3 incremented routing decision metrics: %v", delta)
			}
		})
	}
}

func TestDirectStartRecordsOnlyCommittedRoutingDecision(t *testing.T) {
	for _, tc := range []struct {
		name           string
		proxies        int
		wantProxyPlans int
		wantMetricKey  string
	}{
		{
			name:           "proxy route commits once despite direct-key previews",
			proxies:        1,
			wantProxyPlans: 3, // pass-1 preview, pinned pass-2 preview, committed start
			wantMetricKey:  "direct_play/none/proxy/selected/selected",
		},
		{
			name:           "fallback to api records fallback once despite preview",
			proxies:        0,
			wantProxyPlans: 2, // pass-1 preview, committed start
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
	proxyWithProbe := probeProxyStub(t, playback.TransportFeatureBandwidthProbeV1, playback.TransportFeatureConnectionReceiptV1)
	olderProxy := probeProxyStub(t)

	for _, tc := range []struct {
		name    string
		proxy   *httptest.Server
		wantErr bool
	}{
		{"proxy redirect", proxyWithProbe, false},
		{"older proxy rejected after secondary probe", olderProxy, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := probeHandler(tc.proxy)
			handler.DirectState = &directStateV3{enrolled: true, device: directconn.DeviceDirect{Policy: "automatic"}}

			before := gatherRoutingDecisionMetrics(t)
			_, err := handler.PlaybackProbeRedirect(probePolicyContext(config.PlaybackEgressPreferProxy), 7, 1024, "tv-1", playback.MediaTransportDirectV3)
			after := gatherRoutingDecisionMetrics(t)

			if (err != nil) != tc.wantErr {
				t.Fatalf("PlaybackProbeRedirect err = %v, wantErr = %v", err, tc.wantErr)
			}
			if delta := routingDecisionDelta(before, after); len(delta) != 0 {
				t.Fatalf("PlaybackProbeRedirect incremented routing decision metrics: %v", delta)
			}
		})
	}
}

package noderouting

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/nodepool"
)

type stubRoutePlanner struct {
	transcode *nodepool.Node
	proxy     *nodepool.Node
	released  []string
}

func (p *stubRoutePlanner) PlanRoute(req nodepool.RouteRequest) nodepool.Plan {
	var plan nodepool.Plan
	if req.NeedsTranscode {
		if p.transcode == nil || (req.TranscodeEligible != nil && !req.TranscodeEligible(p.transcode)) {
			return nodepool.Plan{}
		}
		plan.TranscodeNode = p.transcode
	}
	if req.NeedsProxy {
		if p.proxy == nil || (req.ProxyEligible != nil && !req.ProxyEligible(p.proxy)) {
			return nodepool.Plan{}
		}
		plan.ProxyNode = p.proxy
	}
	return plan
}

func (p *stubRoutePlanner) ReleaseSession(sessionID string) {
	p.released = append(p.released, sessionID)
}

func gatherRoutingDecisionCounts(t *testing.T) map[string]float64 {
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

// Every decision label set Resolve can report, including both primary and
// fallback selections, is exported at 0 when the API starts so rate() and
// increase() count the first decision after a restart.
func TestInitDecisionMetricsExportsEveryLabelSet(t *testing.T) {
	InitDecisionMetrics()
	want := map[string]bool{}
	add := func(workload, execution, egress, outcome, reason string) {
		want["egress="+egress+",execution="+execution+",outcome="+outcome+",reason="+reason+",workload="+workload] = true
	}
	selected := map[string][][2]string{
		"direct_play":     {{"none", "api"}, {"none", "proxy"}},
		"remux":           {{"api", "api"}, {"proxy", "proxy"}, {"transcode", "api"}, {"transcode", "proxy"}},
		"video_transcode": {{"api", "api"}, {"transcode", "api"}, {"transcode", "proxy"}},
	}
	for workload, shapes := range selected {
		for _, shape := range shapes {
			add(workload, shape[0], shape[1], "selected", "selected")
			add(workload, shape[0], shape[1], "selected", "fallback")
		}
		add(workload, "none", "none", "routing_policy_unsatisfied", "routing_policy_unsatisfied")
		add(workload, "none", "none", "route_capacity_unavailable", "route_capacity_unavailable")
		add(workload, "none", "none", "route_capacity_unavailable", "route_client_unsupported")
	}

	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, family := range families {
		if family.GetName() != "silo_playback_routing_decisions_total" {
			continue
		}
		for _, metric := range family.Metric {
			pairs := make([]string, 0, len(metric.Label))
			for _, label := range metric.Label {
				pairs = append(pairs, label.GetName()+"="+label.GetValue())
			}
			sort.Strings(pairs)
			got[strings.Join(pairs, ",")] = true
		}
	}
	for set := range want {
		if !got[set] {
			t.Errorf("silo_playback_routing_decisions_total{%s} is not exported", set)
		}
	}
	for set := range got {
		if !want[set] {
			t.Errorf("silo_playback_routing_decisions_total{%s} is exported but is not a decision Resolve can report", set)
		}
	}
}

func TestResolveDistinguishesPrimaryAndFallbackMetrics(t *testing.T) {
	proxyNode := &nodepool.Node{ID: 1, URL: "http://proxy-1.example"}
	transcodeNode := &nodepool.Node{ID: 2, URL: "http://transcode-1.example"}

	preferAPI := config.DefaultPlaybackRoutingPolicy()
	preferAPI.VideoTranscodeExecution = config.PlaybackExecutionPreferAPI
	preferAPI.VideoTranscodeEgress = config.PlaybackEgressPreferAPI

	tests := []struct {
		name          string
		planner       nodepool.RoutePlanner
		request       ResolveRequest
		wantShapeID   string
		wantFallback  bool
		wantMetricKey string
	}{
		{
			name:    "primary direct proxy selection",
			planner: &stubRoutePlanner{proxy: proxyNode},
			request: ResolveRequest{
				Request: Request{
					Workload:     WorkloadDirectPlay,
					Delivery:     DeliveryDirect,
					Policy:       config.DefaultPlaybackRoutingPolicy(),
					ProxyAllowed: true,
				},
				SessionID: "sess-direct-primary",
			},
			wantShapeID:   "direct_proxy",
			wantFallback:  false,
			wantMetricKey: "direct_play/none/proxy/selected/selected",
		},
		{
			name:    "direct fallback to api when no proxy available",
			planner: &stubRoutePlanner{},
			request: ResolveRequest{
				Request: Request{
					Workload:     WorkloadDirectPlay,
					Delivery:     DeliveryDirect,
					Policy:       config.DefaultPlaybackRoutingPolicy(),
					ProxyAllowed: true,
				},
				SessionID: "sess-direct-fallback",
			},
			wantShapeID:   "direct_api",
			wantFallback:  true,
			wantMetricKey: "direct_play/none/api/selected/fallback",
		},
		{
			name:    "video transcode fallback from proxy egress to api egress",
			planner: &stubRoutePlanner{transcode: transcodeNode},
			request: ResolveRequest{
				Request: Request{
					Workload:     WorkloadVideoTranscode,
					Delivery:     DeliveryHLSVideo,
					Policy:       config.DefaultPlaybackRoutingPolicy(),
					ProxyAllowed: true,
				},
				SessionID: "sess-video-egress-fallback",
			},
			wantShapeID:   "hls_video_transcode_api",
			wantFallback:  true,
			wantMetricKey: "video_transcode/transcode/api/selected/fallback",
		},
		{
			name:    "video transcode fallback to local api when no worker available",
			planner: &stubRoutePlanner{},
			request: ResolveRequest{
				Request: Request{
					Workload:     WorkloadVideoTranscode,
					Delivery:     DeliveryHLSVideo,
					Policy:       config.DefaultPlaybackRoutingPolicy(),
					ProxyAllowed: true,
				},
				SessionID: "sess-video-local-fallback",
			},
			wantShapeID:   "hls_video_api",
			wantFallback:  true,
			wantMetricKey: "video_transcode/api/api/selected/fallback",
		},
		{
			name:    "fallback when top candidate is excluded",
			planner: &stubRoutePlanner{transcode: transcodeNode},
			request: ResolveRequest{
				Request: Request{
					Workload:     WorkloadVideoTranscode,
					Delivery:     DeliveryHLSVideo,
					Policy:       preferAPI,
					ProxyAllowed: true,
				},
				SessionID:        "sess-excluded-top-fallback",
				ExcludedShapeIDs: map[string]struct{}{"hls_video_api": {}},
			},
			wantShapeID:   "hls_video_transcode_api",
			wantFallback:  true,
			wantMetricKey: "video_transcode/transcode/api/selected/fallback",
		},
		{
			name:    "top legal candidate with proxy disallowed is primary",
			planner: &stubRoutePlanner{transcode: transcodeNode},
			request: ResolveRequest{
				Request: Request{
					Workload:     WorkloadVideoTranscode,
					Delivery:     DeliveryHLSVideo,
					Policy:       config.DefaultPlaybackRoutingPolicy(),
					ProxyAllowed: false,
				},
				SessionID: "sess-no-proxy-primary",
			},
			wantShapeID:   "hls_video_transcode_api",
			wantFallback:  false,
			wantMetricKey: "video_transcode/transcode/api/selected/selected",
		},
		{
			name:    "fallback below top legal candidate when proxy disallowed",
			planner: &stubRoutePlanner{},
			request: ResolveRequest{
				Request: Request{
					Workload:     WorkloadVideoTranscode,
					Delivery:     DeliveryHLSVideo,
					Policy:       config.DefaultPlaybackRoutingPolicy(),
					ProxyAllowed: false,
				},
				SessionID: "sess-no-proxy-fallback",
			},
			wantShapeID:   "hls_video_api",
			wantFallback:  true,
			wantMetricKey: "video_transcode/api/api/selected/fallback",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			before := gatherRoutingDecisionCounts(t)
			decision, err := Resolve(tc.planner, tc.request)
			after := gatherRoutingDecisionCounts(t)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if !decision.Selected() || decision.Shape.ID != tc.wantShapeID || decision.Fallback != tc.wantFallback {
				t.Fatalf("decision = {outcome:%q shape:%q fallback:%v}, want {outcome:%q shape:%q fallback:%v}",
					decision.Outcome, decision.Shape.ID, decision.Fallback, OutcomeSelected, tc.wantShapeID, tc.wantFallback)
			}
			delta := routingDecisionDelta(before, after)
			if len(delta) != 1 || delta[tc.wantMetricKey] != 1 {
				t.Fatalf("metric delta = %v, want {%q: 1}", delta, tc.wantMetricKey)
			}
		})
	}
}

func TestResolveDryRunSkipsMetricsAndNodeFreeRelease(t *testing.T) {
	proxyNode := &nodepool.Node{ID: 1, URL: "http://proxy-1.example"}

	proxyOnly := config.DefaultPlaybackRoutingPolicy()
	proxyOnly.DirectPlayEgress = config.PlaybackEgressProxyOnly

	preferAPI := config.DefaultPlaybackRoutingPolicy()
	preferAPI.DirectPlayEgress = config.PlaybackEgressPreferAPI

	cases := []struct {
		name         string
		planner      *stubRoutePlanner
		request      ResolveRequest
		wantOutcome  Outcome
		wantShapeID  string
		wantFallback bool
	}{
		{
			name:    "primary selection",
			planner: &stubRoutePlanner{proxy: proxyNode},
			request: ResolveRequest{
				Request: Request{
					Workload:     WorkloadDirectPlay,
					Delivery:     DeliveryDirect,
					Policy:       config.DefaultPlaybackRoutingPolicy(),
					ProxyAllowed: true,
				},
				SessionID: "probe-primary",
				DryRun:    true,
			},
			wantOutcome:  OutcomeSelected,
			wantShapeID:  "direct_proxy",
			wantFallback: false,
		},
		{
			name:    "fallback selection",
			planner: &stubRoutePlanner{},
			request: ResolveRequest{
				Request: Request{
					Workload:     WorkloadDirectPlay,
					Delivery:     DeliveryDirect,
					Policy:       config.DefaultPlaybackRoutingPolicy(),
					ProxyAllowed: true,
				},
				SessionID: "probe-fallback",
				DryRun:    true,
			},
			wantOutcome:  OutcomeSelected,
			wantShapeID:  "direct_api",
			wantFallback: true,
		},
		{
			name:    "node-free primary does not release prior reservation",
			planner: &stubRoutePlanner{proxy: proxyNode},
			request: ResolveRequest{
				Request: Request{
					Workload:     WorkloadDirectPlay,
					Delivery:     DeliveryDirect,
					Policy:       preferAPI,
					ProxyAllowed: true,
				},
				SessionID: "live-session-id",
				DryRun:    true,
			},
			wantOutcome:  OutcomeSelected,
			wantShapeID:  "direct_api",
			wantFallback: false,
		},
		{
			name:    "policy unsatisfied",
			planner: &stubRoutePlanner{proxy: proxyNode},
			request: ResolveRequest{
				Request: Request{
					Workload:     WorkloadDirectPlay,
					Delivery:     DeliveryDirect,
					Policy:       proxyOnly,
					ProxyAllowed: false,
				},
				SessionID: "probe-policy",
				DryRun:    true,
			},
			wantOutcome: OutcomePolicyUnsatisfied,
		},
		{
			name:    "capacity unavailable",
			planner: &stubRoutePlanner{},
			request: ResolveRequest{
				Request: Request{
					Workload:     WorkloadDirectPlay,
					Delivery:     DeliveryDirect,
					Policy:       proxyOnly,
					ProxyAllowed: true,
				},
				SessionID: "probe-capacity",
				DryRun:    true,
			},
			wantOutcome: OutcomeCapacityUnavailable,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := gatherRoutingDecisionCounts(t)
			decision, err := Resolve(tc.planner, tc.request)
			after := gatherRoutingDecisionCounts(t)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if decision.Outcome != tc.wantOutcome || decision.Shape.ID != tc.wantShapeID || decision.Fallback != tc.wantFallback {
				t.Fatalf("decision = {outcome:%q shape:%q fallback:%v}, want {outcome:%q shape:%q fallback:%v}",
					decision.Outcome, decision.Shape.ID, decision.Fallback, tc.wantOutcome, tc.wantShapeID, tc.wantFallback)
			}
			if delta := routingDecisionDelta(before, after); len(delta) != 0 {
				t.Fatalf("dry-run Resolve incremented routing decision metrics: %v", delta)
			}
			if len(tc.planner.released) != 0 {
				t.Fatalf("dry-run Resolve released sessions %v, want none", tc.planner.released)
			}
		})
	}
}

package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool/nodepooltest"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/directconn"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// probeProxyStub is a pooled proxy whose /hw-capabilities lists features.
func probeProxyStub(t *testing.T, features ...string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/hw-capabilities" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeJSON(w, http.StatusOK, playback.HWAccelInfo{TransportFeatures: features})
	}))
	t.Cleanup(server.Close)
	return server
}

func probeHandler(proxies ...*httptest.Server) *PlaybackHandler {
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
	handler.JWTSecret = "test-secret"
	handler.NodeKeys = nodeauthtest.SameKey("test-secret")
	nodes := make([]*nodepool.Node, 0, len(proxies))
	for i, proxy := range proxies {
		nodes = append(nodes, &nodepool.Node{ID: i + 1, URL: proxy.URL, Enabled: true, Healthy: true})
	}
	pool := nodepool.NewProxyPool()
	pool.SetNodes(nodes)
	handler.NodePlanner = nodepool.NewPlanner(pool, nodepooltest.NewTranscodePool())
	return handler
}

func probePolicyContext(egress config.PlaybackEgressPreference) context.Context {
	policy := config.DefaultPlaybackRoutingPolicy()
	policy.DirectPlayEgress = egress
	return withPlaybackRoutingPolicySnapshotV3(context.Background(), policy)
}

// A direct_only device is never sent to a proxy: with a proxy that serves
// probes and an egress that allows the API path, its probe measures the API
// path. An automatic device on the same pool is sent to the proxy, so the check
// can fail.
func TestPlaybackProbeRedirectKeepsDirectOnlyDevicesOffProxies(t *testing.T) {
	proxy := probeProxyStub(t, playback.TransportFeatureBandwidthProbeV1, playback.TransportFeatureConnectionReceiptV1)
	for _, tc := range []struct {
		policy    string
		wantProxy bool
	}{
		{"automatic", true},
		{directPolicyDirectOnlyV3, false},
	} {
		t.Run(tc.policy, func(t *testing.T) {
			handler := probeHandler(proxy)
			handler.DirectState = &directStateV3{enrolled: true, device: directconn.DeviceDirect{Policy: tc.policy}}
			target, err := handler.PlaybackProbeRedirect(probePolicyContext(config.PlaybackEgressPreferProxy), 7, 1024, "tv-1", playback.MediaTransportDirectV3)
			if err != nil {
				t.Fatalf("probe redirect: %v", err)
			}
			if onProxy := strings.HasPrefix(target, proxy.URL+"/stream/bandwidth-probe/"); onProxy != tc.wantProxy {
				t.Fatalf("probe target %q: on the proxy = %v, want %v", urlOriginV3(target), onProxy, tc.wantProxy)
			}
		})
	}
}

package themedelivery

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/themesongs"
)

const testSecret = "theme-router-secret"

type fakePlanner struct {
	proxies, transcodes []*nodepool.Node
	released            []string
}

func (p *fakePlanner) PlanRoute(req nodepool.RouteRequest) nodepool.Plan {
	pick := func(nodes []*nodepool.Node, eligible func(*nodepool.Node) bool) *nodepool.Node {
		for _, n := range nodes {
			if eligible == nil || eligible(n) {
				return n
			}
		}
		return nil
	}
	var plan nodepool.Plan
	if req.NeedsTranscode {
		if plan.TranscodeNode = pick(p.transcodes, req.TranscodeEligible); plan.TranscodeNode == nil {
			return nodepool.Plan{}
		}
	}
	if req.NeedsProxy {
		if plan.ProxyNode = pick(p.proxies, req.ProxyEligible); plan.ProxyNode == nil {
			return nodepool.Plan{}
		}
	}
	return plan
}

func (p *fakePlanner) ReleaseSession(id string) { p.released = append(p.released, id) }

type fakeRecipes struct {
	cards map[string]playback.RecipeCard
	ttls  map[string]time.Duration
	err   error
}

func (s *fakeRecipes) Enabled() bool { return true }

func (s *fakeRecipes) PutTTL(_ context.Context, id string, card playback.RecipeCard, ttl time.Duration) error {
	if s.err != nil {
		return s.err
	}
	if s.cards == nil {
		s.cards, s.ttls = map[string]playback.RecipeCard{}, map[string]time.Duration{}
	}
	s.cards[id], s.ttls[id] = card, ttl
	return nil
}

func node(t *testing.T, id int, url string, features []string, aac bool) *nodepool.Node {
	t.Helper()
	info := playback.HWAccelInfo{TransportFeatures: features}
	if aac {
		info.Transformations = []playback.TransformationV3{{Name: playback.TransformationAudioToAACV3, Executor: playback.ExecutorServerV3, RecipeVersion: playback.TransformationAudioToAACRecipeVersionV3}}
	}
	raw, err := json.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	return &nodepool.Node{ID: id, URL: url, Healthy: true, Enabled: true, Capabilities: raw}
}

func themeTranscode(t *testing.T) *nodepool.Node {
	return node(t, 21, "http://transcode-a", []string{playback.TransportFeatureThemeAudioExecutionV1, playback.TransportFeatureProgressiveRemuxExecutionV1}, true)
}

func themeRequest(delivery themesongs.Delivery) Request {
	modified := time.Unix(1_700_000_000, 123_000).UTC()
	file := themesongs.File{Song: themesongs.Song{ID: "42", Container: "ogg"}, AudioCodec: "vorbis", AudioChannels: 2, BitrateKbps: 160, Path: "/media/Movie/theme.ogg", Size: 4096, Modified: modified}
	return Request{File: file, Delivery: delivery, Conversion: themesongs.ConversionFor(file), UserID: 7, ProfileID: "profile", ExpiresAt: time.Now().Add(4 * time.Minute)}
}

func newRouter(planner *fakePlanner, recipes RecipeStore, policy config.PlaybackRoutingPolicy, localConversion bool) *Router {
	return &Router{
		Planner:         planner,
		Secret:          func() string { return testSecret },
		Recipes:         recipes,
		Policy:          func() config.PlaybackRoutingPolicy { return policy },
		LocalConversion: func(context.Context) bool { return localConversion },
	}
}

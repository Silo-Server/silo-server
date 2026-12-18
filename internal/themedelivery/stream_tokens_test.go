package themedelivery

import (
	"bytes"
	"net/url"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
	"github.com/Silo-Server/silo-server/internal/themesongs"
)

// A theme token published for a proxy is the Ed25519 token that proxy
// verifies with its own node key, like a playback token, and never the
// shared-secret one.
func TestThemeTokenIsTheProxysEd25519Token(t *testing.T) {
	const nodeKey = "snk1_11_theme-proxy-node-key"
	tokens := auth.NewStreamTokens(func() string { return testSecret }, func(id int) (string, error) {
		if id == 11 {
			return nodeKey, nil
		}
		return "", nodepool.ErrNoNodeKey
	})
	keys, err := auth.ParseStreamSigningKeys(auth.NewStreamSigningKeysFromSeed(bytes.Repeat([]byte{3}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	if err := tokens.SetKeys(keys); err != nil {
		t.Fatal(err)
	}
	features := []string{playback.TransportFeatureThemeAudioEgressV1, playback.TransportFeatureProgressiveRemuxRelayV1}
	keyed := node(t, 11, "http://proxy-a", features, true)
	keyed.Type = nodepool.NodeTypeProxy

	resolve := func(proxy *nodepool.Node) (string, Request) {
		t.Helper()
		router := newRouter(&fakePlanner{proxies: []*nodepool.Node{proxy}, transcodes: []*nodepool.Node{themeTranscode(t)}}, &fakeRecipes{}, config.DefaultPlaybackRoutingPolicy(), true)
		router.Tokens = tokens
		req := themeRequest(themesongs.DeliveryOriginal)
		result, err := router.Resolve(t.Context(), req)
		if err != nil || result.Local() {
			t.Fatalf("resolve: %+v, %v", result, err)
		}
		parsed, err := url.Parse(result.URL)
		if err != nil || !strings.HasPrefix(result.URL, proxy.URL+ProxyPath) {
			t.Fatalf("location %q is not proxy %d's theme route (%v)", result.URL, proxy.ID, err)
		}
		return strings.TrimPrefix(parsed.Path, ProxyPath), req
	}

	token, req := resolve(keyed)
	if _, err := streamtoken.Verify(token, testSecret); err == nil {
		t.Fatal("the keyed proxy's theme token verifies with the shared secret")
	}
	claims, err := streamtoken.NewProxyVerifier(tokens.PublicKeys, func() (int, bool) { return 11, true }, func() string { return nodeKey }).Verify(token)
	if err != nil {
		t.Fatalf("the keyed proxy does not verify its theme token: %v", err)
	}
	if claims.PlayMethod != streamtoken.PlayMethodThemeDirect || claims.MediaPath != req.File.Path || claims.RoutingEgressNodeID != 11 || claims.ThemeID != 42 {
		t.Fatalf("claims = %+v", claims)
	}
}

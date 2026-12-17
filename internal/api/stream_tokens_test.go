package api

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

type mapSettings map[string]string

func (m mapSettings) Get(_ context.Context, key string) (string, error) { return m[key], nil }
func (m mapSettings) Set(_ context.Context, key, value string) error    { m[key] = value; return nil }
func (m mapSettings) GetAll(context.Context) (map[string]string, error) {
	return maps.Clone(map[string]string(m)), nil
}

// A node's configuration is built from every setting but the stored stream
// signing keys: a document gets the public halves from the token service,
// and the private ones never reach the code that builds it.
func TestNodeConfigSettingsLeaveOutTheStreamSigningKeys(t *testing.T) {
	stored := auth.NewStreamSigningKeysFromSeed(bytes.Repeat([]byte{9}, 32))
	settings, err := nodeConfigSettings(mapSettings{
		config.StreamSigningKeysSettingKey: stored,
		config.StorageTransitionTargetKey:  "staged",
		"server.log_level":                 "debug",
	})(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(settings) != 1 || settings["server.log_level"] != "debug" {
		t.Fatalf("node configuration settings = %v, want the log level alone", settings)
	}
}

// With the token service the node control routes verify both formats and a
// proxy's document carries the public keys; without it they stay on the
// shared secret and carry none, and never hold a nil service in an interface.
func TestNodeControlGetsTheTokenService(t *testing.T) {
	var without nodecontrol.Options
	Dependencies{}.wireNodeStreamTokens(&without)
	if without.StreamTokens != nil || without.StreamTokenKeys != nil {
		t.Fatal("node control was given a token service that does not exist")
	}

	const secret, nodeKey = "api-stream-secret", "snk1_5_proxy-node-key"
	tokens := auth.NewStreamTokens(func() string { return secret }, func(id int) (string, error) {
		if id == 5 {
			return nodeKey, nil
		}
		return "", nodepool.ErrNoNodeKey
	})
	keys, err := auth.ParseStreamSigningKeys(auth.NewStreamSigningKeysFromSeed(bytes.Repeat([]byte{9}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	if err := tokens.SetKeys(keys); err != nil {
		t.Fatal(err)
	}
	deps := Dependencies{StreamTokens: tokens}
	var with nodecontrol.Options
	deps.wireNodeStreamTokens(&with)
	if with.StreamTokens == nil || len(with.StreamTokenKeys()) != 1 {
		t.Fatal("node control was not given the token service and its public keys")
	}

	report, _ := json.Marshal(playback.HWAccelInfo{TransportFeatures: []string{playback.TransportFeatureStreamTokenEd25519V1}})
	proxy := &nodepool.Node{ID: 5, Type: nodepool.NodeTypeProxy, URL: "http://proxy", Capabilities: report}
	claims := streamtoken.Claims{SessionID: "session-1", MediaPath: "/media/movie.mkv", PlayMethod: "direct", UserID: 7,
		RoutingWorkload: "direct_play", RoutingExecution: "none", RoutingEgress: "proxy"}
	edToken, err := tokens.SignForProxy(proxy, claims, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	hsToken, err := tokens.Sign(claims, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	// The media request's own credential: either format with the service,
	// the shared-secret format alone without it.
	for name, token := range map[string]string{"Ed25519": edToken, "HS256": hsToken} {
		if got, err := deps.streamReferenceVerifier(secret)(token); err != nil || got.MediaPath != "/media/movie.mkv" {
			t.Errorf("stream reference in %s: %v", name, err)
		}
		if _, err := with.StreamTokens.Verify(token); err != nil {
			t.Errorf("node control does not verify %s: %v", name, err)
		}
	}
	legacy := Dependencies{}.streamReferenceVerifier(secret)
	if _, err := legacy(edToken); err == nil {
		t.Error("a server without the token service verified an Ed25519 stream reference")
	}
	if _, err := legacy(hsToken); err != nil {
		t.Errorf("a server without the token service refused an HS256 stream reference: %v", err)
	}
}

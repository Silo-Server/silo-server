package api

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/proxyauth"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

const deliveryTestSecret = "proxy-wiring-test-secret"

// keyedProxies are the proxies the core knows, by id, with their node keys.
type keyedProxies map[int]string

func (k keyedProxies) NodeKey(id int) (string, error) {
	if key, ok := k[id]; ok {
		return key, nil
	}
	return "", nodepool.ErrNoNodeKey
}

// wiringTokens is a token service that mints Ed25519 tokens for proxies 11
// and 12, each with its own node key.
func wiringTokens(t *testing.T) (*auth.StreamTokens, keyedProxies) {
	t.Helper()
	keys := keyedProxies{}
	for _, id := range []int{11, 12} {
		key, err := nodepool.GenerateNodeKey(id)
		if err != nil {
			t.Fatal(err)
		}
		keys[id] = key
	}
	tokens := auth.NewStreamTokens(func() string { return deliveryTestSecret }, keys.NodeKey)
	signing, err := auth.ParseStreamSigningKeys(auth.NewStreamSigningKeysFromSeed(bytes.Repeat([]byte{3}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	if err := tokens.SetKeys(signing); err != nil {
		t.Fatal(err)
	}
	return tokens, keys
}

func ed25519Proxy(id int) *nodepool.Node {
	return &nodepool.Node{ID: id, Type: nodepool.NodeTypeProxy, URL: "http://edge-" + strconv.Itoa(id)}
}

type recordedMisses struct{ rows []string }

func (r *recordedMisses) ReportRemoteArtifactMissing(_ context.Context, artifactID, _, _ string) error {
	r.rows = append(r.rows, artifactID)
	return nil
}

// A proxy's artifact-miss report names the Ed25519 download token the core
// minted for it, and the route's verifier accepts it for that proxy alone.
func TestArtifactMissAcceptsAProxysDownloadToken(t *testing.T) {
	tokens, _ := wiringTokens(t)
	deps := Dependencies{StreamTokens: tokens}
	download := streamtoken.Claims{
		SessionID: "download-1", MediaPath: "/media/movie.mkv", PlayMethod: streamtoken.PlayMethodDownload, UserID: 3, ProxyNodeID: 11,
		DownloadArtifactRowID: "artifact-row-1", DownloadArtifactID: "artifact-1", TranscodeNode: "http://node-1",
	}
	edToken, err := tokens.SignForProxy(ed25519Proxy(11), download, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	hsToken, err := tokens.Sign(download, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	misses := &recordedMisses{}
	authority := nodecontrol.NewProxyArtifactMisses(deps.downloadTokenVerifier(), misses)
	for name, token := range map[string]string{"Ed25519": edToken, "HS256": hsToken} {
		if err := authority.ReportArtifactMissing(t.Context(), 11, nodecontrol.ArtifactMissingRequest{DownloadToken: token}); err != nil {
			t.Fatalf("%s download token of proxy 11: %v", name, err)
		}
	}
	var refusal *nodecontrol.ProxyRouteError
	if err := authority.ReportArtifactMissing(t.Context(), 12, nodecontrol.ArtifactMissingRequest{DownloadToken: edToken}); !errors.As(err, &refusal) || refusal.Reason != nodecontrol.ProxyRefusalWrongProxy {
		t.Fatalf("proxy 12 reporting proxy 11's token = %v, want wrong_proxy", err)
	}
	if len(misses.rows) != 2 {
		t.Fatalf("requeued %v, want the artifact once per accepted report", misses.rows)
	}
}

// The authorize route's grant cache time is the proxy's own default.
func TestAuthorizeAnswerCachesForTheProxyDefault(t *testing.T) {
	pool, err := pgxpool.New(context.Background(), "postgres://nobody:nobody@127.0.0.1:1/none?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	tokens, _ := wiringTokens(t)
	deps := Dependencies{DB: pool, RedisClient: rdb, Config: &config.Config{}, StreamTokens: tokens}
	deps.Config.Auth.JWTSecret = deliveryTestSecret

	core, ok := deps.proxyGrantAuthority().(*proxyauth.Core)
	if !ok {
		t.Fatalf("authorize authority is %#v, want the core's", core)
	}
	if got := core.CacheMillis(); got != 2000 {
		t.Fatalf("grant_cache_ms = %d, want the proxy default of 2000", got)
	}
}

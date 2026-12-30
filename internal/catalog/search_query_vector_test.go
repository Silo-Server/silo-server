package catalog

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/recommendations/embeddings"
)

// funcVectorizer embeds queries with embed and counts the calls.
type funcVectorizer struct {
	mu    sync.Mutex
	calls int
	embed func(ctx context.Context, query string) ([]float32, error)
}

func (f *funcVectorizer) EmbedSearchQuery(ctx context.Context, query string) ([]float32, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	return f.embed(ctx, query)
}

func (f *funcVectorizer) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// fakeClock is a settable clock for the query-vector cache.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func semanticTestProvider(vectorizer CatalogSearchQueryVectorizer, clock *fakeClock) *MeilisearchSearchProvider {
	return &MeilisearchSearchProvider{
		config: MeilisearchProviderConfig{
			MatchingStrategy: DefaultMeilisearchMatchingStrategy,
			SemanticEnabled:  true,
			SemanticRatio:    DefaultMeilisearchSemanticRatio,
			Embedder:         DefaultMeilisearchEmbedder,
			Vectorizer:       vectorizer,
		},
		vectorClock: clock.Now,
	}
}

// After a failure the node skips the provider for the cooldown, with the same
// fallback reason, then tries again.
func TestQueryVectorFailureCoolsDown(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1_000_000, 0)}
	fail := true
	vectorizer := &funcVectorizer{embed: func(context.Context, string) ([]float32, error) {
		if fail {
			return nil, errors.New(`Post "http://ollama:11434/v1/embeddings": connection refused`)
		}
		return []float32{0.5, 0.25}, nil
	}}
	provider := semanticTestProvider(vectorizer, clock)
	search := func(query string) (meilisearchSearchRequest, string) {
		t.Helper()
		return provider.buildMeilisearchSearchRequest(t.Context(), CatalogSearchRequest{Query: query})
	}

	if _, fallback := search("quiet space horror"); fallback != "semantic query embedding failed" || vectorizer.callCount() != 1 {
		t.Fatalf("first failure: fallback %q, calls %d", fallback, vectorizer.callCount())
	}
	fail = false
	clock.advance(meilisearchQueryVectorFailureCooldown - time.Second)
	if req, fallback := search("slow burn detective"); fallback != "semantic query embedding failed" || req.Hybrid != nil || vectorizer.callCount() != 1 {
		t.Fatalf("during the cooldown: fallback %q, hybrid %v, calls %d; want keyword without a provider call", fallback, req.Hybrid != nil, vectorizer.callCount())
	}
	clock.advance(time.Second)
	if req, fallback := search("slow burn detective"); fallback != "" || req.Hybrid == nil || vectorizer.callCount() != 2 {
		t.Fatalf("after the cooldown: fallback %q, hybrid %v, calls %d; want a hybrid request", fallback, req.Hybrid != nil, vectorizer.callCount())
	}
	// A cached vector is served even during a later cooldown.
	fail = true
	if _, fallback := search("quiet space horror"); fallback == "" {
		t.Fatal("an uncached query embedded while the provider fails")
	}
	if req, fallback := search("slow burn detective"); fallback != "" || req.Hybrid == nil || vectorizer.callCount() != 3 {
		t.Fatalf("cached query during a cooldown: fallback %q, calls %d", fallback, vectorizer.callCount())
	}
}

func TestQueryVectorPendingRestartUsesCacheAndResumes(t *testing.T) {
	pending := false
	vectorizer := &funcVectorizer{embed: func(context.Context, string) ([]float32, error) {
		if pending {
			return nil, embeddings.ErrSettingsPendingRestart
		}
		return []float32{0.5, 0.25}, nil
	}}
	provider := semanticTestProvider(vectorizer, &fakeClock{now: time.Unix(1000, 0)})
	search := func(query string) (meilisearchSearchRequest, string) {
		return provider.buildMeilisearchSearchRequest(t.Context(), CatalogSearchRequest{Query: query})
	}
	search("quiet space horror")
	pending = true
	if req, reason := search("slow burn detective"); req.Hybrid != nil || reason != "semantic search waiting for server restart" {
		t.Fatalf("pending query: hybrid %v, reason %q", req.Hybrid != nil, reason)
	}
	if req, _ := search("quiet space horror"); req.Hybrid == nil || vectorizer.callCount() != 2 {
		t.Fatal("cached query lost its vector during the pause")
	}
	pending = false
	if req, _ := search("slow burn detective"); req.Hybrid == nil {
		t.Fatal("restoring the running model left search cooling down")
	}
}

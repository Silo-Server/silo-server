package catalog

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"
	"time"
)

func TestMeilisearchSearchRequestFallsBackWhenEmbeddingFails(t *testing.T) {
	provider := &MeilisearchSearchProvider{
		config: MeilisearchProviderConfig{
			MatchingStrategy: DefaultMeilisearchMatchingStrategy,
			SemanticEnabled:  true,
			SemanticRatio:    DefaultMeilisearchSemanticRatio,
			Embedder:         DefaultMeilisearchEmbedder,
			Vectorizer:       &fakeCatalogSearchVectorizer{err: errors.New(`Post "https://embed.example/v1?key=secret-key": dial tcp: connection refused`)},
		},
	}
	req, fallback := provider.buildMeilisearchSearchRequest(context.Background(), CatalogSearchRequest{
		Query: "something vague atmospheric",
	})
	if req.Vector != nil || req.Hybrid != nil {
		t.Fatalf("fallback request should be keyword-only: %#v", req)
	}
	// Every searching user sees the reason, so it must not quote the provider error.
	if fallback != "semantic query embedding failed" {
		t.Fatalf("fallback = %q, want the fixed semantic query failure reason", fallback)
	}
}

type fakeMeilisearchIndexStateStore struct {
	state   SearchIndexState
	pending int
}

func (f fakeMeilisearchIndexStateStore) GetState(context.Context, string) (SearchIndexState, error) {
	return f.state, nil
}

func (f fakeMeilisearchIndexStateStore) PendingCount(context.Context, string) (int, error) {
	return f.pending, nil
}

type countingMeilisearchIndexStateStore struct {
	state         SearchIndexState
	pending       int
	getStateCalls int
	pendingCalls  int
}

func (f *countingMeilisearchIndexStateStore) GetState(context.Context, string) (SearchIndexState, error) {
	f.getStateCalls++
	return f.state, nil
}

func (f *countingMeilisearchIndexStateStore) PendingCount(context.Context, string) (int, error) {
	f.pendingCalls++
	return f.pending, nil
}

func TestMeilisearchProviderRetriesNewActiveIndexAfterSwap(t *testing.T) {
	var paths []string
	client := newMeilisearchTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/indexes/old-index/search" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Index old-index not found.","code":"index_not_found"}`))
			return
		}
		_, _ = w.Write([]byte(`{"hits":[],"estimatedTotalHits":0}`))
	})
	schemaVersion := catalogSearchMeilisearchSchemaVersion(DefaultMeilisearchEmbedder, nil, false, false)
	store := &countingMeilisearchIndexStateStore{state: SearchIndexState{
		ActiveIndexUID: "new-index",
		SchemaVersion:  schemaVersion,
	}}
	provider := &MeilisearchSearchProvider{
		stateRepo:     store,
		fallback:      &PostgresSearchProvider{},
		client:        client,
		config:        MeilisearchProviderConfig{MatchingStrategy: DefaultMeilisearchMatchingStrategy, Embedder: DefaultMeilisearchEmbedder},
		cachedState:   SearchIndexState{ActiveIndexUID: "old-index", SchemaVersion: schemaVersion},
		stateCachedAt: time.Now(),
	}

	result, err := provider.Search(t.Context(), CatalogSearchRequest{Query: "space opera", Limit: 10})
	if err != nil {
		t.Fatalf("Search returned error: %v", err)
	}
	wantPaths := []string{"/indexes/old-index/search", "/indexes/new-index/search"}
	if !reflect.DeepEqual(paths, wantPaths) {
		t.Fatalf("Meilisearch paths = %#v, want %#v", paths, wantPaths)
	}
	if store.getStateCalls != 1 {
		t.Fatalf("state refresh calls = %d, want 1", store.getStateCalls)
	}
	if result.Provider != SearchProviderMeilisearch {
		t.Fatalf("provider = %q, want Meilisearch", result.Provider)
	}
}

func TestMeilisearchProviderFallsBackWhenScopedIndexCannotSatisfyRequest(t *testing.T) {
	provider := &MeilisearchSearchProvider{
		config: MeilisearchProviderConfig{
			IndexTypes: []string{"movie", "series"},
		},
		fallback: &PostgresSearchProvider{},
	}

	if !provider.indexCoversRequest([]string{"movie"}) {
		t.Fatal("movie request should be covered by movie/series index")
	}
	if provider.indexCoversRequest([]string{"audiobook"}) {
		t.Fatal("audiobook request should not be covered by movie/series index")
	}
	if provider.indexCoversRequest(nil) {
		t.Fatal("unscoped request should not be covered by a scoped index")
	}
}

type fakeCatalogSearchVectorizer struct {
	vector    []float32
	err       error
	calls     int
	lastQuery string
}

func (f *fakeCatalogSearchVectorizer) EmbedSearchQuery(_ context.Context, query string) ([]float32, error) {
	f.calls++
	f.lastQuery = query
	if f.err != nil {
		return nil, f.err
	}
	return append([]float32(nil), f.vector...), nil
}

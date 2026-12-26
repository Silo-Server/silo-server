package catalog

import (
	"context"
	"net/http"
	"reflect"
	"testing"
	"time"
)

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

package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeSearchStatusStore struct {
	fakeMeilisearchIndexStateStore
}

func (fakeSearchStatusStore) DeadLetterCount(context.Context, string) (int, error) { return 0, nil }

// fakeSearchVectorizer stands in for a recommendations engine that is on but
// has no embedding provider and model.
type fakeSearchVectorizer struct{}

func (fakeSearchVectorizer) EmbedSearchQuery(context.Context, string) ([]float32, error) {
	return nil, nil
}
func (fakeSearchVectorizer) EmbeddingConfigured() bool { return false }

// Search settings that cannot work must say so in the status: nothing else in
// the admin tells that search runs on Postgres or without matching by meaning.
func TestSearchStatusReportsSettingsThatCannotWork(t *testing.T) {
	status := NewCatalogSearchServiceFromSettings(CatalogSearchSettings{Provider: SearchProviderMeilisearch}, nil, nil).Status(t.Context())
	if !status.Degraded || status.DegradedReason == "" || status.ActiveProvider != SearchProviderPostgres {
		t.Errorf("no URL: degraded = %v (%q), active = %q", status.Degraded, status.DegradedReason, status.ActiveProvider)
	}

	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	settings := DefaultCatalogSearchSettings()
	settings.Provider, settings.MeilisearchURL, settings.SemanticEnabled = SearchProviderMeilisearch, server.URL, true
	for _, tc := range []struct {
		name       string
		vectorizer CatalogSearchQueryVectorizer
		want       string
	}{
		{"recommendations off", nil, "recommendations were off when Silo started"},
		{"no embedding model", fakeSearchVectorizer{}, "the embedding provider or model was missing when Silo started"},
	} {
		service := NewCatalogSearchServiceFromSettings(settings, nil, nil, tc.vectorizer)
		// No index is built yet, so a rebuild is due too; it would not help.
		service.state = fakeSearchStatusStore{}
		semantic := service.Status(t.Context()).Semantic
		if semantic.Ready || semantic.DisabledReason != tc.want {
			t.Errorf("%s: ready = %v, reason = %q, want %q", tc.name, semantic.Ready, semantic.DisabledReason, tc.want)
		}
	}
}

// With one type short of embeddings the status is not ready and names that
// type, while a search of a covered type alone still matches by meaning.
func TestSearchStatusReportsMixedSemanticCoverage(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	settings := DefaultCatalogSearchSettings()
	settings.Provider, settings.MeilisearchURL, settings.SemanticEnabled = SearchProviderMeilisearch, server.URL, true
	models := &fakeCoverageModels{}
	models.push("model", nil)
	service := NewCatalogSearchServiceFromSettings(settings, nil, nil, models)
	service.state = fakeSearchStatusStore{fakeMeilisearchIndexStateStore{state: SearchIndexState{
		ActiveIndexUID: "built",
		SchemaVersion:  catalogSearchMeilisearchSchemaVersion(settings.Embedder, settings.IndexTypes, true, settings.BinaryQuantized),
	}}}
	service.coverage = &semanticCoverageTracker{
		fetch: func(context.Context, string) ([]catalogTypeCoverage, error) {
			return []catalogTypeCoverage{{Type: "movie", Eligible: 10, Vectorized: 10}, {Type: "series", Eligible: 10, Vectorized: 5}}, nil
		},
		models: models,
	}
	if err := service.coverage.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	status := service.Status(t.Context())
	if status.Index.RebuildRequired || status.Semantic.Ready || !strings.Contains(status.Semantic.DisabledReason, `"series"`) {
		t.Errorf("status: rebuild = %v, ready = %v, reason = %q; want series named", status.Index.RebuildRequired, status.Semantic.Ready, status.Semantic.DisabledReason)
	}
	if ready, reason := service.coverage.CoverageReady([]string{"movie"}); !ready {
		t.Errorf("movie search is not ready: %s", reason)
	}
}

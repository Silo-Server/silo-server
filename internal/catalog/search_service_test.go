package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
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
// the admin tells that search is running on Postgres or on words only.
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
		{"recommendations off", nil, "recommendations are off"},
		{"no embedding model", fakeSearchVectorizer{}, "no embedding provider and model are set up for recommendations"},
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

package catalog

import (
	"encoding/json"
	"net/http"
	"sync"
	"testing"
)

// The sync task rebuilds an index that is missing or has another schema,
// applies changed index settings in place to one that has the current schema,
// and otherwise leaves the index alone. The in-place update never sends the
// embedder, which only a rebuild may change, and fails when Meilisearch fails
// the settings task, so the recorded fingerprint stays and the next sync
// retries.
func TestCatalogSearchIndexMaintenanceChoosesRebuildSettingsOrNothing(t *testing.T) {
	settings := DefaultCatalogSearchSettings()
	settings.Provider = SearchProviderMeilisearch
	settings.SemanticEnabled = true
	schema := catalogSearchMeilisearchSchemaVersion(settings.Embedder, settings.IndexTypes, settings.SemanticEnabled, settings.BinaryQuantized)
	const (
		active  = "silo_media_items_rebuild_100"
		missing = "silo_media_items_rebuild_200"
	)
	var (
		mu         sync.Mutex
		patched    []map[string]any
		taskStatus = "succeeded"
	)
	client := newMeilisearchTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/indexes/"+active+"/stats":
			_, _ = w.Write([]byte(`{"numberOfDocuments":42}`))
		case r.Method == http.MethodGet && r.URL.Path == "/indexes/"+missing+"/stats":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Index not found.","code":"index_not_found"}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/indexes/"+active+"/settings":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode settings: %v", err)
			}
			patched = append(patched, body)
			_, _ = w.Write([]byte(`{"taskUid":7}`))
		case r.Method == http.MethodGet && r.URL.Path == "/tasks/7":
			_, _ = w.Write([]byte(`{"status":"` + taskStatus + `","error":{"message":"bad setting"}}`))
		default:
			t.Errorf("unexpected Meilisearch request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	tests := []struct {
		name  string
		state SearchIndexState
		want  catalogSearchIndexMaintenance
	}{
		{"current", SearchIndexState{ActiveIndexUID: active, SchemaVersion: schema, SettingsFingerprint: catalogSearchMeilisearchSettingsFingerprint}, catalogSearchIndexCurrentSettings},
		{"settings changed", SearchIndexState{ActiveIndexUID: active, SchemaVersion: schema, SettingsFingerprint: "older"}, catalogSearchIndexApplySettings},
		{"settings unknown after upgrade", SearchIndexState{ActiveIndexUID: active, SchemaVersion: schema}, catalogSearchIndexApplySettings},
		{"schema changed", SearchIndexState{ActiveIndexUID: active, SchemaVersion: schema + 1}, catalogSearchIndexRebuild},
		{"index missing from Meilisearch", SearchIndexState{ActiveIndexUID: missing, SchemaVersion: schema}, catalogSearchIndexRebuild},
		{"never built", SearchIndexState{}, catalogSearchIndexRebuild},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := planCatalogSearchIndexMaintenance(t.Context(), client, tc.state, settings)
			if err != nil {
				t.Fatalf("planCatalogSearchIndexMaintenance() error = %v", err)
			}
			if got != tc.want {
				t.Fatalf("planCatalogSearchIndexMaintenance() = %d, want %d", got, tc.want)
			}
		})
	}

	indexer := NewCatalogSearchIndexer(nil, nil)
	if err := indexer.applyIndexSettingsLocked(t.Context(), client, active); err != nil {
		t.Fatalf("applyIndexSettingsLocked() error = %v", err)
	}
	mu.Lock()
	if len(patched) != 1 {
		t.Fatalf("settings requests = %d, want 1", len(patched))
	}
	if _, ok := patched[0]["embedders"]; ok {
		t.Fatal("in-place settings update sent the embedder")
	}
	want, _ := json.Marshal(catalogSearchMeilisearchIndexSettings())
	got, _ := json.Marshal(patched[0])
	if string(got) != string(want) {
		t.Fatalf("settings sent = %s, want %s", got, want)
	}
	taskStatus = "failed"
	mu.Unlock()
	if err := indexer.applyIndexSettingsLocked(t.Context(), client, active); err == nil {
		t.Fatal("applyIndexSettingsLocked() succeeded although Meilisearch failed the settings task")
	}
}

package catalog

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// newMeilisearchTestClient returns a client for an httptest server running handler.
func newMeilisearchTestClient(t *testing.T, handler http.HandlerFunc) *meilisearchClient {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := newMeilisearchClient(server.URL, "", time.Second)
	if err != nil {
		t.Fatalf("newMeilisearchClient: %v", err)
	}
	return client
}

func TestMeilisearchWaitTaskSurfacesTaskFailure(t *testing.T) {
	client := newMeilisearchTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"taskUid":7,"status":"failed","error":{"message":"document is malformed","code":"invalid_document"}}`))
	})
	err := client.WaitTask(context.Background(), newMeilisearchTaskRef(7))
	if err == nil || !strings.Contains(err.Error(), "document is malformed") {
		t.Fatalf("WaitTask error = %v, want task failure with meilisearch message", err)
	}
}

func TestMeilisearchClientJoinsBasePathAndSendsAuth(t *testing.T) {
	var gotPath, gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"available"}`))
	}))
	defer server.Close()

	client, err := newMeilisearchClient(server.URL+"/meili", "secret-key", time.Second)
	if err != nil {
		t.Fatalf("newMeilisearchClient: %v", err)
	}
	if err := client.Health(context.Background()); err != nil {
		t.Fatalf("Health: %v", err)
	}
	if gotPath != "/meili/health" {
		t.Fatalf("request path = %q, want /meili/health", gotPath)
	}
	if gotAuth != "Bearer secret-key" {
		t.Fatalf("Authorization = %q, want Bearer secret-key", gotAuth)
	}
}

func TestMeilisearchClientCachesSettingsUntilTTLOrInvalidation(t *testing.T) {
	var gets atomic.Int32
	var maxHits atomic.Int32
	maxHits.Store(1000)

	client := newMeilisearchTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			gets.Add(1)
			_, _ = w.Write([]byte(`{"pagination":{"maxTotalHits":` + strings.TrimSpace(string(mustMarshalInt(maxHits.Load()))) + `}}`))
		case http.MethodPatch, http.MethodDelete:
			_, _ = w.Write([]byte(`{"taskUid":1}`))
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	now := time.Unix(1_700_000_000, 0)
	client.now = func() time.Time { return now }

	// Repeated reads within TTL hit the cache.
	for range 5 {
		s, err := client.GetSettings(t.Context(), "idx_a")
		if err != nil || s.Pagination.MaxTotalHits != 1000 {
			t.Fatalf("GetSettings(idx_a) = %+v, err=%v", s, err)
		}
	}
	if gets.Load() != 1 {
		t.Fatalf("GET /settings count = %d, want 1", gets.Load())
	}

	// A different UID fetches independently.
	if _, err := client.GetSettings(t.Context(), "idx_b"); err != nil {
		t.Fatal(err)
	}
	if gets.Load() != 2 {
		t.Fatalf("GET /settings after idx_b = %d, want 2", gets.Load())
	}

	// UpdateSettings invalidates idx_a immediately.
	maxHits.Store(2000)
	if _, err := client.UpdateSettings(t.Context(), "idx_a", map[string]any{"pagination": map[string]any{"maxTotalHits": 2000}}); err != nil {
		t.Fatal(err)
	}
	s, err := client.GetSettings(t.Context(), "idx_a")
	if err != nil || s.Pagination.MaxTotalHits != 2000 || gets.Load() != 3 {
		t.Fatalf("after UpdateSettings: hits=%d gets=%d err=%v", s.Pagination.MaxTotalHits, gets.Load(), err)
	}

	// Expiry refreshes idx_a.
	maxHits.Store(3000)
	now = now.Add(meilisearchSettingsCacheTTL + time.Second)
	s, err = client.GetSettings(t.Context(), "idx_a")
	if err != nil || s.Pagination.MaxTotalHits != 3000 || gets.Load() != 4 {
		t.Fatalf("after TTL expiry: hits=%d gets=%d err=%v", s.Pagination.MaxTotalHits, gets.Load(), err)
	}

	// DeleteIndex invalidates cached settings.
	if _, err := client.DeleteIndex(t.Context(), "idx_a"); err != nil {
		t.Fatal(err)
	}
	if _, err := client.GetSettings(t.Context(), "idx_a"); err != nil || gets.Load() != 5 {
		t.Fatalf("after DeleteIndex: gets=%d err=%v", gets.Load(), err)
	}
}

func mustMarshalInt(v int32) []byte {
	b, _ := json.Marshal(v)
	return b
}

func TestMeilisearchAddDocumentsGzipAnd415Fallback(t *testing.T) {
	// Build a realistic repetitive JSON batch well above meilisearchMinGzipBytes.
	docs := make([]map[string]any, 40)
	for i := range docs {
		docs[i] = map[string]any{
			"content_id": "movie:bench-" + string(mustMarshalInt(int32(i))),
			"title":      "Benchmark Feature Film",
			"overview":   "A veteran detective investigates a sprawling syndicate across nocturnal highways.",
		}
	}
	payload, _ := json.Marshal(docs)

	// 1. Gzip-capable Meilisearch receives Content-Encoding: gzip and smaller body.
	var wireBytes int
	var gotEnc string
	var decoded []map[string]any
	gzipClient := newMeilisearchTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotEnc = r.Header.Get("Content-Encoding")
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		wireBytes = len(raw)
		gz, err := gzip.NewReader(strings.NewReader(string(raw)))
		if err != nil {
			t.Errorf("gzip reader: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		defer func() { _ = gz.Close() }()
		if err := json.NewDecoder(gz).Decode(&decoded); err != nil {
			t.Errorf("decode gunzipped body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"taskUid":11}`))
	})
	ref, err := gzipClient.AddDocuments(t.Context(), "silo_idx", payload)
	if err != nil || ref.uid != 11 {
		t.Fatalf("AddDocuments gzip: ref=%+v err=%v", ref, err)
	}
	if gotEnc != "gzip" || len(decoded) != len(docs) || wireBytes >= len(payload)/2 {
		t.Fatalf("enc=%q decoded=%d wire=%d raw=%d", gotEnc, len(decoded), wireBytes, len(payload))
	}

	// 2. Server answering 415 triggers immediate raw fallback and sticky disable.
	var gzipAttempts, plainAttempts atomic.Int32
	fallbackClient := newMeilisearchTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Content-Encoding") == "gzip" {
			gzipAttempts.Add(1)
			w.WriteHeader(http.StatusUnsupportedMediaType)
			_, _ = w.Write([]byte(`{"message":"unsupported encoding","code":"invalid_content_type"}`))
			return
		}
		plainAttempts.Add(1)
		var batch []map[string]any
		if err := json.NewDecoder(r.Body).Decode(&batch); err != nil || len(batch) != len(docs) {
			t.Errorf("plain fallback decode: len=%d err=%v", len(batch), err)
		}
		_, _ = w.Write([]byte(`{"taskUid":12}`))
	})
	if ref, err := fallbackClient.AddDocuments(t.Context(), "silo_idx", payload); err != nil || ref.uid != 12 {
		t.Fatalf("first AddDocuments with 415 fallback: ref=%+v err=%v", ref, err)
	}
	if ref, err := fallbackClient.AddDocuments(t.Context(), "silo_idx", payload); err != nil || ref.uid != 12 {
		t.Fatalf("second AddDocuments after sticky disable: ref=%+v err=%v", ref, err)
	}
	if gzipAttempts.Load() != 1 || plainAttempts.Load() != 2 {
		t.Fatalf("attempts: gzip=%d plain=%d, want 1/2", gzipAttempts.Load(), plainAttempts.Load())
	}
}

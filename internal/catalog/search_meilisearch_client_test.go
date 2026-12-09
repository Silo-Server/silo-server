package catalog

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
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

// A gzip-capable Meilisearch receives document batches gzipped. One that
// answers 400 or 415 gets the same batch again as plain JSON, and once that is
// accepted, every later batch plain without another gzip attempt. A plain
// retry that also fails returns its own error and leaves gzip on.
func TestMeilisearchAddDocumentsGzipFallback(t *testing.T) {
	docs := make([]map[string]any, 40)
	for i := range docs {
		docs[i] = map[string]any{
			"content_id": "movie:" + strconv.Itoa(i),
			"title":      "Feature Film",
			"overview":   "A veteran detective investigates a sprawling syndicate across nocturnal highways.",
		}
	}
	payload, err := json.Marshal(docs)
	if err != nil {
		t.Fatal(err)
	}
	decodeBatch := func(r *http.Request) []map[string]any {
		body := r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			gz, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Errorf("gzip reader: %v", err)
				return nil
			}
			defer func() { _ = gz.Close() }()
			body = gz
		}
		var batch []map[string]any
		if err := json.NewDecoder(body).Decode(&batch); err != nil {
			t.Errorf("decode batch: %v", err)
		}
		return batch
	}

	var gotEncoding string
	var gotDocs int
	gzipClient := newMeilisearchTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotEncoding = r.Header.Get("Content-Encoding")
		gotDocs = len(decodeBatch(r))
		_, _ = w.Write([]byte(`{"taskUid":11}`))
	})
	if ref, err := gzipClient.AddDocuments(t.Context(), "silo_idx", payload); err != nil || ref.uid != 11 {
		t.Fatalf("AddDocuments = %+v, %v", ref, err)
	}
	if gotEncoding != "gzip" || gotDocs != len(docs) {
		t.Fatalf("Content-Encoding = %q with %d documents, want gzip with %d", gotEncoding, gotDocs, len(docs))
	}

	for _, status := range []int{http.StatusBadRequest, http.StatusUnsupportedMediaType} {
		var gzipAttempts, plainAttempts atomic.Int32
		var plainStatus atomic.Int32
		plainStatus.Store(http.StatusAccepted)
		fallbackClient := newMeilisearchTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Content-Encoding") == "gzip" {
				gzipAttempts.Add(1)
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"message":"unsupported encoding","code":"invalid_content_type"}`))
				return
			}
			plainAttempts.Add(1)
			if got := len(decodeBatch(r)); got != len(docs) {
				t.Errorf("plain batch has %d documents, want %d", got, len(docs))
			}
			w.WriteHeader(int(plainStatus.Load()))
			_, _ = w.Write([]byte(`{"taskUid":12,"message":"plain","code":"plain"}`))
		})

		plainStatus.Store(http.StatusServiceUnavailable)
		_, err := fallbackClient.AddDocuments(t.Context(), "silo_idx", payload)
		if httpErr, ok := errors.AsType[*meilisearchHTTPError](err); !ok || httpErr.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("gzip %d then plain 503: err = %v, want the plain retry's 503", status, err)
		}
		plainStatus.Store(http.StatusAccepted)
		for range 2 {
			if ref, err := fallbackClient.AddDocuments(t.Context(), "silo_idx", payload); err != nil || ref.uid != 12 {
				t.Fatalf("AddDocuments after gzip %d = %+v, %v", status, ref, err)
			}
		}
		if gzipAttempts.Load() != 2 || plainAttempts.Load() != 3 {
			t.Fatalf("after gzip %d: gzip attempts = %d, plain = %d, want 2 and 3", status, gzipAttempts.Load(), plainAttempts.Load())
		}
	}
}

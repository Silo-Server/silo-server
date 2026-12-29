package catalog

import (
	"net/http"
	"net/http/httptest"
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

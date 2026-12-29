package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestReadinessBoundsDatabaseOutageAndRecovers(t *testing.T) {
	t.Parallel()
	var available atomic.Bool
	h := NewReadyHandler(pingerFunc(func(ctx context.Context) error {
		if available.Load() {
			return nil
		}
		<-ctx.Done()
		return ctx.Err()
	}), nil)
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	client := server.Client()
	client.Timeout = 2 * time.Second

	started := time.Now()
	resp, err := client.Get(server.URL)
	if err != nil {
		t.Fatalf("readiness timed out instead of returning 503: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if elapsed := time.Since(started); elapsed >= 1500*time.Millisecond {
		t.Fatalf("readiness took %v; want an answer soon after the one-second budget", elapsed)
	}
	var body readyStatus
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusServiceUnavailable || body.Status != readyStatusError || body.Postgres == nil || *body.Postgres {
		t.Fatalf("database outage response = %d %+v", resp.StatusCode, body)
	}

	available.Store(true)
	recovered, err := client.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = recovered.Body.Close() }()
	body = readyStatus{}
	if err := json.NewDecoder(recovered.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if recovered.StatusCode != http.StatusOK || body.Status != readyStatusOK || body.Postgres != nil || body.S3 != nil || body.Artwork != nil {
		t.Fatalf("database recovery response = %d %+v", recovered.StatusCode, body)
	}
}

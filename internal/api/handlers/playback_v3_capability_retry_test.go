package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Silo-Server/silo-server/internal/nodeauth"
)

// Concurrent lookups for one node share a single fetch. A planning lookup with
// a short deadline can be the one that starts it; when its deadline passed, the
// transport-time lookup that joined failed with that deadline too, rejecting a
// node it had the budget to validate.
func TestSharedCapabilityFetchOutlivesTheLeadersDeadline(t *testing.T) {
	handler := newKeyedPlaybackHandler(nil)
	var fetches atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fetches.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"resolved": "none",
			"transformations": []map[string]any{
				{"name": "video_to_h264", "executor": "software", "recipe_version": "v3"},
			},
		})
	}))
	t.Cleanup(node.Close)

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderErr := make(chan error, 1)
	go func() {
		_, err := handler.lookupRemoteCapabilitiesV3(leaderCtx, nodeauth.TargetTranscode, node.URL, true)
		leaderErr <- err
	}()
	<-started

	joined := make(chan error, 1)
	go func() {
		_, err := handler.lookupRemoteCapabilitiesV3(context.Background(), nodeauth.TargetTranscode, node.URL, false)
		joined <- err
	}()
	// Whether the joiner reaches the shared fetch before or after the leader
	// leaves, the fetch must outlive the leader and answer the joiner.
	cancelLeader()
	if err := <-leaderErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader error = %v, want its own cancellation", err)
	}
	close(release)
	if err := <-joined; err != nil {
		t.Fatalf("joined lookup failed with the leader's error: %v", err)
	}
	if got := fetches.Load(); got != 1 {
		t.Fatalf("fetches = %d, want the joiner served by the one shared fetch", got)
	}
	if _, err := handler.lookupRemoteCapabilitiesV3(context.Background(), nodeauth.TargetTranscode, node.URL, true); err != nil {
		t.Fatalf("planning lookup after the shared fetch = %v, want the cached report", err)
	}
}

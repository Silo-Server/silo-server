package nodecontrol

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/opslog"
)

// A core that answers a config read with another node's document is not
// believed.
func TestClientRefusesAnotherNodesConfig(t *testing.T) {
	f := newControlFixture(t)
	f.addNode(7, "gpu-7")
	key8 := f.addNode(8, "gpu-8")
	// The core serves node 7's document whoever asks.
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		doc, err := f.server.nodeConfig(r.Context(), 7)
		if err != nil {
			t.Error(err)
		}
		_ = json.NewEncoder(w).Encode(doc)
	}))
	t.Cleanup(core.Close)
	client, err := NewClient(core.URL, key8)
	if err != nil {
		t.Fatal(err)
	}
	if doc, _, err := client.FetchConfig(t.Context(), ""); err == nil {
		t.Fatalf("node 8 took node 7's configuration: %+v", doc)
	}
}

// ShipLogs keeps every batch within the core's entry bound.
func TestShipLogsSplitsOversizedBatches(t *testing.T) {
	f := newControlFixture(t)
	key := f.addNode(7, "gpu-7")
	core := httptest.NewServer(f.handler)
	t.Cleanup(core.Close)
	client, err := NewClient(core.URL, key)
	if err != nil {
		t.Fatal(err)
	}
	entries := make([]opslog.Entry, 3*MaxLogBatchEntries)
	if err := client.ShipLogs(t.Context(), entries); err != nil {
		t.Fatalf("ShipLogs: %v", err)
	}
	if got := len(f.logs.batches["gpu-7#7"]); got != len(entries) {
		t.Fatalf("core stored %d entries, want %d", got, len(entries))
	}
}

// A new node compresses reports and logs for a new core, falls back to
// uncompressed bodies without error when an older core rejects gzip, and
// resumes gzip once FetchConfig sees the upgraded core advertise it.
func TestClientGzipNegotiationAndOldCoreFallback(t *testing.T) {
	f := newControlFixture(t)
	key := f.addNode(7, "gpu-7")
	var coreUpgraded atomic.Bool
	var gzipRequests, plainRequests atomic.Int32

	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == PathConfig {
			doc, err := f.server.nodeConfig(r.Context(), 7)
			if err != nil {
				t.Error(err)
			}
			if coreUpgraded.Load() {
				w.Header().Set(headerAcceptEncoding, "gzip")
			}
			_ = json.NewEncoder(w).Encode(doc)
			return
		}
		if r.Header.Get("Content-Encoding") == "gzip" {
			gzipRequests.Add(1)
			if !coreUpgraded.Load() {
				// Simulate an older core that feeds gzip bytes straight to json.Unmarshal.
				http.Error(w, "invalid report", http.StatusBadRequest)
				return
			}
		} else {
			plainRequests.Add(1)
		}
		f.handler.ServeHTTP(w, r)
	}))
	t.Cleanup(core.Close)

	client, err := NewClient(core.URL, key)
	if err != nil {
		t.Fatal(err)
	}
	reportOf := func(seq uint64) []byte {
		sessions := make([]nodesessions.SessionInfo, 10)
		for i := range sessions {
			sessions[i] = nodesessions.SessionInfo{
				SessionID:  "sess-" + strconv.Itoa(i),
				Type:       "transcode",
				MediaTitle: strings.Repeat("Feature Film ", 4),
				StartedAt:  time.Now().UTC().Format(time.RFC3339),
			}
		}
		raw, _ := json.Marshal(Report{BootID: "1800000000000000000", Seq: seq, Sessions: sessions})
		return raw
	}

	// Against an old core: first PostReport attempts gzip, gets 400 without
	// X-Silo-Accept-Encoding, disables gzip, and succeeds on immediate retry.
	if err := client.PostReport(t.Context(), reportOf(1)); err != nil {
		t.Fatalf("PostReport against old core: %v", err)
	}
	if gzipRequests.Load() != 1 || plainRequests.Load() != 1 {
		t.Fatalf("after first report: gzip=%d plain=%d, want 1/1", gzipRequests.Load(), plainRequests.Load())
	}
	// Subsequent calls stay plain without retrying.
	if err := client.PostReport(t.Context(), reportOf(2)); err != nil {
		t.Fatalf("second PostReport against old core: %v", err)
	}
	if gzipRequests.Load() != 1 || plainRequests.Load() != 2 {
		t.Fatalf("after second report: gzip=%d plain=%d, want 1/2", gzipRequests.Load(), plainRequests.Load())
	}

	// Once the core upgrades and FetchConfig sees X-Silo-Accept-Encoding: gzip,
	// PostReport and ShipLogs resume gzip compression cleanly.
	coreUpgraded.Store(true)
	if _, _, err := client.FetchConfig(t.Context(), ""); err != nil {
		t.Fatalf("FetchConfig after core upgrade: %v", err)
	}
	if err := client.PostReport(t.Context(), reportOf(3)); err != nil {
		t.Fatalf("PostReport after core upgrade: %v", err)
	}
	entries := make([]opslog.Entry, 20)
	for i := range entries {
		entries[i] = opslog.Entry{Timestamp: time.Now(), Level: "info", Component: "ffmpeg", Message: "encoded segment cleanly"}
	}
	if err := client.ShipLogs(t.Context(), entries); err != nil {
		t.Fatalf("ShipLogs after core upgrade: %v", err)
	}
	if gzipRequests.Load() != 3 || plainRequests.Load() != 2 {
		t.Fatalf("after core upgrade: gzip=%d plain=%d, want 3/2", gzipRequests.Load(), plainRequests.Load())
	}
	if got := len(f.logs.batches["gpu-7#7"]); got != 20 {
		t.Fatalf("stored logs = %d, want 20", got)
	}
}

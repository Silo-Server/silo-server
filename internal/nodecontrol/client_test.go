package nodecontrol

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/httpstream"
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
// resumes gzip once the cooldown has passed and FetchConfig sees the core
// advertise it.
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
	// Accept-Encoding, disables gzip, and succeeds on immediate retry.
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

	// A configuration answer from an upgraded replica does not end the
	// cooldown, since the next post can still reach an older one.
	coreUpgraded.Store(true)
	if _, _, err := client.FetchConfig(t.Context(), ""); err != nil {
		t.Fatalf("FetchConfig after core upgrade: %v", err)
	}
	if err := client.PostReport(t.Context(), reportOf(3)); err != nil {
		t.Fatalf("PostReport within the cooldown: %v", err)
	}
	if gzipRequests.Load() != 1 || plainRequests.Load() != 3 {
		t.Fatalf("within the cooldown: gzip=%d plain=%d, want 1/3", gzipRequests.Load(), plainRequests.Load())
	}

	// Once the cooldown has passed, PostReport and ShipLogs gzip again.
	client.plainUntil.Store(0)
	if err := client.PostReport(t.Context(), reportOf(4)); err != nil {
		t.Fatalf("PostReport after the cooldown: %v", err)
	}
	entries := make([]opslog.Entry, 20)
	for i := range entries {
		entries[i] = opslog.Entry{Timestamp: time.Now(), Level: "info", Component: "ffmpeg", Message: "encoded segment cleanly"}
	}
	if err := client.ShipLogs(t.Context(), entries); err != nil {
		t.Fatalf("ShipLogs after core upgrade: %v", err)
	}
	if gzipRequests.Load() != 3 || plainRequests.Load() != 3 {
		t.Fatalf("after the cooldown: gzip=%d plain=%d, want 3/3", gzipRequests.Load(), plainRequests.Load())
	}
	if got := len(f.logs.batches["gpu-7#7"]); got != 20 {
		t.Fatalf("stored logs = %d, want 20", got)
	}
}

// An older core charges a gzip log batch to the node's log byte budget before
// refusing it, so the plain resend can meet 429 where the batch alone fits.
// The node waits that out and keeps the batch, also on the log drain's single
// attempt at shutdown.
func TestShipLogsKeepsABatchAnOldCoreChargedTwice(t *testing.T) {
	backoff := plainLogResendBackoff
	plainLogResendBackoff = time.Millisecond
	t.Cleanup(func() { plainLogResendBackoff = backoff })

	entries := make([]opslog.Entry, 50)
	for i := range entries {
		entries[i] = opslog.Entry{Timestamp: time.Now(), Level: "info", Component: "ffmpeg", Message: "encoded segment " + strconv.Itoa(i)}
	}
	plain, err := json.Marshal(LogBatch{Entries: entries})
	if err != nil {
		t.Fatal(err)
	}
	compressed, ok := httpstream.GzipRequestBody(plain)
	if !ok {
		t.Fatal("log batch did not compress")
	}

	// The budget holds the plain batch and half the gzip one: enough for the
	// plain batch alone, not for both.
	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	logBytes := newNodeLimiter(nodeLogBytesRate, nodeLogBytesBurst)
	logBytes.now = func() time.Time { return time.Unix(0, clock.Load()) }
	if !logBytes.allowN(7, nodeLogBytesBurst-len(plain)-len(compressed)/2) {
		t.Fatal("could not spend the budget")
	}
	var gzipRequests, tooMany, stored atomic.Int32
	// oldCore is HandleLogs before gzip bodies: it charges the body as sent,
	// then decodes it as JSON.
	oldCore := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Encoding") == "gzip" {
			gzipRequests.Add(1)
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBodyBytes))
		if err != nil {
			http.Error(w, "invalid log batch", http.StatusBadRequest)
			return
		}
		if !logBytes.allowN(7, len(body)) {
			tooMany.Add(1)
			// The second Retry-After names passes before the node sends again.
			clock.Add(int64(time.Second))
			w.Header().Set("Retry-After", "1")
			http.Error(w, "too many log bytes", http.StatusTooManyRequests)
			return
		}
		var batch LogBatch
		if err := json.Unmarshal(body, &batch); err != nil {
			http.Error(w, "invalid log batch", http.StatusBadRequest)
			return
		}
		stored.Add(int32(len(batch.Entries)))
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(oldCore.Close)
	f := newControlFixture(t)
	client, err := NewClient(oldCore.URL, f.addNode(7, "gpu-7"))
	if err != nil {
		t.Fatal(err)
	}

	queued := make(chan opslog.Entry, len(entries))
	for _, entry := range entries {
		queued <- entry
	}
	stopped, stop := context.WithCancel(t.Context())
	stop()
	opslog.Ship(stopped, queued, MaxLogBatchEntries, time.Hour, client.ShipLogs)

	if gzipRequests.Load() != 1 || tooMany.Load() != 1 {
		t.Fatalf("gzip requests=%d, 429 answers=%d; want 1/1", gzipRequests.Load(), tooMany.Load())
	}
	if got := stored.Load(); got != int32(len(entries)) {
		t.Fatalf("old core stored %d entries at shutdown, want %d", got, len(entries))
	}
}

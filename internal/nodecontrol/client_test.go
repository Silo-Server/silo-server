package nodecontrol

import (
	"context"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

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
// At shutdown the log drain makes one attempt and stops waiting after its stop
// timeout. Here the budget refills 4.3 Retry-After units after the refusal and
// the drain waits 5: the node resends on each Retry-After and once more just
// before the deadline, and the batch arrives before the drain gives up.
func TestShipLogsKeepsABatchAnOldCoreChargedTwice(t *testing.T) {
	unit, lead := retryAfterUnit, lastLogResendLead
	retryAfterUnit, lastLogResendLead = 200*time.Millisecond, 80*time.Millisecond
	t.Cleanup(func() { retryAfterUnit, lastLogResendLead = unit, lead })
	stopTimeout := 5 * retryAfterUnit
	refill := 43 * retryAfterUnit / 10
	deficit := int(float64(nodeLogBytesRate) * refill.Seconds())

	// Messages that compress poorly, so the gzip body alone exceeds the
	// deficit and the budget held the plain batch before the refusal.
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 .,:;-_=+()[]{}/|!?@#$%^*~"
	rng := rand.New(rand.NewPCG(1, 2))
	message := make([]byte, 1600)
	entries := make([]opslog.Entry, MaxLogBatchEntries)
	for i := range entries {
		for j := range message {
			message[j] = alphabet[rng.IntN(len(alphabet))]
		}
		entries[i] = opslog.Entry{Timestamp: time.Now(), Level: "info", Component: "ffmpeg", Message: string(message)}
	}
	plain, err := json.Marshal(LogBatch{Entries: entries})
	if err != nil {
		t.Fatal(err)
	}
	compressed, ok := httpstream.GzipRequestBody(plain)
	if !ok || len(compressed) < deficit {
		t.Fatalf("gzip body is %d bytes, want at least the %d-byte deficit", len(compressed), deficit)
	}

	// The real limiter on the real clock, holding the plain batch and the
	// gzip one less the deficit.
	logBytes := newNodeLimiter(nodeLogBytesRate, nodeLogBytesBurst)
	if !logBytes.allowN(7, nodeLogBytesBurst-len(plain)-len(compressed)+deficit) {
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
	start := time.Now()
	opslog.Ship(stopped, queued, MaxLogBatchEntries, time.Hour, stopTimeout, client.ShipLogs)
	elapsed := time.Since(start)

	if gzipRequests.Load() != 1 || tooMany.Load() < 2 {
		t.Fatalf("gzip requests=%d, 429 answers=%d; want 1 and at least 2", gzipRequests.Load(), tooMany.Load())
	}
	if got := stored.Load(); got != int32(len(entries)) {
		t.Fatalf("old core stored %d entries at shutdown, want %d", got, len(entries))
	}
	if elapsed >= stopTimeout {
		t.Fatalf("the drain took %v, past its %v stop timeout", elapsed, stopTimeout)
	}
}

// A proxy's report that cannot carry every session must carry delivery
// records for the sessions it keeps only, since the core drops any other and
// counts it against the node; the cut must show on the node; and the tracker
// must hear which reports the core accepted, so that a failed report's records
// are sent again and an accepted report's are not.
func TestReporterCutsDeliveriesWithTheirSessionsAndAcknowledgesAcceptedReports(t *testing.T) {
	ctx := t.Context()
	const served = 40
	tracker := nodesessions.NewReportingTracker("http://edge-3:8090", "edge-3", "proxy")
	for i := range served {
		id := "play-" + strconv.Itoa(i)
		tracker.Hold(ctx, nodesessions.SessionInfo{SessionID: id, Type: "remux", StartedAtUnixNano: int64(i + 1)})
		tracker.RecordDelivery(id, httpstream.WholeStream)
	}
	core := &reportRecorder{err: context.DeadlineExceeded}
	reporter := NewReporter(core, nil, nil)
	reporter.SetSessionReports(tracker.ReportSnapshot)
	reporter.maxBody = 2048
	truncated := testutil.ToFloat64(nodeReportsTruncated)

	// send posts one report and returns it with the sessions whose records
	// it carries.
	send := func(step string) (Report, []string) {
		t.Helper()
		reporter.reportOnce(ctx)
		var report Report
		if err := json.Unmarshal(core.last, &report); err != nil {
			t.Fatal(err)
		}
		if !report.Truncated || len(report.Sessions) == 0 || len(report.Sessions) >= served {
			t.Fatalf("%s: truncated %v with %d of %d sessions, want a cut report", step, report.Truncated, len(report.Sessions), served)
		}
		if _, dropped := nodesessions.ScopeDeliveries(report.Deliveries, report.Sessions); dropped != 0 {
			t.Fatalf("%s: %d of %d delivery records are of sessions the report does not list", step, dropped, len(report.Deliveries))
		}
		ids := make([]string, 0, len(report.Deliveries))
		for _, record := range report.Deliveries {
			ids = append(ids, record.SessionID)
		}
		return report, ids
	}
	first, lost := send("a report the core never answers")
	if len(lost) != len(first.Sessions) {
		t.Fatalf("the report carries the records of %v for %d sessions, want one each", lost, len(first.Sessions))
	}
	core.err = nil
	if _, again := send("the next report"); !slices.Equal(again, lost) {
		t.Fatalf("after a failed report the next one carries the records of %v, want %v again", again, lost)
	}
	if _, after := send("the report after an accepted one"); len(after) != 0 {
		t.Fatalf("records the core accepted are sent again: %v", after)
	}
	if got := testutil.ToFloat64(nodeReportsTruncated) - truncated; got != 3 {
		t.Fatalf("the node counted %v truncated reports, want 3", got)
	}

	// A source that lists deliveries on their own is held to the same rule,
	// and every report is a shadow report when asked.
	separate := NewReporter(nil, func() []nodesessions.SessionInfo { return []nodesessions.SessionInfo{{SessionID: "listed"}} }, nil)
	separate.SetDeliveries(func() []nodesessions.DeliveryRecord {
		return []nodesessions.DeliveryRecord{
			{SessionID: "ended", Kind: nodesessions.DeliveryKindMedia, AgeMillis: 1},
			{SessionID: "listed", Kind: nodesessions.DeliveryKindMedia, AgeMillis: 5},
		}
	})
	separate.SetShadow(true)
	body, err := separate.next()
	if err != nil {
		t.Fatal(err)
	}
	var report Report
	if err := json.Unmarshal(body, &report); err != nil {
		t.Fatal(err)
	}
	if !report.Shadow || len(report.Deliveries) != 1 || report.Deliveries[0].SessionID != "listed" {
		t.Fatalf("shadow %v with deliveries %+v, want a shadow report with the listed session's record only", report.Shadow, report.Deliveries)
	}
}

// reportRecorder is a core that keeps the last report it was sent and answers
// it with err.
type reportRecorder struct {
	last []byte
	err  error
}

func (c *reportRecorder) PostReport(_ context.Context, report []byte) error {
	c.last = report
	return c.err
}

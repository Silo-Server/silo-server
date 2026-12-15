package autoscan

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/scantrigger"
)

func newStateSuppressor(t *testing.T) *RedisSuppressor {
	return testRedisSuppressor(t, miniredis.RunT(t))
}

func testRedisSuppressor(t *testing.T, server *miniredis.Miniredis) *RedisSuppressor {
	t.Helper()
	sup, err := NewRedisSuppressor(config.RedisConfig{URL: "redis://" + server.Addr() + "?read_timeout=5s"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sup.Close() })
	return sup
}

// fakeFS stands in for the library filesystem the service observes.
type fakeFS struct {
	files map[string]string // path -> state token
	dirs  map[string]bool
}

func newFakeFS() *fakeFS { return &fakeFS{files: map[string]string{}, dirs: map[string]bool{}} }

func (f *fakeFS) observe(path string) (string, bool) {
	if f.dirs[path] {
		return "", false
	}
	if state, ok := f.files[path]; ok {
		return state, true
	}
	return stateAbsent, true
}

func newDebounceService(store Store, q Queuer, sup suppressor, fs *fakeFS) *Service {
	svc := NewService(store, &fakeProvider{}, passthroughConnRes{}, fakeResolver{}, q, sup, nil)
	svc.observe = fs.observe
	return svc
}

func ingestFile(t *testing.T, svc *Service, eventType, path string) IngestResult {
	t.Helper()
	result, err := svc.IngestChanges(context.Background(), ChangeIngest{
		SourceID:          "s1",
		ProviderEventType: eventType,
		Changes:           []Change{{SourcePath: path, Scope: ChangeScopeFile}},
	})
	if err != nil {
		t.Fatalf("IngestChanges(%s): %v", eventType, err)
	}
	return result
}

func TestDebounceScansDeleteAfterImportWithinWindow(t *testing.T) {
	// Sonarr renames an episode (the new path is claimed and scanned), then
	// the episode file is deleted inside the debounce window. The delete is a
	// new change at the same path and must scan so the catalog drops it.
	const path = "/mnt/media/Better Call Saul (2015)/Season 01/S01E01 - Uno.mkv"
	fs := newFakeFS()
	fs.files[path] = "file:100:1"
	q := &recordingQueuer{}
	svc := newDebounceService(webhookTestStore(), q, newStateSuppressor(t), fs)

	if r := ingestFile(t, svc, "Rename", path); r.Enqueued != 1 || r.Suppressed != 0 {
		t.Fatalf("rename result = %+v, want one scan", r)
	}
	delete(fs.files, path)
	if r := ingestFile(t, svc, "EpisodeFileDelete", path); r.Enqueued != 1 || r.Suppressed != 0 {
		t.Fatalf("delete result = %+v, want one scan and no suppression", r)
	}
	// A redelivery of the same delete is a duplicate.
	if r := ingestFile(t, svc, "EpisodeFileDelete", path); r.Enqueued != 0 || r.Suppressed != 1 {
		t.Fatalf("duplicate delete result = %+v, want suppressed", r)
	}
	if len(q.enqueued) != 2 {
		t.Fatalf("enqueued = %+v, want 2 scans", q.enqueued)
	}
}

func TestDebounceScansReplacementAtSamePath(t *testing.T) {
	const path = "/mnt/media/Movie (2020)/Movie (2020).mkv"
	fs := newFakeFS()
	q := &recordingQueuer{}
	svc := newDebounceService(webhookTestStore(), q, newStateSuppressor(t), fs)

	steps := []struct {
		name  string
		state string // "" removes the file
		scan  bool
	}{
		{name: "import", state: "file:100:1", scan: true},
		{name: "duplicate import", state: "file:100:1", scan: false},
		{name: "replacement with new size and mtime", state: "file:200:2", scan: true},
		{name: "rewrite with new mtime only", state: "file:200:3", scan: true},
		{name: "delete", state: "", scan: true},
		{name: "re-import of the original file", state: "file:100:1", scan: true},
	}
	for _, step := range steps {
		if step.state == "" {
			delete(fs.files, path)
		} else {
			fs.files[path] = step.state
		}
		before := len(q.enqueued)
		r := ingestFile(t, svc, "Download", path)
		if scanned := len(q.enqueued) > before; scanned != step.scan {
			t.Fatalf("%s: scanned = %v, want %v (result %+v)", step.name, scanned, step.scan, r)
		}
	}
}

func TestDebounceNeverSuppressesExistingDirectoryReports(t *testing.T) {
	// A directory's own metadata cannot show a change deeper in its tree, so
	// repeated subtree reports always reach the queue, which coalesces them.
	const dir = "/mnt/media/Show"
	fs := newFakeFS()
	fs.dirs[dir] = true
	q := &recordingQueuer{}
	sup := newStateSuppressor(t)
	svc := newDebounceService(webhookTestStore(), q, sup, fs)

	for range 2 {
		result, err := svc.IngestChanges(context.Background(), ChangeIngest{
			SourceID:          "s1",
			ProviderEventType: "Download",
			Changes:           []Change{{SourcePath: dir, Scope: ChangeScopeSubtree}},
		})
		if err != nil {
			t.Fatalf("IngestChanges: %v", err)
		}
		if result.Enqueued != 1 || result.Suppressed != 0 {
			t.Fatalf("result = %+v, want one scan", result)
		}
	}
}

func TestDebounceScansSecondDeleteAfterDirectoryRecreated(t *testing.T) {
	// A series folder is deleted, re-created with new episodes, and deleted
	// again inside one window. The re-created directory's report must replace
	// the "absent" claim, or the second delete would match it and be dropped.
	const dir = "/mnt/media/Show"
	fs := newFakeFS()
	q := &recordingQueuer{}
	svc := newDebounceService(webhookTestStore(), q, newStateSuppressor(t), fs)
	report := func(step string) {
		t.Helper()
		result, err := svc.IngestChanges(context.Background(), ChangeIngest{
			SourceID:          "s1",
			ProviderEventType: "Download",
			Changes:           []Change{{SourcePath: dir, Scope: ChangeScopeSubtree}},
		})
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if result.Enqueued != 1 || result.Suppressed != 0 {
			t.Fatalf("%s: result = %+v, want one scan", step, result)
		}
	}

	report("first delete")
	fs.dirs[dir] = true
	report("re-created")
	delete(fs.dirs, dir)
	report("second delete")
}

func TestDebounceSecondDeleteAfterDirectoryRecreatedDuringRetry(t *testing.T) {
	const dir = "/mnt/media/Show"
	server := miniredis.RunT(t)
	fs := newFakeFS()
	in := ChangeIngest{SourceID: "s1", ProviderEventType: "Download", Changes: []Change{
		{SourcePath: dir, Scope: ChangeScopeSubtree},
	}}
	first := newDebounceService(webhookTestStore(), failingQueuer{}, testRedisSuppressor(t, server), fs)
	if r, err := first.IngestChanges(t.Context(), in); err != nil || !r.Pending {
		t.Fatalf("first delete = %+v, %v", r, err)
	}

	sup := testRedisSuppressor(t, server)
	second := newDebounceService(webhookTestStore(), &recordingQueuer{}, sup, fs)
	sup.wait = func(ctx context.Context) error {
		fs.dirs[dir] = true
		if r, err := second.IngestChanges(ctx, in); err != nil || r.Enqueued != 1 {
			t.Fatalf("recreated directory = %+v, %v", r, err)
		}
		return nil
	}
	if _, err := second.IngestChanges(t.Context(), in); err != nil || !fs.dirs[dir] {
		t.Fatalf("retry did not observe concurrent recreation: %v", err)
	}
	delete(fs.dirs, dir)
	if r, err := second.IngestChanges(t.Context(), in); err != nil || r.Enqueued != 1 {
		t.Fatalf("second delete = %+v, %v, want one scan", r, err)
	}
}

func TestPollOnceLegacyPathsClaimEachReportedPath(t *testing.T) {
	const e01, e02 = "/mnt/media/Show/S01/E01.mkv", "/mnt/media/Show/S01/E02.mkv"
	store := &fakeStore{
		settings: Settings{Enabled: true, DefaultPollIntervalSeconds: 600, DebounceSeconds: 60},
		sources: []Source{{
			ID: "s1", PluginID: "silo.autoscan.arr", CapabilityID: "arr", ConnectionID: strptr("c1"), Enabled: true,
		}},
	}
	prov := &fakeProvider{paths: map[string][]string{"arr": {e01, e02}}, nextMarker: "m1"}
	fs := newFakeFS()
	fs.files[e01] = "file:100:1"
	fs.files[e02] = "file:100:1"
	q := &recordingQueuer{}
	sup := newStateSuppressor(t)
	svc := newService(store, prov, q, sup)
	svc.observe = fs.observe

	if err := svc.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if len(q.enqueued) != 1 || q.enqueued[0].Path != "/mnt/media/Show/S01" {
		t.Fatalf("enqueued = %+v, want one directory scan", q.enqueued)
	}

	// The next window reports both again: E01 is unchanged, E02 was deleted.
	delete(fs.files, e02)
	if err := svc.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if len(q.enqueued) != 2 {
		t.Fatalf("enqueued = %+v, want the deletion to scan the directory again", q.enqueued)
	}
	ev := store.events[len(store.events)-1]
	if ev.ChangesResolved != 2 || ev.ScansSuppressed != 1 || ev.TargetsClaimed != 1 {
		t.Fatalf("second event = %+v, want 2 resolved, 1 suppressed, 1 target", ev)
	}
}

func TestDebounceRetriesAfterEnqueueFailure(t *testing.T) {
	const path = "/mnt/media/Movie/movie.mkv"
	fs := newFakeFS()
	fs.files[path] = "file:100:1"
	sup := newStateSuppressor(t)
	svc := newDebounceService(webhookTestStore(), failingQueuer{}, sup, fs)

	result, err := svc.IngestChanges(context.Background(), ChangeIngest{
		SourceID:          "s1",
		ProviderEventType: "Download",
		Changes:           []Change{{SourcePath: path, Scope: ChangeScopeFile}},
	})
	if err != nil {
		t.Fatalf("IngestChanges: %v", err)
	}
	if !result.Pending {
		t.Fatalf("result = %+v, want the delivery left pending for retry", result)
	}
	retry := newDebounceService(webhookTestStore(), &recordingQueuer{}, sup, fs)
	if r := ingestFile(t, retry, "Download", path); r.Enqueued != 1 {
		t.Fatalf("retry = %+v, want one scan", r)
	}
}

func TestObservePathStateReplacementWithSameSizeAndMtime(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "movie.mkv")
	mtime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	writeAt := func(p, body string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}

	writeAt(path, "abc")
	original, ok := observePathState(path)
	if !ok || original == stateAbsent {
		t.Fatalf("existing file = (%q, %v), want a file state", original, ok)
	}

	// An importer writes the new file beside the old one and renames it into
	// place: same path, same size, same modification time, different file. The
	// scan a report queues decides change by size and modification time, so
	// this reads as the same state.
	tmp := filepath.Join(dir, "movie.mkv.partial")
	writeAt(tmp, "xyz")
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	replaced, ok := observePathState(path)
	if !ok {
		t.Fatalf("replaced file = (%q, false), want debounceable", replaced)
	}
	if replaced != original {
		t.Fatalf("same-size, same-mtime replacement state = %q, want the original state %q", replaced, original)
	}
	if again, _ := observePathState(path); again != replaced {
		t.Fatalf("unchanged replacement state %q != %q", again, replaced)
	}
}

func TestRedisSuppressorWithoutRedisAlwaysScans(t *testing.T) {
	sup, err := NewRedisSuppressor(config.RedisConfig{})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if !sup.ShouldScan(t.Context(), suppressClaim{key: "7|/mnt/media/a.mkv", state: "file:1:1"}, time.Minute) {
			t.Fatal("suppressed a scan without Redis")
		}
	}
}

type interruptedQueuer struct {
	failingQueuer
	beforeFailure func()
}

func (q interruptedQueuer) EnqueueAutoscanScans(ctx context.Context, targets []scantrigger.Target, eventID int64) ([]scantrigger.EnqueueOutcome, error) {
	q.beforeFailure()
	return q.failingQueuer.EnqueueAutoscanScans(ctx, targets, eventID)
}

func TestDebounceRedeliveryBeforeFirstEnqueueCompletes(t *testing.T) {
	const path = "/mnt/media/Movie/movie.mkv"
	server := miniredis.RunT(t)
	fs := newFakeFS()
	fs.files[path] = "file:100:1"
	node := func(queue Queuer) *Service {
		return newDebounceService(webhookTestStore(), queue, testRedisSuppressor(t, server), fs)
	}
	second := node(&recordingQueuer{})
	second.suppress.(*RedisSuppressor).wait = func(context.Context) error { return nil }
	first := node(interruptedQueuer{beforeFailure: func() {
		// The first node has claimed the file but has neither queued a scan
		// nor had a chance to clean up. A retry must stand on its own.
		if r := ingestFile(t, second, "Download", path); r.Enqueued != 1 {
			t.Fatalf("redelivery = %+v, want one scan", r)
		}
	}})
	ingestFile(t, first, "Download", path)
	if r := ingestFile(t, second, "Download", path); r.Suppressed != 1 {
		t.Fatalf("duplicate after successful retry = %+v, want suppressed", r)
	}
}

func TestDebounceRetriesUnconfirmedClaimFromOlderNode(t *testing.T) {
	const path = "/mnt/media/Movie/movie.mkv"
	server := miniredis.RunT(t)
	// Older nodes wrote the observed state before enqueue, even on a crash.
	if err := server.Set("silo:autoscan:scanned:7|"+path, "absent"); err != nil {
		t.Fatal(err)
	}
	svc := newDebounceService(webhookTestStore(), &recordingQueuer{}, testRedisSuppressor(t, server), newFakeFS())
	if r := ingestFile(t, svc, "MovieFileDelete", path); r.Enqueued != 1 {
		t.Fatalf("redelivery after upgrade = %+v, want one scan", r)
	}
}

func TestDebounceConcurrentDeliveryWaitsForEnqueue(t *testing.T) {
	server := miniredis.RunT(t)
	first := testRedisSuppressor(t, server)
	second := testRedisSuppressor(t, server)
	claim := suppressClaim{key: "7|/movie.mkv", state: stateAbsent, pending: "first"}
	if !first.ShouldScan(t.Context(), claim, time.Minute) {
		t.Fatal("first report suppressed")
	}
	second.wait = func(context.Context) error {
		return first.Confirm(t.Context(), []suppressClaim{claim})
	}
	repeat := claim
	repeat.pending = "second"
	if second.ShouldScan(t.Context(), repeat, time.Minute) {
		t.Fatal("concurrent report scanned again after first enqueue succeeded")
	}
}

func TestDebounceAbandonedBatchWaitsOnlyOnce(t *testing.T) {
	server := miniredis.RunT(t)
	fs := newFakeFS()
	in := ChangeIngest{SourceID: "s1", ProviderEventType: "Download", Changes: []Change{
		{SourcePath: "/mnt/media/Movie/a.mkv", Scope: ChangeScopeFile},
		{SourcePath: "/mnt/media/Movie/b.mkv", Scope: ChangeScopeFile},
	}}
	first := newDebounceService(webhookTestStore(), failingQueuer{}, testRedisSuppressor(t, server), fs)
	if r, err := first.IngestChanges(t.Context(), in); err != nil || !r.Pending {
		t.Fatalf("first batch = %+v, %v", r, err)
	}
	sup := testRedisSuppressor(t, server)
	waits := 0
	sup.wait = func(context.Context) error { waits++; return nil }
	second := newDebounceService(webhookTestStore(), &recordingQueuer{}, sup, fs)
	if r, err := second.IngestChanges(t.Context(), in); err != nil || r.Enqueued != 2 || waits > 1 {
		t.Fatalf("retry = %+v, %v, waits = %d", r, err, waits)
	}
}

func TestDebounceConfirmsEnqueueAfterWebhookDisconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	svc := newDebounceService(webhookTestStore(), &recordingQueuer{afterEnqueue: cancel}, newStateSuppressor(t), newFakeFS())
	in := ChangeIngest{SourceID: "s1", ProviderEventType: "MovieFileDelete", Changes: []Change{
		{SourcePath: "/mnt/media/Movie/a.mkv", Scope: ChangeScopeFile},
	}}
	if r, err := svc.IngestChanges(ctx, in); err != nil || r.Enqueued != 1 {
		t.Fatalf("first delivery = %+v, %v", r, err)
	}
	if r, err := svc.IngestChanges(t.Context(), in); err != nil || r.Suppressed != 1 {
		t.Fatalf("repeat after disconnect = %+v, %v, want suppressed", r, err)
	}
}

func TestDebounceStalledConfirmationKeepsEnqueue(t *testing.T) {
	redisServer := miniredis.RunT(t)
	sup := testRedisSuppressor(t, redisServer)
	var stalled atomic.Bool
	q := &recordingQueuer{afterEnqueue: func() {
		redisServer.Server().SetPreHook(func(*server.Peer, string, ...string) bool {
			stalled.Store(true)
			return true // Consume the command without replying.
		})
	}}
	svc := newDebounceService(webhookTestStore(), q, sup, newFakeFS())
	start := time.Now()
	r := ingestFile(t, svc, "MovieFileDelete", "/mnt/media/Movie/movie.mkv")
	if !stalled.Load() {
		t.Fatal("confirmation never reached Redis")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second || r.Enqueued != 1 || r.Pending {
		t.Fatalf("delivery returned %+v after %v, want successful enqueue within confirmation budget", r, elapsed)
	}
}

package recommendations

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/config"
)

func TestEmbeddingRunsWaitForSavedSettingsToApply(t *testing.T) {
	running := config.RecommendationsConfig{EmbeddingProviderID: "first", EmbeddingModel: "old"}
	unavailable := errors.New("settings unavailable")
	for _, tc := range []struct {
		name    string
		change  func(*config.RecommendationsConfig)
		loadErr error
		want    error
	}{
		{name: "model", change: func(c *config.RecommendationsConfig) { c.EmbeddingModel = "new" }, want: ErrEmbeddingSettingsPendingRestart},
		{name: "address", change: func(c *config.RecommendationsConfig) { c.EmbeddingBaseURL = "https://provider.example" }, want: ErrEmbeddingSettingsPendingRestart},
		{name: "settings unreadable", loadErr: unavailable, want: unavailable},
		// Applied live. With no endpoint the engine returns
		// ErrNoEmbeddingProvider, which shows the run got past the check.
		{name: "provider and key at the same address", change: func(c *config.RecommendationsConfig) {
			c.EmbeddingProviderID, c.EmbeddingAuthToken = "second", "rotated"
		}, want: ErrNoEmbeddingProvider},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saved := running
			if tc.change != nil {
				tc.change(&saved)
			}
			engine := (&Engine{cfg: running}).WithSavedConfig(func(context.Context) (config.RecommendationsConfig, error) {
				return saved, tc.loadErr
			})
			w := &Worker{engine: engine}
			if _, err := w.doEmbeddings(t.Context(), nil); !errors.Is(err, tc.want) {
				t.Errorf("full run: %v, want %v", err, tc.want)
			}
			want := tc.want
			if errors.Is(want, ErrEmbeddingSettingsPendingRestart) {
				want = nil // Idle catch-ups skip a planned pause.
			}
			if _, err := w.doEmbedMissing(t.Context(), nil); !errors.Is(err, want) {
				t.Errorf("catch-up: %v, want %v", err, want)
			}
		})
	}
}

// fakeLocker grants or refuses every lock and records what was asked of it.
type fakeLocker struct {
	mu       sync.Mutex
	held     bool  // another server holds every lock
	err      error // taking a lock fails
	keys     []int64
	released int
}

func (l *fakeLocker) TryLock(_ context.Context, key int64) (clusterLock, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.keys = append(l.keys, key)
	if l.err != nil || l.held {
		return nil, false, l.err
	}
	return fakeClusterLock{take: l.TryLock, release: func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.released++
	}}, true, nil
}

// fakeClusterLock is a test clusterLock. Its extra keys go through take, as
// if each were a lock of its own.
type fakeClusterLock struct {
	take    func(ctx context.Context, key int64) (clusterLock, bool, error)
	release func()
}

func (l fakeClusterLock) TryAlso(ctx context.Context, key int64) (func(), bool, error) {
	other, acquired, err := l.take(ctx, key)
	if err != nil || !acquired {
		return nil, false, err
	}
	return other.Release, true, nil
}

func (l fakeClusterLock) Check(context.Context) error { return nil }

func (l fakeClusterLock) Release() { l.release() }

func newJobTestWorker(locker jobLocker, history JobHistory) *Worker {
	w := &Worker{
		locker:                locker,
		running:               make(map[JobName]bool),
		profileRefreshCh:      make(chan profileRefreshRequest, 1),
		profileRefreshPending: make(map[string]struct{}),
	}
	if history != nil {
		w.history = history
	}
	return w
}

type countsResult struct {
	Done   int `json:"done"`
	Failed int `json:"failed"`
}

func (r countsResult) failures() int { return r.Failed }

// closedPoolEngine returns an engine whose every database call fails.
func closedPoolEngine(t *testing.T) *Engine {
	t.Helper()
	pool, err := pgxpool.New(t.Context(), "postgres://silo@127.0.0.1:1/silo")
	if err != nil {
		t.Fatal(err)
	}
	pool.Close()
	return NewEngine(pool, nil, nil, nil, nil, config.RecommendationsConfig{})
}

// recordingStaleMarker records stale marks and how many refreshes were
// already queued when each one happened.
type recordingStaleMarker struct {
	w            *Worker
	calls        int
	queuedBefore []int
	ctxErrs      []error
	err          error
}

func (m *recordingStaleMarker) MarkProfileStale(ctx context.Context, _ int, _ string) error {
	m.calls++
	m.ctxErrs = append(m.ctxErrs, ctx.Err())
	if m.w != nil {
		m.queuedBefore = append(m.queuedBefore, len(m.w.profileRefreshCh))
	}
	return m.err
}

func newRefreshTestWorker() (*Worker, *recordingStaleMarker) {
	w := newJobTestWorker(&fakeLocker{}, nil)
	w.engine = &Engine{}
	marker := &recordingStaleMarker{w: w}
	w.staleMarker = marker
	return w, marker
}

// takeQueued drains one queued refresh, failing when none is queued, and
// releases its pending key as the refresh loop would.
func takeQueued(t *testing.T, w *Worker) profileRefreshRequest {
	t.Helper()
	select {
	case req := <-w.profileRefreshCh:
		w.clearProfileRefreshPending(profileRefreshKey(req.userID, req.profileID))
		return req
	default:
		t.Fatal("no profile refresh was queued")
		return profileRefreshRequest{}
	}
}

func assertNothingQueued(t *testing.T, w *Worker, stage string) {
	t.Helper()
	select {
	case req := <-w.profileRefreshCh:
		t.Fatalf("%s: queued %+v, want nothing", stage, req)
	default:
	}
}

// Schedules come from stored settings at startup, so one that cannot be parsed
// must return an error: a panic there keeps the server from starting.
func TestNewWorkerRejectsMalformedSchedule(t *testing.T) {
	const valid = "0 3 * * *"
	if _, err := NewWorker(closedPoolEngine(t), valid, valid, valid, "TZ=UTC", 0); err == nil {
		t.Fatal("NewWorker accepted a time zone prefix with no schedule")
	}
}

// NotifySignalsChanged writes the durable stale mark before it queues the
// in-memory refresh, so a server that dies with the request queued still
// leaves the mark for another server's sweep. A failed mark still queues.
func TestNotifySignalsChangedMarksStaleThenQueues(t *testing.T) {
	w, marker := newRefreshTestWorker()
	w.NotifySignalsChanged(t.Context(), 7, "p")
	if marker.calls != 1 || marker.queuedBefore[0] != 0 {
		t.Fatalf("marks = %d, refreshes queued before the mark = %v; want one mark before any refresh", marker.calls, marker.queuedBefore)
	}
	if req := takeQueued(t, w); req.userID != 7 || req.profileID != "p" {
		t.Fatalf("queued %+v", req)
	}

	marker.err = errors.New("database down")
	w.NotifySignalsChanged(t.Context(), 7, "p")
	if marker.calls != 2 {
		t.Fatalf("marks = %d, want 2", marker.calls)
	}
	takeQueued(t, w)

	for _, bad := range []struct {
		userID    int
		profileID string
	}{{0, "p"}, {7, ""}} {
		w.NotifySignalsChanged(t.Context(), bad.userID, bad.profileID)
	}
	if marker.calls != 2 {
		t.Fatalf("marks for invalid profiles = %d, want none", marker.calls-2)
	}
	assertNothingQueued(t, w, "invalid profiles")

	// Callers hold a nil *Worker when recommendations are disabled.
	var disabled *Worker
	disabled.NotifySignalsChanged(t.Context(), 7, "p")
	disabled.RequestReadRefresh(t.Context(), 7, "p")
}

// A refresh that fails marks the profile stale again, with a live context
// even when the refresh's own context ended, so the stale sweep retries it.
func TestRefreshProfileMarksStaleAgainWhenItFails(t *testing.T) {
	w, marker := newRefreshTestWorker()
	marker.w = nil
	w.engine = closedPoolEngine(t)
	if err := w.refreshProfile(t.Context(), nil, 7, "p"); err == nil {
		t.Fatal("refresh against a closed database succeeded")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := w.refreshProfile(ctx, nil, 7, "p"); err == nil {
		t.Fatal("refresh with an ended context succeeded")
	}
	if marker.calls != 2 || marker.ctxErrs[0] != nil || marker.ctxErrs[1] != nil {
		t.Fatalf("marks = %d with context errors %v; want two marks with live contexts", marker.calls, marker.ctxErrs)
	}
}

// A profile another server is refreshing is not rebuilt here: the refresh
// reads nothing, marks the profile stale for the sweep, and releases its
// pending key. Concurrent refreshes could otherwise finish out of order and
// leave the older one's rows.
func TestRefreshProfileDefersToAnotherServersRefresh(t *testing.T) {
	w, marker := newRefreshTestWorker()
	marker.w = nil
	locker := &fakeLocker{held: true}
	w.locker = locker
	// The engine has no repo, so a refresh that went ahead would panic.

	if err := w.refreshProfile(t.Context(), nil, 7, "p"); !errors.Is(err, errProfileRefreshElsewhere) {
		t.Fatalf("refresh while another server holds the lock = %v, want errProfileRefreshElsewhere", err)
	}
	if marker.calls != 1 {
		t.Fatalf("stale marks = %d, want 1 so the sweep runs the profile again", marker.calls)
	}
	if !slices.Equal(locker.keys, []int64{profileRefreshLock(7, "p")}) {
		t.Fatalf("locks tried %#x, want only the profile's refresh lock", locker.keys)
	}

	key := profileRefreshKey(7, "p")
	if !w.claimProfileRefresh(key) {
		t.Fatal("claim failed")
	}
	_ = w.runProfileRefresh(t.Context(), nil, 7, "p", w.refreshProfile)
	if !w.claimProfileRefresh(key) {
		t.Fatal("a deferred refresh kept its pending key")
	}
	if profileRefreshLock(7, "p") == profileRefreshLock(7, "q") || profileRefreshLock(7, "p") == profileRefreshLock(8, "p") {
		t.Fatal("different profiles share a refresh lock")
	}
}

func TestEmbeddingRetryWaitsForRestart(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	cfg := config.RecommendationsConfig{EmbeddingModel: "old", EmbeddingBaseURL: server.URL}
	engine := NewEngine(nil, nil, nil, nil, nil, cfg)
	engine.WithSavedConfig(func(context.Context) (config.RecommendationsConfig, error) {
		saved := cfg
		if calls.Load() > 0 {
			saved.EmbeddingModel = "new"
		}
		return saved, nil
	})
	store := newFakeEmbeddingStore(testIDs("item-", 10)...)
	backfill := newTestBackfill(store, engine.embClient, nil)
	err := backfill.run(t.Context(), true)
	if !errors.Is(err, ErrEmbeddingSettingsPendingRestart) || calls.Load() != 1 {
		t.Fatalf("calls = %d, error = %v, want one call then pending restart", calls.Load(), err)
	}
}

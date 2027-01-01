package recommendations

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/config"
)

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

func (l fakeClusterLock) poolWriter(fallback externalPoolWriter) externalPoolWriter { return fallback }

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
	if _, err := NewWorker(closedPoolEngine(t), valid, valid, valid, "TZ=UTC", valid, 0); err == nil {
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

func TestProfileRefreshKeepsRetryRequestedWhileLockWasBusy(t *testing.T) {
	w, _ := newRefreshTestWorker()
	ctx := t.Context()
	if !w.claimProfileRefresh(profileRefreshKey(7, "p")) {
		t.Fatal("could not claim profile refresh")
	}
	calls := 0
	err := w.runProfileRefresh(ctx, nil, 7, "p", func(ctx context.Context, _ clusterLock, userID int, profileID string) error {
		calls++
		if calls == 1 {
			w.RequestProfileRefresh(ctx, userID, profileID)
			return errProfileRefreshElsewhere
		}
		return nil
	})
	if err != nil || calls != 2 {
		t.Fatalf("refresh ran %d times, err=%v", calls, err)
	}
	assertNothingQueued(t, w, "retry completed")
}

// The stale sweep holds a cluster lock that an embeddings reset waits for, so
// a busy profile asked for again must not start another refresh past its
// deadline.
func TestBusyProfileRefreshStopsAtTheSweepDeadline(t *testing.T) {
	w, _ := newRefreshTestWorker()
	if !w.claimProfileRefresh(profileRefreshKey(7, "p")) {
		t.Fatal("could not claim profile refresh")
	}
	calls := 0
	err := w.runProfileRefreshUntil(t.Context(), nil, 7, "p", func(ctx context.Context, _ clusterLock, userID int, profileID string) error {
		calls++
		w.RequestProfileRefresh(ctx, userID, profileID)
		return errProfileRefreshElsewhere
	}, time.Now().Add(-time.Second))
	if !errors.Is(err, errProfileRefreshElsewhere) || calls != 1 {
		t.Fatalf("refresh ran %d times past the deadline, err=%v", calls, err)
	}
	if !w.claimProfileRefresh(profileRefreshKey(7, "p")) {
		t.Fatal("the profile stayed pending, so no later refresh could run")
	}
}

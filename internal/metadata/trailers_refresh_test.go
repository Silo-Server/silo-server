package metadata

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// waitForProcess blocks until the detached on-demand refresh has called
// Process, so a queued test does not leak a goroutine into the next one.
func waitForProcess(t *testing.T, started <-chan struct{}) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the on-demand refresh to start")
	}
}

// waitForOnDemandIdle blocks until no on-demand refresh holds an in-process
// claim. The claim is released in the detached goroutine's defer, slightly
// after Process returns, and a still-held claim silently drops the next
// refresh — so a test that queues twice has to wait for it.
func waitForOnDemandIdle(t *testing.T, s *MetadataService) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		s.onDemandRefresh.mu.Lock()
		running := len(s.onDemandRefresh.running)
		s.onDemandRefresh.mu.Unlock()
		if running == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("timed out waiting for on-demand refresh claims to clear")
}

// newTrailersHarness returns a harness holding the matched movie "movie-1".
func newTrailersHarness() *testHarness {
	h := newTestHarness()
	h.itemRepo.items["movie-1"] = &models.MediaItem{ContentID: "movie-1", Type: "movie", Status: "matched"}
	return h
}

// succeedTrailersRefresh makes the next refreshes succeed and returns a
// channel closed when the first one starts.
func succeedTrailersRefresh(h *testHarness) <-chan struct{} {
	started := make(chan struct{})
	h.service.hooks.process = func(_ context.Context, req ProcessRequest) (*ProcessResult, error) {
		close(started)
		return &ProcessResult{ContentID: req.ContentID, Updated: true}, nil
	}
	return started
}

// forbidTrailersRefresh fails the test if a refresh starts.
func forbidTrailersRefresh(t *testing.T, h *testHarness, what string) {
	h.service.hooks.process = func(_ context.Context, req ProcessRequest) (*ProcessResult, error) {
		t.Errorf("%s must not start a refresh (content_id %s)", what, req.ContentID)
		return &ProcessResult{ContentID: req.ContentID, Updated: true}, nil
	}
}

// failTrailersRefresh makes every refresh fail as if the provider were down.
func failTrailersRefresh(h *testHarness) {
	h.service.hooks.process = func(_ context.Context, _ ProcessRequest) (*ProcessResult, error) {
		return nil, errors.New("tmdb is unreachable")
	}
}

// requestTrailers asks for a trailer refresh of movie-1 and fails the test
// unless it succeeds with status want.
func requestTrailers(t *testing.T, h *testHarness, want, what string) TrailerRefreshOutcome {
	t.Helper()
	outcome, err := h.service.RequestTrailersRefresh(context.Background(), "movie-1", catalog.AccessFilter{})
	if err != nil || outcome.Status != want {
		t.Fatalf("%s = %+v, err = %v; want status %q", what, outcome, err, want)
	}
	return outcome
}

// The weekly slot pays for work actually done. When the refresh it started
// fails — a provider outage, a timeout — the slot goes back so the viewer can
// retry now instead of waiting out a window in which nothing was fetched.
func TestRequestTrailersRefreshReleasesSlotWhenRefreshFails(t *testing.T) {
	h := newTrailersHarness()
	now := time.Date(2026, 8, 2, 12, 0, 0, 0, time.UTC)
	h.itemRepo.now = func() time.Time { return now }
	failTrailersRefresh(h)

	released := h.itemRepo.expectTrailersRelease()
	requestTrailers(t, h, TrailerRefreshStatusQueued, "request")
	select {
	case <-released:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the failed refresh to release the cooldown slot")
	}
	if stored := h.itemRepo.trailersStoredAt("movie-1"); stored != nil {
		t.Fatalf("failed refresh left the slot consumed until %s", stored)
	}
	waitForOnDemandIdle(t, h.service)

	// The very next request wins the gate again, with no clock movement.
	started := succeedTrailersRefresh(h)
	requestTrailers(t, h, TrailerRefreshStatusQueued, "retry after a failed refresh")
	waitForProcess(t, started)
}

// The release is guarded on the timestamp the failing request wrote, so a
// release that lands after the window lapsed and a newer request claimed the
// slot must leave that newer claim alone — otherwise the late write would hand
// out a free extra refresh.
//
// The newer claim is taken against the gate directly rather than through
// RequestTrailersRefresh: the point under test is the timestamp guard, and
// driving it through the public API would only exercise the in-process dedup.
func TestRequestTrailersRefreshReleaseDoesNotClobberNewerClaim(t *testing.T) {
	h := newTrailersHarness()
	ctx := context.Background()
	now := time.Date(2026, 8, 2, 12, 0, 0, 0, time.UTC)
	h.itemRepo.now = func() time.Time { return now }

	// Hold the failing request's release until a newer claim is in place.
	gate := make(chan struct{})
	h.itemRepo.trailersReleaseGate = gate

	failed := make(chan struct{})
	h.service.hooks.process = func(_ context.Context, _ ProcessRequest) (*ProcessResult, error) {
		close(failed)
		return nil, errors.New("tmdb is unreachable")
	}

	released := h.itemRepo.expectTrailersRelease()
	requestTrailers(t, h, TrailerRefreshStatusQueued, "first request")
	waitForProcess(t, failed)

	// The window lapses and a later request wins the gate afresh.
	now = now.Add(TrailerRefreshCooldown + time.Second)
	newClaimAt := now
	claimed, claimedAt, err := h.itemRepo.TryClaimTrailersRefresh(ctx, "movie-1", TrailerRefreshCooldown)
	if err != nil || !claimed || claimedAt == nil {
		t.Fatalf("newer claim = %v, at = %v, err = %v", claimed, claimedAt, err)
	}

	// Only now does the first request's release land.
	close(gate)
	select {
	case <-released:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the late release")
	}
	waitForOnDemandIdle(t, h.service)

	stored := h.itemRepo.trailersStoredAt("movie-1")
	if stored == nil {
		t.Fatal("the late release cleared a slot claimed by a newer request")
	}
	if !stored.Equal(newClaimAt) {
		t.Fatalf("stored timestamp = %s, want the newer claim %s", stored, newClaimAt)
	}
}

// The detached goroutine does not survive a restart, so winning the gate also
// records durable debt: a process that dies mid-refresh leaves work the refresh
// worker picks up instead of an item locked out for the window having fetched
// nothing.
func TestRequestTrailersRefreshRecordsDurableDebt(t *testing.T) {
	h := newTrailersHarness()
	debts := newFakeRefreshDebtRepo()
	h.service.refreshDebtRepo = debts

	started := succeedTrailersRefresh(h)
	requestTrailers(t, h, TrailerRefreshStatusQueued, "request")

	debt, err := debts.GetTarget(context.Background(), RefreshTargetItem, "movie-1")
	if err != nil {
		t.Fatalf("queued request must leave durable debt behind: %v", err)
	}
	if !hasRefreshDebtReason(debt.ReasonMask, RefreshDebtReasonTrailersRequested) {
		t.Fatalf("reason mask = %d, want the trailers-requested reason set", debt.ReasonMask)
	}
	// Nothing is wrong with the item, so the row must not sit in a band that
	// front-runs genuine debt.
	if debt.Priority != refreshDebtPriority(0) {
		t.Fatalf("priority = %d, want the default band %d", debt.Priority, refreshDebtPriority(0))
	}
	waitForProcess(t, started)
	waitForOnDemandIdle(t, h.service)
}

// An admin lock on the videos field makes mergeAndPersist skip the item_videos
// write, so a refresh started for one would "succeed" having saved nothing and
// charge the viewer a week for it. The preflight has to catch that before the
// slot is consumed.
func TestRequestTrailersRefreshLockedVideosDoesNotConsumeCooldownSlot(t *testing.T) {
	h := newTestHarness()
	h.itemRepo.items["movie-1"] = &models.MediaItem{
		ContentID:    "movie-1",
		Type:         "movie",
		Status:       "matched",
		LockedFields: []int{int(FieldVideos)},
	}
	forbidTrailersRefresh(t, h, "a videos-locked item")

	// Reuses "disabled" rather than a new status: clients treat unknown
	// statuses as a dead end, and "trailers cannot be fetched for this item"
	// is exactly what disabled already means to a viewer.
	requestTrailers(t, h, TrailerRefreshStatusDisabled, "request")
	if got := h.itemRepo.trailersClaimCount(); got != 0 {
		t.Fatalf("a videos-locked item consumed the cooldown slot %d times, want 0", got)
	}
	waitForOnDemandIdle(t, h.service)

	// Unlocking lets the very next request through, proving the slot was never
	// touched.
	h.itemRepo.items["movie-1"] = &models.MediaItem{ContentID: "movie-1", Type: "movie", Status: "matched"}
	started := succeedTrailersRefresh(h)
	requestTrailers(t, h, TrailerRefreshStatusQueued, "request after unlocking")
	waitForProcess(t, started)
}

// Item detail hides videos the viewer's libraries turned off, so a viewer who
// can open only such a library is told trailers are disabled instead of
// spending the item's weekly slot on videos they will not see.
func TestRequestTrailersRefreshCountsOnlyTheViewersLibraries(t *testing.T) {
	h := newTrailersHarness()
	h.service.folderRepo = &fakeMetadataFolderRepo{folders: map[int]*models.MediaFolder{
		1: {ID: 1, Enabled: true},
		2: {ID: 2, Enabled: true, TrailerKinds: []string{"trailer"}},
	}}
	for id := 1; id <= 2; id++ {
		if err := h.libraryRepo.Upsert(context.Background(), "movie-1", id, time.Now()); err != nil {
			t.Fatalf("seed library: %v", err)
		}
	}
	forbidTrailersRefresh(t, h, "a viewer whose libraries turned videos off")
	for name, viewer := range map[string]catalog.AccessFilter{
		"library with videos off": {AllowedLibraryIDs: []int{1}},
		"none of the libraries":   {AllowedLibraryIDs: []int{3}},
	} {
		outcome, err := h.service.RequestTrailersRefresh(context.Background(), "movie-1", viewer)
		if err != nil || outcome.Status != TrailerRefreshStatusDisabled {
			t.Fatalf("viewer of %s = %+v, err = %v; want disabled", name, outcome, err)
		}
	}
	if got := h.itemRepo.trailersClaimCount(); got != 0 {
		t.Fatalf("slot claimed %d times, want 0", got)
	}

	started := succeedTrailersRefresh(h)
	requestTrailers(t, h, TrailerRefreshStatusQueued, "unrestricted viewer")
	waitForProcess(t, started)
	waitForOnDemandIdle(t, h.service)
}

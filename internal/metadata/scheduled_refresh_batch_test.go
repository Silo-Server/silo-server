package metadata

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// sweepCountingRefreshDebtRepo counts series-wide episode debt sweeps, which
// always start by snapshotting the series' episode debt.
type sweepCountingRefreshDebtRepo struct {
	*fakeRefreshDebtRepo
	sweepMu sync.Mutex
	sweeps  map[string]int
}

func newSweepCountingRefreshDebtRepo() *sweepCountingRefreshDebtRepo {
	return &sweepCountingRefreshDebtRepo{
		fakeRefreshDebtRepo: newFakeRefreshDebtRepo(),
		sweeps:              make(map[string]int),
	}
}

func (r *sweepCountingRefreshDebtRepo) SnapshotEpisodeDebts(ctx context.Context, seriesID string) (map[string]string, error) {
	r.sweepMu.Lock()
	r.sweeps[seriesID]++
	r.sweepMu.Unlock()
	return r.fakeRefreshDebtRepo.SnapshotEpisodeDebts(ctx, seriesID)
}

func (r *sweepCountingRefreshDebtRepo) sweepCount(seriesID string) int {
	r.sweepMu.Lock()
	defer r.sweepMu.Unlock()
	return r.sweeps[seriesID]
}

// seedSeriesSyncCounters wires a target-refresh harness whose provider covers
// S05E03 and S05E04 and counts the series-wide link passes and debt sweeps.
func seedSeriesSyncCounters(t *testing.T) (*testHarness, string, string, *atomic.Int32, *sweepCountingRefreshDebtRepo) {
	t.Helper()
	provider := &targetRefreshProvider{
		seasons: []SeasonResult{{SeasonNumber: 5, Title: "Provider Season 5"}},
		episodesBySeason: map[int][]EpisodeResult{
			5: {
				{SeasonNumber: 5, EpisodeNumber: 3, Title: "Provider Episode 3", Overview: "Episode 3 overview"},
				{SeasonNumber: 5, EpisodeNumber: 4, Title: "Provider Episode 4", Overview: "Episode 4 overview"},
			},
		},
	}
	h, seriesID, seasonID, _ := seedTargetRefreshHarness(provider)
	debts := newSweepCountingRefreshDebtRepo()
	h.service.refreshDebtRepo = debts
	linkPasses := &atomic.Int32{}
	h.service.hooks.ensureSeriesEpisodeLinks = func(context.Context, string) error {
		linkPasses.Add(1)
		return nil
	}
	return h, seriesID, seasonID, linkPasses, debts
}

// failingStaleIDRepo fails every stale provider ID lookup after the first,
// which lets a two-language refresh write its first language and then fail.
type failingStaleIDRepo struct {
	*fakeStaleIDRepo
	calls atomic.Int32
}

func (r *failingStaleIDRepo) GetByContentID(ctx context.Context, contentID string) ([]*models.StaleMediaID, error) {
	if r.calls.Add(1) > 1 {
		return nil, errors.New("stale id lookup failed")
	}
	return r.fakeStaleIDRepo.GetByContentID(ctx, contentID)
}

func TestScheduledRefreshBatchSyncsSeriesWhenALaterLanguageFails(t *testing.T) {
	h, seriesID, _, linkPasses, debts := seedSeriesSyncCounters(t)
	ctx := context.Background()
	h.libraryRepo.setMetadataLanguages(seriesID, []string{"en", "fr"}, nil)
	h.service.staleIDRepo = &failingStaleIDRepo{fakeStaleIDRepo: newFakeStaleIDRepo()}

	batchCtx, flush := h.service.BeginScheduledRefreshBatch(ctx)
	if err := h.service.RefreshScheduledTargetForLibrary(batchCtx, RefreshTargetEpisode, "episode-s05e04", 0, ""); err == nil {
		t.Fatal("RefreshScheduledTarget succeeded, want the second language's lookup error")
	}
	updated, err := h.service.episodeRepo.GetBySeriesAndNumber(ctx, seriesID, 5, 4)
	if err != nil {
		t.Fatalf("GetBySeriesAndNumber S05E04: %v", err)
	}
	if updated.Overview != "Episode 4 overview" {
		t.Fatalf("S05E04 overview = %q, want the first language's rows written", updated.Overview)
	}

	flush(ctx)

	if got := linkPasses.Load(); got != 1 {
		t.Fatalf("series link passes after the flush = %d, want 1 for the rows the first language wrote", got)
	}
	assertEpisodeFailureDebtKept(t, debts.fakeRefreshDebtRepo, "episode-s05e04")
}

// assertEpisodeFailureDebtKept checks that a batch flush left the failure an
// episode target recorded during the batch in place.
func assertEpisodeFailureDebtKept(t *testing.T, debts *fakeRefreshDebtRepo, episodeID string) {
	t.Helper()
	debt, err := debts.GetTarget(context.Background(), RefreshTargetEpisode, episodeID)
	if err != nil {
		t.Fatalf("debt for failed target %s after the flush: %v", episodeID, err)
	}
	if !hasRefreshDebtReason(debt.ReasonMask, RefreshDebtReasonRefreshFailure) || debt.LastError == "" {
		t.Fatalf("debt for failed target %s after the flush = reason %d, last_error %q; want the recorded failure kept",
			episodeID, debt.ReasonMask, debt.LastError)
	}
}

func TestScheduledRefreshBatchKeepsFailureDebtOfAFailedSibling(t *testing.T) {
	provider := &targetRefreshProvider{
		episodesBySeason: map[int][]EpisodeResult{
			5: {{SeasonNumber: 5, EpisodeNumber: 3, Title: "Provider Episode 3", Overview: "Episode 3 overview"}},
		},
	}
	h, seriesID, _, _ := seedTargetRefreshHarness(provider)
	debts := newSweepCountingRefreshDebtRepo()
	h.service.refreshDebtRepo = debts
	ctx := context.Background()

	batchCtx, flush := h.service.BeginScheduledRefreshBatch(ctx)
	if err := h.service.RefreshScheduledTargetForLibrary(batchCtx, RefreshTargetEpisode, "episode-s05e03", 0, ""); err != nil {
		t.Fatalf("RefreshScheduledTarget S05E03: %v", err)
	}
	if err := h.service.RefreshScheduledTargetForLibrary(batchCtx, RefreshTargetEpisode, "episode-s05e04", 0, ""); err == nil {
		t.Fatal("RefreshScheduledTarget S05E04 succeeded, want no provider metadata")
	}
	assertEpisodeFailureDebtKept(t, debts.fakeRefreshDebtRepo, "episode-s05e04")

	flush(ctx)

	// The sibling's success queued a sweep of the whole series. That sweep must
	// not turn the failed episode's row back into a plain success.
	if got := debts.sweepCount(seriesID); got != 1 {
		t.Fatalf("series debt sweeps after the flush = %d, want 1", got)
	}
	assertEpisodeFailureDebtKept(t, debts.fakeRefreshDebtRepo, "episode-s05e04")
}

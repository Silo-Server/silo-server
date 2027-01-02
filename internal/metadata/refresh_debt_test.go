package metadata

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/models"
)

// A refresh refused because it would merge a delegated curator's item onto an
// item outside their libraries must not become refresh debt: the debt retry
// runs as automatic work with no curator scope and would perform that merge.
func TestCurationScopeRefusalLeavesNoRefreshDebt(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		failures int
	}{
		{"curation scope refusal", fmt.Errorf("reanchor provider content id: %w", access.ErrMetadataCurationScope), 0},
		{"provider failure", errors.New("provider unavailable"), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newFakeItemRepo()
			repo.items["movie-1"] = &models.MediaItem{ContentID: "movie-1", Type: "movie"}
			s := &MetadataService{itemRepo: repo}
			s.recordRefreshFailure(t.Context(), "movie-1", tc.err, true)
			if got := repo.items["movie-1"].RefreshFailures; got != tc.failures {
				t.Fatalf("refresh failures = %d, want %d", got, tc.failures)
			}
		})
	}
}

// slowSweepRefreshDebtRepo keeps a series' debt pass busy past the refresh's
// time limit. Like the database, its snapshot and its settling writes fail on a
// finished context.
type slowSweepRefreshDebtRepo struct{ contextRefreshDebtRepo }

func (r slowSweepRefreshDebtRepo) SnapshotEpisodeDebts(ctx context.Context, seriesID string) (map[string]string, error) {
	<-time.After(metadataOnDemandRefreshTimeout + time.Second)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return r.fakeRefreshDebtRepo.SnapshotEpisodeDebts(ctx, seriesID)
}

func (r slowSweepRefreshDebtRepo) MarkTargetSuccess(ctx context.Context, targetType, contentID string, priority int, reasonMask int64, nextRefreshAt time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.fakeRefreshDebtRepo.MarkTargetSuccess(ctx, targetType, contentID, priority, reasonMask, nextRefreshAt)
}

func (r slowSweepRefreshDebtRepo) DeleteTargetDebt(ctx context.Context, targetType, contentID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.fakeRefreshDebtRepo.DeleteTargetDebt(ctx, targetType, contentID)
}

// A season refresh that stored its episodes but reached its time limit in the
// series' debt pass must be tried again later. If its row stayed due,
// every page view would refresh the season again; if it were settled as a
// success, nothing would be sure to finish the pass that was cut off.
func TestSeasonCutOffInSeriesPassIsRetriedLater(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _, seasonID, _ := seedTargetRefreshHarness(&targetRefreshProvider{
			episodesBySeason: map[int][]EpisodeResult{
				5: {{SeasonNumber: 5, EpisodeNumber: 3, Title: "Provider Episode 3", Overview: "Episode 3 overview"}},
			},
		})
		debts := newFakeRefreshDebtRepo()
		h.service.refreshDebtRepo = slowSweepRefreshDebtRepo{contextRefreshDebtRepo{debts}}
		if err := h.service.RequestStaleMetadataRefresh(t.Context(), RefreshTargetSeason, seasonID); err != nil {
			t.Fatal(err)
		}
		// The refresh runs in the background, so outlast it.
		<-time.After(time.Hour)

		episode, err := h.service.episodeRepo.GetByID(t.Context(), "episode-s05e03")
		if err != nil || episode.Title != "Provider Episode 3" {
			t.Fatalf("episode = %+v, error %v, want the provider's title stored", episode, err)
		}
		debt, err := debts.GetTarget(t.Context(), RefreshTargetSeason, seasonID)
		if err != nil || debt.LastError == "" || !debt.NextRefreshAt.After(time.Now()) {
			t.Fatalf("season debt = %+v, error %v, want a recorded failure that is due later", debt, err)
		}
	})
}

func TestRefreshDebtReasonsForItem(t *testing.T) {
	for _, tc := range []struct {
		name          string
		item          models.MediaItem
		want, wantNot []int64
		wantNone      bool
	}{
		{
			name: "matched item with failures and missing core metadata",
			item: models.MediaItem{Status: "matched", TmdbID: "123", EpisodeMetadataIncomplete: true, RefreshFailures: 2},
			// Episode incomplete stays on episode targets.
			want:    []int64{RefreshDebtReasonRefreshFailure, RefreshDebtReasonCoreMetadataIncomplete},
			wantNot: []int64{RefreshDebtReasonEpisodeIncomplete},
		},
		{
			name:     "unmatched item with only a failure owes nothing",
			item:     models.MediaItem{Status: "pending", RefreshFailures: 1},
			wantNone: true,
		},
		{
			name: "missing TMDB beside other provider IDs",
			item: models.MediaItem{Type: "series", Status: "matched", TvdbID: "420105", ImdbID: "tt18076310", TmdbID: ""},
			want: []int64{RefreshDebtReasonProviderIDIncomplete},
		},
		{
			name:    "missing TMDB without alternate IDs",
			item:    models.MediaItem{Type: "series", Status: "matched", TmdbID: ""},
			wantNot: []int64{RefreshDebtReasonProviderIDIncomplete},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mask := refreshDebtReasonsForItem(&tc.item)
			if tc.wantNone && mask != 0 {
				t.Fatalf("reason mask = %d, want none", mask)
			}
			for _, reason := range tc.want {
				if !hasRefreshDebtReason(mask, reason) {
					t.Fatalf("reason mask = %d, want reason %d", mask, reason)
				}
			}
			for _, reason := range tc.wantNot {
				if hasRefreshDebtReason(mask, reason) {
					t.Fatalf("reason mask = %d, did not want reason %d", mask, reason)
				}
			}
		})
	}
}

func TestRefreshDebtReasonMaskValuesAreStable(t *testing.T) {
	tests := map[string]int64{
		"episode_incomplete":       1,
		"stale_provider_id":        2,
		"refresh_failure":          4,
		"core_metadata_incomplete": 8,
		"provider_id_incomplete":   16,
	}
	got := map[string]int64{
		"episode_incomplete":       RefreshDebtReasonEpisodeIncomplete,
		"stale_provider_id":        RefreshDebtReasonStaleProviderID,
		"refresh_failure":          RefreshDebtReasonRefreshFailure,
		"core_metadata_incomplete": RefreshDebtReasonCoreMetadataIncomplete,
		"provider_id_incomplete":   RefreshDebtReasonProviderIDIncomplete,
	}
	for name, want := range tests {
		if got[name] != want {
			t.Fatalf("%s mask = %d, want %d", name, got[name], want)
		}
	}
}

func TestNextRefreshDelaySchedule(t *testing.T) {
	cases := []struct {
		reasonMask int64
		attempts   int
		want       time.Duration
	}{
		// Episode-incomplete debt: stepped backoff up to the terminal cap...
		{RefreshDebtReasonEpisodeIncomplete, 0, 24 * time.Hour},
		{RefreshDebtReasonEpisodeIncomplete, 1, 24 * time.Hour},
		{RefreshDebtReasonEpisodeIncomplete, 2, 3 * 24 * time.Hour},
		// ...then we give up: episode-incomplete debt goes terminal at attempt 3+.
		{RefreshDebtReasonEpisodeIncomplete, 3, refreshDebtTerminalDelay},
		{RefreshDebtReasonEpisodeIncomplete, 4, refreshDebtTerminalDelay},
		// Non-episode reasons keep the full stepped backoff first.
		{RefreshDebtReasonCoreMetadataIncomplete, 2, 3 * 24 * time.Hour},
		{RefreshDebtReasonCoreMetadataIncomplete, 3, 7 * 24 * time.Hour},
		{RefreshDebtReasonCoreMetadataIncomplete, 4, 14 * 24 * time.Hour},
		{RefreshDebtReasonCoreMetadataIncomplete, 5, 30 * 24 * time.Hour},
		// ...then core and failure debt goes terminal too (#5461).
		{RefreshDebtReasonRefreshFailure | RefreshDebtReasonCoreMetadataIncomplete, 8, refreshDebtTerminalDelay},
		// A row is parked only once every reason on it has used up its attempts.
		{RefreshDebtReasonEpisodeIncomplete | RefreshDebtReasonCoreMetadataIncomplete, 7, 30 * 24 * time.Hour},
		{RefreshDebtReasonProviderIDIncomplete | RefreshDebtReasonCoreMetadataIncomplete, 8, 30 * 24 * time.Hour},
	}
	for _, tc := range cases {
		if got := nextRefreshDelay(tc.reasonMask, tc.attempts); got != tc.want {
			t.Fatalf("reasons=%d attempts=%d delay=%s want %s", tc.reasonMask, tc.attempts, got, tc.want)
		}
	}
}

// Attempts spent on missing details don't park a refresh that starts failing: it
// keeps the last normal step once. A failing episode lookup never parks, or it
// would miss the checks a TBA title gets after it airs.
func TestNewFailureIsNotParkedByEarlierAttempts(t *testing.T) {
	h := newTestHarness()
	debts := newFakeRefreshDebtRepo()
	h.service.refreshDebtRepo = debts
	h.itemRepo.items["movie"] = &models.MediaItem{ContentID: "movie", Type: "movie", Status: "matched", TmdbID: "1"}
	for _, tc := range []struct {
		targetType string
		reasonMask int64
		wantDays   []int // the wait after each failure in a row
	}{
		{RefreshTargetItem, RefreshDebtReasonCoreMetadataIncomplete, []int{30, 90}},
		{RefreshTargetEpisode, RefreshDebtReasonEpisodeIncomplete, []int{30, 30}},
	} {
		key := fakeRefreshDebtKey(tc.targetType, "movie")
		debts.debts[key] = &models.MetadataRefreshDebt{
			TargetType: tc.targetType, ContentID: "movie", Priority: refreshDebtTerminalPriority,
			ReasonMask: tc.reasonMask, AttemptCount: refreshDebtFruitlessAttempts,
		}
		for i, want := range tc.wantDays {
			if err := h.service.syncRefreshDebtTargetFailure(t.Context(), tc.targetType, "movie", ErrMetadataNotFound, false); err != nil {
				t.Fatal(err)
			}
			debt := debts.debts[key]
			if days := int(time.Until(debt.NextRefreshAt).Round(time.Hour).Hours() / 24); days != want || (debt.Priority == refreshDebtTerminalPriority) != (want == 90) {
				t.Errorf("%s failure %d: priority %d in %d days, want %d days", tc.targetType, i+1, debt.Priority, days, want)
			}
		}
	}
}

// Opening a series page for an incomplete episode queues a series parked for
// missing details, which has not tried that episode, but not one parked for its
// episodes, or every view would refresh it again.
func TestViewQueuesParkedSeriesOnlyForNewEpisodeDebt(t *testing.T) {
	for reasonMask, wantPriority := range map[int64]int{
		RefreshDebtReasonCoreMetadataIncomplete:                                      300,
		RefreshDebtReasonCoreMetadataIncomplete | RefreshDebtReasonEpisodeIncomplete: refreshDebtTerminalPriority,
	} {
		now := time.Now()
		debts := newFakeRefreshDebtRepo()
		debts.debts["series"] = &models.MetadataRefreshDebt{
			TargetType: RefreshTargetItem, ContentID: "series", ReasonMask: reasonMask,
			Priority: refreshDebtTerminalPriority, AttemptCount: refreshDebtFruitlessAttempts,
			// Attempted just now, so a view may raise it but not start a refresh.
			LastAttemptAt: &now, NextRefreshAt: now.Add(refreshDebtTerminalDelay),
		}
		s := &MetadataService{refreshDebtRepo: debts}
		if err := s.RequestStaleMetadataRefresh(t.Context(), RefreshTargetItem, "series"); err != nil {
			t.Fatal(err)
		}
		if got := debts.debts["series"].Priority; got != wantPriority {
			t.Errorf("reasons %d: priority %d after a view, want %d", reasonMask, got, wantPriority)
		}
	}
}

// A parked TBA episode is looked up again soon after it airs and never twice
// for the same check, and no check delays a refresh that was due sooner (#5531).
func TestParkedProvisionalTitleIsCheckedAfterAiring(t *testing.T) {
	const day = 24 * time.Hour
	windowEnd := EpisodeRecentStillWindow + time.Minute
	for _, tc := range []struct {
		name      string
		title     string
		now, want time.Duration // since the air date
	}{
		// 9pm in New York on the air date is 26 hours after it in UTC.
		{"synced the evening it airs", "TBA", 27 * time.Hour, 2 * day},
		{"still TBA at a check", "TBD", 2 * day, 4 * day},
		{"still TBA at the last check", "TBA", 18 * day, windowEnd},
		{"airs in a year", "TBA", -365 * day, -365*day + refreshDebtTerminalDelay},
		{"titled, missing its still", "Pilot", 27 * time.Hour, windowEnd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				airDate := time.Now().Add(-tc.now)
				episodes := newFakeEpisodeRepo()
				episodes.episodes["ep"] = &models.Episode{ContentID: "ep", Title: tc.title, TmdbID: "1", AirDate: &airDate}
				debts := newFakeRefreshDebtRepo()
				debts.debts[fakeRefreshDebtKey(RefreshTargetEpisode, "ep")] = &models.MetadataRefreshDebt{
					TargetType: RefreshTargetEpisode, ContentID: "ep", AttemptCount: refreshDebtEpisodeTerminalAttempts,
				}
				s := &MetadataService{episodeRepo: episodes, refreshDebtRepo: debts}
				if err := s.syncRefreshDebtForEpisode(t.Context(), "ep"); err != nil {
					t.Fatal(err)
				}
				debt, err := debts.GetTarget(t.Context(), RefreshTargetEpisode, "ep")
				if err != nil {
					t.Fatal(err)
				}
				if got := debt.NextRefreshAt.Sub(airDate); got != tc.want {
					t.Fatalf("next refresh %s after the air date, want %s", got, tc.want)
				}
			})
		})
	}
}

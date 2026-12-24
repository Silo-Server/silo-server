package metadata

import (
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
		{RefreshDebtReasonRefreshFailure, 5, 30 * 24 * time.Hour},
		// ...then core and failure debt goes terminal too (#5461).
		{RefreshDebtReasonCoreMetadataIncomplete, 6, refreshDebtTerminalDelay},
		{RefreshDebtReasonRefreshFailure | RefreshDebtReasonCoreMetadataIncomplete, 6, refreshDebtTerminalDelay},
		{RefreshDebtReasonEpisodeIncomplete | RefreshDebtReasonCoreMetadataIncomplete, 5, 30 * 24 * time.Hour},
		{RefreshDebtReasonEpisodeIncomplete | RefreshDebtReasonCoreMetadataIncomplete, 6, refreshDebtTerminalDelay},
		// A reason that can still be fixed keeps the row on the normal backoff.
		{RefreshDebtReasonProviderIDIncomplete | RefreshDebtReasonCoreMetadataIncomplete, 6, 30 * 24 * time.Hour},
		{RefreshDebtReasonStaleProviderID, 6, 30 * 24 * time.Hour},
		{refreshDebtReasonSavedMatch | RefreshDebtReasonRefreshFailure, 6, 30 * 24 * time.Hour},
	}
	for _, tc := range cases {
		if got := nextRefreshDelay(tc.reasonMask, tc.attempts); got != tc.want {
			t.Fatalf("reasons=%d attempts=%d delay=%s want %s", tc.reasonMask, tc.attempts, got, tc.want)
		}
	}
}

// Parked debt sorts below everything still worth trying (#5461).
func TestParkedDebtPriority(t *testing.T) {
	core, failure, ids := RefreshDebtReasonCoreMetadataIncomplete, RefreshDebtReasonRefreshFailure, RefreshDebtReasonProviderIDIncomplete
	for _, tc := range []struct {
		reasonMask int64
		attempts   int
		want       int
	}{
		{core, 5, 150},
		{core, 6, refreshDebtTerminalPriority},
		{core | failure, 5, 200},
		{core | failure, 6, refreshDebtTerminalPriority},
		{core | RefreshDebtReasonEpisodeIncomplete, 5, 150},
		{core | RefreshDebtReasonEpisodeIncomplete, 6, refreshDebtTerminalPriority},
		{core | ids, 6, 240},
		{RefreshDebtReasonEpisodeIncomplete, 3, refreshDebtTerminalPriority},
	} {
		if got := effectiveRefreshDebtPriority(tc.reasonMask, tc.attempts); got != tc.want {
			t.Errorf("reasons=%d attempts=%d priority=%d want %d", tc.reasonMask, tc.attempts, got, tc.want)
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

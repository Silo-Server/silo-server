package metadata

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// A refresh that moves its item onto another before failing counts the
// failure on the item it moved to, but leaves that item's live refresh claim
// to the worker holding it: recording the failure on the debt row would end
// the claim, and the other worker's refresh could then run twice.
func TestMovedRefreshFailureKeepsAnotherWorkersClaim(t *testing.T) {
	const from, to = "movie-tmdb-100", "movie-tmdb-200"
	for _, tc := range []struct {
		name      string
		lease     time.Duration
		wantClaim bool
	}{
		{name: "live claim stays", lease: time.Hour, wantClaim: true},
		{name: "expired claim is settled", lease: -time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness()
			debts := newFakeRefreshDebtRepo()
			h.service.refreshDebtRepo = debts
			h.itemRepo.items[to] = &models.MediaItem{ContentID: to, Type: "movie", Title: "Film", Status: "matched", TmdbID: "200"}
			claimed, lease := time.Now().Add(-time.Minute), time.Now().Add(tc.lease)
			debts.debts[fakeRefreshDebtKey(RefreshTargetItem, to)] = &models.MetadataRefreshDebt{
				TargetType: RefreshTargetItem, ContentID: to, ReasonMask: RefreshDebtReasonRefreshFailure,
				ClaimedAt: &claimed, LeaseExpiresAt: &lease,
			}
			failed := errors.New("provider unavailable")
			h.service.hooks.process = func(context.Context, ProcessRequest) (*ProcessResult, error) {
				return &ProcessResult{ContentID: to}, failed
			}
			if err := h.service.refreshItem(t.Context(), ProcessRequest{ContentID: from, Mode: ModeManualRefresh}, true); !errors.Is(err, failed) {
				t.Fatalf("refreshItem = %v, want the pass's error", err)
			}
			if got := h.itemRepo.items[to].RefreshFailures; got != 1 {
				t.Errorf("refresh failures on %s = %d, want 1", to, got)
			}
			debt := debts.debts[fakeRefreshDebtKey(RefreshTargetItem, to)]
			if held := debt != nil && debt.ClaimedAt != nil; held != tc.wantClaim {
				t.Errorf("claim on %s held = %v, want %v", to, held, tc.wantClaim)
			}
		})
	}
}

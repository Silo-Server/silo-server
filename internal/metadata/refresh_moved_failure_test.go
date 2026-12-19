package metadata

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// A refresh that moves its item onto another before failing counts the
// failure on the item it moved to, but leaves that item's refresh debt alone:
// its claim, reasons and schedule are that item's.
func TestMovedRefreshFailureLeavesTheDestinationsDebt(t *testing.T) {
	const from, to = "movie-tmdb-100", "movie-tmdb-200"
	h := newTestHarness()
	debts := newFakeRefreshDebtRepo()
	h.service.refreshDebtRepo = debts
	h.itemRepo.items[to] = &models.MediaItem{ContentID: to, Type: "movie", Title: "Film", Status: "matched", TmdbID: "200"}
	claimed, lease := time.Now().Add(-time.Minute), time.Now().Add(time.Hour)
	destination := &models.MetadataRefreshDebt{
		TargetType: RefreshTargetItem, ContentID: to, ReasonMask: RefreshDebtReasonTrailersRequested,
		NextRefreshAt: time.Now(), ClaimedAt: &claimed, LeaseExpiresAt: &lease,
	}
	stored := *destination
	debts.debts[fakeRefreshDebtKey(RefreshTargetItem, to)] = destination
	failed := errors.New("provider unavailable")
	h.service.hooks.process = func(context.Context, ProcessRequest) (*ProcessResult, error) {
		return &ProcessResult{ContentID: to}, failed
	}

	err := h.service.refreshItem(t.Context(), ProcessRequest{ContentID: from, Mode: ModeManualRefresh}, true)
	if !errors.Is(err, failed) {
		t.Fatalf("refreshItem = %v, want the pass's error", err)
	}
	if got := MovedContentID(err); got != to {
		t.Errorf("MovedContentID(err) = %q, want %q", got, to)
	}
	if got := h.itemRepo.items[to].RefreshFailures; got != 1 {
		t.Errorf("refresh failures on %s = %d, want 1", to, got)
	}
	if got := debts.debts[fakeRefreshDebtKey(RefreshTargetItem, to)]; got == nil || *got != stored {
		t.Errorf("debt on %s = %+v, want it untouched: %+v", to, got, stored)
	}
}

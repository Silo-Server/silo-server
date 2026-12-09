package metadata

import (
	"context"
	"errors"
	"strconv"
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
		status    string
		lease     time.Duration
		wantClaim bool
		noDebt    bool // no debt reason survives the failure
		wantGone  bool
		trailers  bool // the row holds a viewer's trailer request
	}{
		{name: "live claim stays", status: "matched", lease: time.Hour, wantClaim: true},
		{name: "expired claim is settled", status: "matched", lease: -time.Hour},
		// A provisional destination isn't matched yet, so the failure leaves
		// it no debt reason; the claimed row still isn't deleted.
		{name: "live claim on a row with no reason left stays", status: "unmatched", lease: time.Hour, wantClaim: true, noDebt: true},
		{name: "unclaimed row with no reason left goes", status: "unmatched", lease: -time.Hour, noDebt: true, wantGone: true},
		// A viewer's trailer request on the row waits for that row's own refresh.
		{name: "pending trailer request stays", status: "unmatched", lease: -time.Hour, noDebt: true, trailers: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness()
			debts := newFakeRefreshDebtRepo()
			h.service.refreshDebtRepo = debts
			h.itemRepo.items[to] = &models.MediaItem{ContentID: to, Type: "movie", Title: "Film", Status: tc.status, TmdbID: "200", ImdbID: "tt0000200", TvdbID: "300"}
			claimed, lease := time.Now().Add(-time.Minute), time.Now().Add(tc.lease)
			debts.debts[fakeRefreshDebtKey(RefreshTargetItem, to)] = &models.MetadataRefreshDebt{
				TargetType: RefreshTargetItem, ContentID: to, ReasonMask: RefreshDebtReasonRefreshFailure | trailerBit(tc.trailers),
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
			if tc.trailers && (debt == nil || debt.ReasonMask&RefreshDebtReasonTrailersRequested == 0) {
				t.Errorf("debt on %s = %+v, want the trailer request kept", to, debt)
			}
			if tc.wantGone {
				if debt != nil {
					t.Errorf("debt on %s = %+v, want the row with no reason and no live claim deleted", to, debt)
				}
				return
			}
			if held := debt != nil && debt.ClaimedAt != nil; held != tc.wantClaim {
				t.Errorf("claim on %s held = %v, want %v", to, held, tc.wantClaim)
			}
			if !tc.noDebt && (debt == nil || debt.AttemptCount != 1 || debt.LastAttemptAt == nil) {
				t.Errorf("debt on %s = %+v, want the failed attempt recorded", to, debt)
			}
		})
	}
}

// MarkFailureKeepingLiveClaim records the failure and keeps a claim whose
// lease hasn't expired in one statement; MarkFailure ends it.
func TestMarkFailureKeepingLiveClaimDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	debts := NewRefreshDebtRepository(pool)
	contentID := "movie-claim-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM metadata_refresh_debt WHERE content_id = $1`, contentID)
	})
	claim := func(lease string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE metadata_refresh_debt SET claimed_at = NOW(), lease_expires_at = NOW() + $2::interval
			WHERE target_type = 'item' AND content_id = $1`, contentID, lease); err != nil {
			t.Fatal(err)
		}
	}
	read := func() (claimed bool, attempts int, lastError string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT claimed_at IS NOT NULL, attempt_count, last_error FROM metadata_refresh_debt
			WHERE target_type = 'item' AND content_id = $1`, contentID).Scan(&claimed, &attempts, &lastError); err != nil {
			t.Fatal(err)
		}
		return
	}
	retry := time.Now().Add(time.Hour)
	if err := debts.MarkFailure(ctx, contentID, 100, RefreshDebtReasonRefreshFailure, retry, 1, "first"); err != nil {
		t.Fatal(err)
	}

	claim("1 hour")
	if err := debts.MarkFailureKeepingLiveClaim(ctx, contentID, 100, RefreshDebtReasonRefreshFailure, retry, 2, "moved"); err != nil {
		t.Fatal(err)
	}
	if claimed, attempts, lastError := read(); !claimed || attempts != 2 || lastError != "moved" {
		t.Errorf("live claim: claimed=%v attempts=%d error=%q, want the claim kept and the failure recorded", claimed, attempts, lastError)
	}

	claim("-1 hour")
	if err := debts.MarkFailureKeepingLiveClaim(ctx, contentID, 100, RefreshDebtReasonRefreshFailure, retry, 3, "expired"); err != nil {
		t.Fatal(err)
	}
	if claimed, _, _ := read(); claimed {
		t.Error("an expired claim stayed")
	}

	claim("1 hour")
	if err := debts.MarkFailure(ctx, contentID, 100, RefreshDebtReasonRefreshFailure, retry, 4, "own"); err != nil {
		t.Fatal(err)
	}
	if claimed, _, _ := read(); claimed {
		t.Error("MarkFailure kept a live claim")
	}

	exists := func() bool {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM metadata_refresh_debt WHERE target_type = 'item' AND content_id = $1`, contentID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n > 0
	}
	claim("1 hour")
	if err := debts.DeleteDebtUnlessClaimed(ctx, contentID); err != nil {
		t.Fatal(err)
	}
	if !exists() {
		t.Error("DeleteDebtUnlessClaimed deleted a row with a live claim")
	}
	claim("-1 hour")
	if err := debts.DeleteDebtUnlessClaimed(ctx, contentID); err != nil {
		t.Fatal(err)
	}
	if exists() {
		t.Error("DeleteDebtUnlessClaimed kept a row whose claim expired")
	}
}

func trailerBit(on bool) int64 {
	if on {
		return RefreshDebtReasonTrailersRequested
	}
	return 0
}

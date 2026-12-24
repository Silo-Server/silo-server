package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/worker"
)

type fakeRefreshCandidateFinder struct {
	candidates []worker.RefreshCandidate
	batches    [][]worker.RefreshCandidate
	calls      int
	pruneCalls int
}

func (f *fakeRefreshCandidateFinder) FindCandidates(_ context.Context, _ int) ([]worker.RefreshCandidate, error) {
	f.calls++
	if len(f.batches) > 0 {
		batch := f.batches[0]
		f.batches = f.batches[1:]
		return append([]worker.RefreshCandidate(nil), batch...), nil
	}
	return append([]worker.RefreshCandidate(nil), f.candidates...), nil
}

func (f *fakeRefreshCandidateFinder) PruneDisabledLibraryDebt(_ context.Context) error {
	f.pruneCalls++
	return nil
}

type fakeMetadataRefresher struct {
	mu    sync.Mutex
	calls []string
}

func (f *fakeMetadataRefresher) RefreshScheduledTargetForLibrary(_ context.Context, targetType, contentID string, _ int, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if targetType == "" {
		targetType = "item"
	}
	f.calls = append(f.calls, targetType+":"+contentID)
	return nil
}

func (f *fakeMetadataRefresher) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

type noopProgressReporter struct{}

func (noopProgressReporter) Report(float64, string)        {}
func (noopProgressReporter) SetResultData(json.RawMessage) {}

// The production refresher must keep satisfying the optional batch interface;
// a silent mismatch would leave every claimed batch unbatched.
var _ MetadataRefreshBatcher = (*metadata.MetadataService)(nil)

type batchMarkerKey struct{}

// batchingMetadataRefresher records how the task opens and flushes refresh
// batches around the targets it refreshes.
type batchingMetadataRefresher struct {
	fakeMetadataRefresher
	batchMu        sync.Mutex
	begins         int
	flushes        int
	callsAtFlush   []int
	unbatchedCalls int
}

func (f *batchingMetadataRefresher) BeginScheduledRefreshBatch(ctx context.Context) (context.Context, func(context.Context)) {
	f.batchMu.Lock()
	f.begins++
	batch := f.begins
	f.batchMu.Unlock()
	return context.WithValue(ctx, batchMarkerKey{}, batch), func(context.Context) {
		calls := len(f.Calls())
		f.batchMu.Lock()
		defer f.batchMu.Unlock()
		f.flushes++
		f.callsAtFlush = append(f.callsAtFlush, calls)
	}
}

func (f *batchingMetadataRefresher) RefreshScheduledTargetForLibrary(ctx context.Context, targetType, contentID string, folderID int, requestID string) error {
	if ctx.Value(batchMarkerKey{}) == nil {
		f.batchMu.Lock()
		f.unbatchedCalls++
		f.batchMu.Unlock()
	}
	return f.fakeMetadataRefresher.RefreshScheduledTargetForLibrary(ctx, targetType, contentID, folderID, requestID)
}

// The production finder must keep satisfying the optional renewal interface;
// a silent mismatch would let long batches outlive their claims.
var _ RefreshClaimRenewer = (*worker.RefreshWorker)(nil)

// flakyRenewingFinder fails the given number of claim renewals in a row, then
// renews successfully and reports each success on a channel.
type flakyRenewingFinder struct {
	fakeRefreshCandidateFinder
	failures int
	renewals chan []worker.RefreshCandidate
	mu       sync.Mutex
	calls    int
}

func (f *flakyRenewingFinder) RenewClaims(_ context.Context, candidates []worker.RefreshCandidate) error {
	f.mu.Lock()
	f.calls++
	failing := f.failures < 0 || f.calls <= f.failures
	f.mu.Unlock()
	if failing {
		return errors.New("database unavailable")
	}
	select {
	case f.renewals <- candidates:
	default:
	}
	return nil
}

func (f *flakyRenewingFinder) ClaimRenewInterval() time.Duration { return time.Millisecond }

// claimHoldingRefresher holds each refresh until its context is done, standing
// in for a batch that outlasts its claim lease, and records each flush's
// context error.
type claimHoldingRefresher struct {
	batchingMetadataRefresher
	flushErrs []error
}

func (f *claimHoldingRefresher) BeginScheduledRefreshBatch(ctx context.Context) (context.Context, func(context.Context)) {
	batchCtx, flush := f.batchingMetadataRefresher.BeginScheduledRefreshBatch(ctx)
	return batchCtx, func(flushCtx context.Context) {
		f.batchMu.Lock()
		f.flushErrs = append(f.flushErrs, flushCtx.Err())
		f.batchMu.Unlock()
		flush(flushCtx)
	}
}

func (f *claimHoldingRefresher) RefreshScheduledTargetForLibrary(ctx context.Context, targetType, contentID string, folderID int, requestID string) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(5 * time.Second):
		return errors.New("the batch was not stopped")
	}
}

// A batch whose claims keep failing to renew stops, and its flush runs on the
// stopped context so it settles nothing another node may have claimed since.
func TestRefreshMetadataTask_StopsTheBatchWhenClaimRenewalKeepsFailing(t *testing.T) {
	candidates := []worker.RefreshCandidate{
		{TargetType: "episode", ContentID: "episode-1", ClaimedAt: time.Unix(100, 0)},
		{TargetType: "season", ContentID: "season-1", ClaimedAt: time.Unix(100, 0)},
	}
	finder := &flakyRenewingFinder{
		fakeRefreshCandidateFinder: fakeRefreshCandidateFinder{batches: [][]worker.RefreshCandidate{candidates}},
		failures:                   -1,
		renewals:                   make(chan []worker.RefreshCandidate),
	}
	refresher := &claimHoldingRefresher{}
	task := NewRefreshMetadataTask(finder, refresher)

	err := task.Execute(context.Background(), noopProgressReporter{})
	if !errors.Is(err, errRefreshClaimsLost) {
		t.Fatalf("Execute error = %v, want the lost claims error", err)
	}
	if len(refresher.flushErrs) != 1 || refresher.flushErrs[0] == nil {
		t.Fatalf("flush context errors = %v, want one flush on the stopped batch", refresher.flushErrs)
	}
}

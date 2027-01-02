package libraryingest

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/pathscope"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// settleControlledMatcher simulates a TV match drainer whose provider lookup is
// still in flight when the settle window expires. The batch only returns once
// the test releases it, so the test can catch stopDrainers cancelling the active
// batch context instead of only stopping the drainer loop.
type settleControlledMatcher struct {
	batchCalls            atomic.Int64
	batchCompleted        atomic.Bool
	batchCtxCanceled      atomic.Bool
	processAllBeforeBatch atomic.Bool
	batchStarted          chan struct{}
	releaseBatch          chan struct{}
	closeBatchStartedOnce sync.Once
}

func newSettleControlledMatcher() *settleControlledMatcher {
	return &settleControlledMatcher{
		batchStarted: make(chan struct{}),
		releaseBatch: make(chan struct{}),
	}
}

func (m *settleControlledMatcher) ProcessBatchByFolderAndPathPrefix(ctx context.Context, _ int, _ string, _ time.Time) (int, error) {
	m.batchCalls.Add(1)
	m.closeBatchStartedOnce.Do(func() {
		close(m.batchStarted)
	})
	select {
	case <-ctx.Done():
		m.batchCtxCanceled.Store(true)
		return 0, ctx.Err()
	case <-m.releaseBatch:
		m.batchCompleted.Store(true)
		return 1, nil
	}
}

func (m *settleControlledMatcher) ProcessAllByFolderAndPathPrefix(context.Context, int, string, time.Time) (int, error) {
	if !m.batchCompleted.Load() {
		m.processAllBeforeBatch.Store(true)
	}
	return 0, nil
}

func (m *settleControlledMatcher) RetryUnmatchedItemsByFolderAndPathPrefix(context.Context, int, string) (int, int, error) {
	return 0, 0, nil
}

// settleStubScanner returns a scan result that triggers the TV settle window
// (a series library with new items) and accepts the post-match finalize call.
type settleStubScanner struct {
	result *scanner.ScanResult
}

func (s *settleStubScanner) ScanFolder(context.Context, *models.MediaFolder) (*scanner.ScanResult, error) {
	return s.result, nil
}

func (s *settleStubScanner) ScanSubtree(context.Context, *models.MediaFolder, string) (*scanner.ScanResult, error) {
	return s.result, nil
}

func (s *settleStubScanner) ScanFile(context.Context, string, *models.MediaFolder) error {
	return nil
}

func (s *settleStubScanner) ObserveFileRoot(_ context.Context, _ int, filePath, libraryType string, libraryRoots ...string) (scanner.RootObservation, bool, error) {
	observation, ok := scanner.ObserveRoot(filePath, libraryType, libraryRoots...)
	return observation, ok, nil
}

func (s *settleStubScanner) RetryDeferredExtras(context.Context, *models.MediaFolder, *scanner.ScanResult) error {
	return nil
}

func (s *settleStubScanner) FinalizeVariantsByPathPrefix(context.Context, *models.MediaFolder, string) error {
	return nil
}

type retryRecordingMatcher struct {
	processAllCalls atomic.Int64
	retryCalls      atomic.Int64
	// retriedScopes is written by the ingest's own goroutine only.
	retriedScopes []string
	offline       []string // what the last retry was told to leave out
}

func (m *retryRecordingMatcher) ProcessBatchByFolderAndPathPrefix(context.Context, int, string, time.Time) (int, error) {
	return 0, nil
}

func (m *retryRecordingMatcher) ProcessAllByFolderAndPathPrefix(context.Context, int, string, time.Time) (int, error) {
	m.processAllCalls.Add(1)
	return 0, nil
}

func (m *retryRecordingMatcher) RetryUnmatchedItemsByFolderAndPathPrefix(ctx context.Context, _ int, scopePath string) (int, int, error) {
	m.retryCalls.Add(1)
	m.offline = pathscope.Offline(ctx)
	m.retriedScopes = append(m.retriedScopes, scopePath)
	return 0, 0, nil
}

// TestIngestFolderLetsActiveDrainerBatchFinishAfterSettleWindow is a regression
// test for the settle-window cancellation bug: a TV library full scan was
// recorded as "cancelled" because stopDrainers cancelled a drainer batch that
// was already in flight. The active batch must be allowed to finish; otherwise
// rows it already claimed can be excluded from the final scoped matcher by the
// runStartedAt attempt window.
func TestIngestFolderLetsActiveDrainerBatchFinishAfterSettleWindow(t *testing.T) {
	const settleWindow = 25 * time.Millisecond

	matcher := newSettleControlledMatcher()
	exec := &Executor{
		scanner:             &settleStubScanner{result: &scanner.ScanResult{New: 1}},
		matcher:             matcher,
		now:                 time.Now,
		tvDrainSettleWindow: settleWindow,
	}
	folder := &models.MediaFolder{ID: 5, Type: "series", Paths: []string{"/tv"}}

	type ingestResult struct {
		result *Result
		err    error
	}
	done := make(chan ingestResult, 1)
	go func() {
		result, err := exec.IngestFolder(context.Background(), folder)
		done <- ingestResult{result: result, err: err}
	}()

	select {
	case <-matcher.batchStarted:
	case <-time.After(time.Second):
		t.Fatal("drainer never started a batch")
	}
	time.Sleep(2 * settleWindow)
	close(matcher.releaseBatch)

	var got ingestResult
	select {
	case got = <-done:
	case <-time.After(time.Second):
		t.Fatal("ingest did not complete after releasing the active drainer batch")
	}
	if got.err != nil {
		t.Fatalf("expected ingest to complete, got error: %v", got.err)
	}
	if got.result == nil || got.result.ScanResult == nil {
		t.Fatalf("expected a scanned result, got %+v", got.result)
	}
	if matcher.batchCalls.Load() == 0 {
		t.Fatal("drainer never ran a batch; test did not exercise the settle-window shutdown path")
	}
	if matcher.batchCtxCanceled.Load() {
		t.Fatal("settle-window shutdown cancelled the active drainer batch context")
	}
	if matcher.processAllBeforeBatch.Load() {
		t.Fatal("final scoped matcher ran before the active drainer batch completed")
	}
}

// sidecarRecordingChecker records the local sidecar checks a scan asks for.
type sidecarRecordingChecker struct {
	mu         sync.Mutex
	scopes     []string
	listings   []scanner.SidecarListing
	reapplied  []string
	matched    *retryRecordingMatcher
	afterMatch bool
	offline    []string
}

func (c *sidecarRecordingChecker) CheckLocalSidecars(ctx context.Context, _ int, scopePath string, listing scanner.SidecarListing) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.scopes = append(c.scopes, scopePath)
	c.offline = pathscope.Offline(ctx)
	c.listings = append(c.listings, listing)
	if c.matched != nil {
		c.afterMatch = c.matched.processAllCalls.Load() > 0
	}
	return c.reapplied, nil
}

type previewRecordingChecker struct{ offline []string }

func (c *previewRecordingChecker) CheckSidecars(ctx context.Context, _ int, _ map[string][]string) error {
	c.offline = pathscope.Offline(ctx)
	return nil
}

// The steps after a library scan read files under each scope with no timeout,
// so a root the scan found unreachable must not reach them: on a hung mount
// the ingest would never finish. One nested in a scope that stays online is
// passed along for the steps to leave out.
func TestLibraryIngestSkipsUnreachableRootsAfterScan(t *testing.T) {
	matcher := &retryRecordingMatcher{}
	checker := &sidecarRecordingChecker{}
	previews := &previewRecordingChecker{}
	exec := &Executor{
		scanner: &settleStubScanner{result: &scanner.ScanResult{
			UnreachableRoots:  []string{"/offline", "/online/nested"},
			TrickplaySidecars: scanner.TrickplaySidecarListing{"/online": {"Movie.trickplay"}},
		}},
		matcher:           matcher,
		localSidecars:     checker,
		trickplaySidecars: previews,
		now:               time.Now,
	}
	folder := &models.MediaFolder{ID: 5, Type: "movies", TrickplayEnabled: true, Paths: []string{"/online", "/online/nested", "/offline/", "/offline/nested", "/offline2"}}

	if _, err := exec.IngestFolder(t.Context(), folder); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	want := []string{"/online", "/offline2"}
	if !slices.Equal(matcher.retriedScopes, want) || !slices.Equal(checker.scopes, want) {
		t.Fatalf("retried %v, checked sidecars in %v, want only %v", matcher.retriedScopes, checker.scopes, want)
	}
	offline := []string{"/offline", "/online/nested"}
	if !slices.Equal(matcher.offline, offline) || !slices.Equal(checker.offline, offline) || !slices.Equal(previews.offline, offline) {
		t.Fatalf("retry left out %v, sidecar check left out %v, seek preview check left out %v, want %v",
			matcher.offline, checker.offline, previews.offline, offline)
	}
}

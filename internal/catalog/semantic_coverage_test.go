package catalog

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeCoverageModels is an in-memory CatalogSemanticModelProvider. It returns a
// queued sequence of (model, err) results so a test can flip the active model
// between Refresh calls without touching a real recommendations engine.
type fakeCoverageModels struct {
	mu      sync.Mutex
	results []struct {
		model string
		err   error
	}
	idx int
}

func (f *fakeCoverageModels) push(model string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.results = append(f.results, struct {
		model string
		err   error
	}{model, err})
}

func (f *fakeCoverageModels) ActiveEmbeddingModel(_ context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.results) == 0 {
		return "", nil
	}
	if f.idx >= len(f.results) {
		// Repeat the last queued result for steady-state callers (e.g. the
		// -race loops) so they keep observing a stable model.
		last := f.results[len(f.results)-1]
		return last.model, last.err
	}
	r := f.results[f.idx]
	f.idx++
	return r.model, r.err
}

func (f *fakeCoverageModels) EmbedSearchQuery(context.Context, string) ([]float32, error) {
	return nil, nil
}

// TestCoverageRefreshModelChangeWithFailedRecount verifies that a model change
// whose recount fails leaves a not-ready snapshot for the new model, never the
// previous model's readiness.
func TestCoverageRefreshModelChangeWithFailedRecount(t *testing.T) {
	models := &fakeCoverageModels{}
	models.push("model-a", nil)
	models.push("model-b", nil)

	var fail atomic.Bool
	tr := &semanticCoverageTracker{
		fetch: func(_ context.Context, model string) ([]catalogTypeCoverage, error) {
			if fail.Load() {
				return nil, errors.New("count query failed")
			}
			return []catalogTypeCoverage{{Type: "movie", Eligible: 100, Vectorized: 100}}, nil
		},
		models: models,
		clock:  time.Now,
	}

	if err := tr.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh(A) error: %v", err)
	}
	if ready, _ := tr.CoverageReady(nil); !ready {
		t.Fatalf("movie should be ready under model-a at full coverage")
	}

	fail.Store(true)
	if err := tr.Refresh(context.Background()); err == nil {
		t.Fatal("Refresh(B) should surface the count failure")
	}
	b := tr.Snapshot()
	if b.Model != "model-b" {
		t.Fatalf("snapshot model = %q, want model-b", b.Model)
	}
	if ready, _ := tr.CoverageReady(nil); ready {
		t.Fatalf("a failed recount under a new model must not keep the old model's readiness")
	}
}

// Titles without an embedding from the active model must stay in the total.
// Dropping them reads as full coverage, and semantic search then answers while
// most titles are still missing from it.
func TestSemanticCoverageKeepsTitlesWithoutEmbeddingDB(t *testing.T) {
	ctx := t.Context()
	tx, err := newBatchEquivTestPool(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	// A type of its own keeps other tests' titles out of the counts.
	kind := fmt.Sprintf("coverage-%d", time.Now().UnixNano())
	if _, err := tx.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status)
		SELECT $1 || item, $1, item, status
		FROM (VALUES ('current', 'matched'), ('other', 'matched'), ('none', 'matched'), ('unmatched', 'pending')) AS i(item, status)`, kind); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO media_item_embeddings (media_item_id, embedding, model)
		SELECT $1 || item, array_fill(0.1::real, ARRAY[3072])::vector, model
		FROM (VALUES ('current', 'active'), ('other', 'old'), ('unmatched', 'active')) AS e(item, model)`, kind); err != nil {
		t.Fatal(err)
	}
	got, err := catalogSemanticCoverageByType(ctx, tx, []string{kind}, "active")
	if err != nil {
		t.Fatal(err)
	}
	if want := (catalogTypeCoverage{Type: kind, Eligible: 3, Vectorized: 1}); len(got) != 1 || got[0] != want {
		t.Fatalf("coverage = %+v, want [%+v]", got, want)
	}
}

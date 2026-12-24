package catalog

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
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

// Only an embedding from the asked-for model on an eligible item counts, and
// an item without one still counts as eligible.
func TestCatalogSemanticCoverageByTypeDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := t.Context()
	// One snapshot, rolled back, so other tests' titles don't move the counts.
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	p := fmt.Sprintf("coverage-%d-", time.Now().UnixNano())
	model := p + "a"
	read := func(model string) map[string]catalogTypeCoverage {
		t.Helper()
		rows, err := catalogSemanticCoverageByType(ctx, tx, []string{"movie", "audiobook"}, model)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]catalogTypeCoverage{}
		for _, row := range rows {
			out[row.Type] = row
		}
		return out
	}
	before, beforeAny := read(model), read("")
	if _, err := tx.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status) VALUES
		($1 || 'current', 'movie', 'a', 'matched'), ($1 || 'other', 'movie', 'b', 'matched'), ($1 || 'none', 'movie', 'c', 'matched'),
		($1 || 'unmatched', 'movie', 'd', 'pending'), ($1 || 'book', 'audiobook', 'e', 'pending')`, p); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO media_item_embeddings (media_item_id, embedding, model)
		SELECT $1 || e.item, array_fill(0.1::real, ARRAY[3072])::vector, $1 || e.model
		FROM (VALUES ('current', 'a'), ('other', 'b'), ('unmatched', 'a'), ('book', 'a')) AS e(item, model)`, p); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name          string
		before, after map[string]catalogTypeCoverage
		kind          string
		eligible, vec int
	}{
		{"movies of one model", before, read(model), "movie", 3, 1},
		{"movies of any model", beforeAny, read(""), "movie", 3, 2},
		{"audiobooks need no match", before, read(model), "audiobook", 1, 1},
	} {
		eligible := tc.after[tc.kind].Eligible - tc.before[tc.kind].Eligible
		vec := tc.after[tc.kind].Vectorized - tc.before[tc.kind].Vectorized
		if eligible != tc.eligible || vec != tc.vec {
			t.Errorf("%s: added %d eligible, %d vectorized; want %d, %d", tc.name, eligible, vec, tc.eligible, tc.vec)
		}
	}
}

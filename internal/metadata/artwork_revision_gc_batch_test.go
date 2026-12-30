package metadata

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

type artworkRevisionDeleteFunc func(context.Context, []string) (int, error)

func (f artworkRevisionDeleteFunc) Delete(ctx context.Context, keys []string) (int, error) {
	return f(ctx, keys)
}

func TestArtworkRevisionGCBatchRechecksClaimedState(t *testing.T) {
	pool := artworkRevisionGCTestPool(t)
	ctx := t.Context()
	const workerID = "gc-batch-state"
	paths := []string{"gc-batch-referenced", "gc-batch-retracked", "gc-batch-manifest", "gc-batch-pending-heal"}
	var candidates []artworkRevisionGCCandidate
	for _, path := range paths {
		candidate := artworkRevisionGCCandidate{originalPath: path, objectKeys: []string{path + "/stale"}}
		err := pool.QueryRow(ctx, `INSERT INTO artwork_revision_gc_candidates
   (original_path, object_keys, not_before, next_attempt_at, locked_at, locked_by)
   VALUES ($1, ARRAY[$1 || '/current']::text[], NOW() - interval '1 hour', NOW() - interval '1 hour', NOW(), $2)
   RETURNING id`, path, workerID).Scan(&candidate.id)
		if err != nil {
			t.Fatal(err)
		}
		candidates = append(candidates, candidate)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, paths)
		_, _ = pool.Exec(context.Background(), `DELETE FROM artwork_revision_gc_candidates WHERE original_path = ANY($1)`, paths)
	})
	// These changes occur after claiming and the optimistic reference pre-check.
	for _, path := range []string{paths[0], paths[3]} {
		_, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status, genres, poster_path)
   VALUES ($1, 'movie', 'GC batch reference', 'matched', '{}'::text[], $1)`, path)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := catalog.NewArtworkRevisionTracker(pool).TrackArtworkRevision(ctx, paths[1], "poster", []string{paths[1] + "/new"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE artwork_revision_gc_candidates SET deleted_at = NOW() WHERE original_path = $1`, paths[3]); err != nil {
		t.Fatal(err)
	}
	calls := 0
	deleter := artworkRevisionDeleteFunc(func(_ context.Context, keys []string) (int, error) {
		calls++
		want := []string{paths[2] + "/current", paths[3] + "/current"}
		if !slices.Equal(keys, want) {
			t.Errorf("deleted keys = %v, want current manifests %v", keys, want)
		}
		return len(keys), nil
	})
	pending, stats, err := NewArtworkRevisionGarbageCollector(pool, deleter).processCandidatesToHeal(ctx, candidates, workerID)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || stats.Referenced != 1 || len(pending) != 2 {
		t.Fatalf("calls = %d, stats = %+v, pending = %v", calls, stats, pending)
	}
	for _, path := range paths[2:] {
		var tombstone bool
		if err := pool.QueryRow(ctx, `SELECT deleted_at IS NOT NULL FROM artwork_revision_gc_candidates WHERE original_path = $1`, path).Scan(&tombstone); err != nil {
			t.Fatal(err)
		}
		if !tombstone {
			t.Errorf("missing durable tombstone for %s", path)
		}
	}
	var nextAttempt *time.Time
	var lockedBy string
	if err := pool.QueryRow(ctx, `SELECT next_attempt_at, locked_by FROM artwork_revision_gc_candidates WHERE original_path = $1`, paths[0]).Scan(&nextAttempt, &lockedBy); err != nil {
		t.Fatal(err)
	}
	if nextAttempt != nil || lockedBy != "" {
		t.Errorf("referenced revision was not parked with its lease released: next_attempt_at=%v locked_by=%q", nextAttempt, lockedBy)
	}
}

package metadata

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

type blockingArtworkRevisionDeleter struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once

	mu      sync.Mutex
	deleted [][]string
}

func (d *blockingArtworkRevisionDeleter) Delete(ctx context.Context, keys []string) (int, error) {
	d.once.Do(func() { close(d.started) })
	if d.release != nil {
		select {
		case <-d.release:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	d.mu.Lock()
	d.deleted = append(d.deleted, append([]string(nil), keys...))
	d.mu.Unlock()
	return len(keys), nil
}

func artworkRevisionGCTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestArtworkRevisionGCSerializesDeletionWithRetracking(t *testing.T) {
	pool := artworkRevisionGCTestPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	suffix := time.Now().UnixNano()
	originalPath := fmt.Sprintf("tmdb/movies/gc-%d/poster/original.old.webp", suffix)
	oldKeys := []string{originalPath, fmt.Sprintf("tmdb/movies/gc-%d/poster/w500.old.webp", suffix)}
	newKeys := []string{originalPath, fmt.Sprintf("tmdb/movies/gc-%d/poster/w500.old.webp", suffix), fmt.Sprintf("tmdb/movies/gc-%d/poster/w300.old.webp", suffix)}
	workerID := fmt.Sprintf("gc-worker-%d", suffix)

	var candidateID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO artwork_revision_gc_candidates (
			original_path, object_keys, not_before, next_attempt_at, locked_at, locked_by
		) VALUES ($1, $2, NOW() - interval '1 hour', NOW() - interval '1 hour', NOW(), $3)
		RETURNING id`, originalPath, oldKeys, workerID).Scan(&candidateID); err != nil {
		t.Fatalf("seed revision: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM artwork_revision_gc_candidates WHERE original_path = $1`, originalPath)
	})

	deleter := &blockingArtworkRevisionDeleter{started: make(chan struct{}), release: make(chan struct{})}
	collector := NewArtworkRevisionGarbageCollector(pool, deleter)
	processDone := make(chan struct {
		pending []artworkRevisionGCPendingHeal
		err     error
	}, 1)
	go func() {
		pending, _, err := collector.processCandidatesToHeal(ctx, []artworkRevisionGCCandidate{{
			id: candidateID, originalPath: originalPath, objectKeys: oldKeys,
		}}, workerID)
		processDone <- struct {
			pending []artworkRevisionGCPendingHeal
			err     error
		}{pending: pending, err: err}
	}()

	select {
	case <-deleter.started:
	case <-ctx.Done():
		t.Fatalf("collector did not begin deletion: %v", ctx.Err())
	}

	tracker := catalog.NewArtworkRevisionTracker(pool)
	trackDone := make(chan error, 1)
	go func() { trackDone <- tracker.TrackArtworkRevision(ctx, originalPath, "poster", newKeys) }()

	select {
	case err := <-trackDone:
		t.Fatalf("tracking completed while deletion row was locked: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(deleter.release)
	processed := <-processDone
	if processed.err != nil {
		t.Fatalf("processCandidatesToHeal: %v", processed.err)
	}
	if len(processed.pending) != 1 || processed.pending[0].candidate.id != candidateID {
		t.Fatalf("pending = %+v, want deleted candidate %d", processed.pending, candidateID)
	}
	if err := <-trackDone; err != nil {
		t.Fatalf("retrack revision: %v", err)
	}

	var storedKeys []string
	var notBefore time.Time
	var parked bool
	if err := pool.QueryRow(ctx, `
		SELECT published_keys, not_before, next_attempt_at IS NULL
		FROM artwork_revision_gc_candidates
		WHERE original_path = $1`, originalPath).Scan(&storedKeys, &notBefore, &parked); err != nil {
		t.Fatalf("load retracked revision: %v", err)
	}
	if !slices.Equal(storedKeys, newKeys) {
		t.Fatalf("stored manifest = %v, want %v", storedKeys, newKeys)
	}
	// Were it never published, the dormant sweep would arm it no earlier than
	// not_before.
	if !parked || !notBefore.After(time.Now().Add(23*time.Hour)) {
		t.Fatalf("parked = %v, not before %v; want it parked with a refreshed publication grace", parked, notBefore)
	}
}

func TestArtworkRevisionGCBatchReferenceGateHealsRaces(t *testing.T) {
	pool := artworkRevisionGCTestPool(t)
	ctx := context.Background()
	suffix := time.Now().UnixNano()
	workerID := fmt.Sprintf("gc-batch-heal-worker-%d", suffix)
	type healCase struct {
		contentID string
		path      string
		source    string
		want      string
		id        int64
	}
	cases := []healCase{
		{
			contentID: fmt.Sprintf("gc-batch-heal-remote-%d", suffix),
			path:      fmt.Sprintf("tmdb/movies/%d/poster/original.remote-gone.webp", suffix),
			source:    fmt.Sprintf("https://images.example/%d/poster.jpg", suffix),
			want:      fmt.Sprintf("https://images.example/%d/poster.jpg", suffix),
		},
		{
			contentID: fmt.Sprintf("gc-batch-heal-clear-%d", suffix),
			path:      fmt.Sprintf("tmdb/movies/%d/poster/original.local-gone.webp", suffix),
		},
	}
	contentIDs := make([]string, 0, len(cases))
	paths := make([]string, 0, len(cases))
	for i := range cases {
		item := &cases[i]
		contentIDs = append(contentIDs, item.contentID)
		paths = append(paths, item.path)
		if _, err := pool.Exec(ctx, `
			INSERT INTO media_items (
				content_id, type, title, status, genres, poster_path, poster_source_path
			) VALUES ($1, 'movie', 'GC Batch Heal', 'matched', '{}'::text[], $2, $3)`,
			item.contentID, item.path, item.source); err != nil {
			t.Fatalf("seed batch heal item: %v", err)
		}
		if err := pool.QueryRow(ctx, `
			INSERT INTO artwork_revision_gc_candidates (
				original_path, image_type, object_keys, not_before, next_attempt_at,
				deleted_at, locked_at, locked_by
			) VALUES ($1, 'poster', '{}', NOW() - interval '1 hour', NOW() - interval '1 hour',
				NOW() - interval '1 hour', NOW(), $2)
			RETURNING id`, item.path, workerID).Scan(&item.id); err != nil {
			t.Fatalf("seed batch heal candidate: %v", err)
		}
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, contentIDs)
		_, _ = pool.Exec(context.Background(), `DELETE FROM artwork_revision_gc_candidates WHERE original_path = ANY($1)`, paths)
	})

	pending := make([]artworkRevisionGCPendingHeal, 0, len(cases))
	for _, item := range cases {
		pending = append(pending, artworkRevisionGCPendingHeal{
			candidate:    artworkRevisionGCCandidate{id: item.id, originalPath: item.path},
			originalPath: item.path,
		})
	}
	collector := NewArtworkRevisionGarbageCollector(pool, &blockingArtworkRevisionDeleter{started: make(chan struct{})})
	result, err := collector.finishPendingHeals(ctx, pending, workerID)
	if err != nil {
		t.Fatalf("finishPendingHeals: %v", err)
	}
	healed := result.healedPaths
	if len(healed) != len(cases) {
		t.Fatalf("healed paths = %v, want both deleted revisions", healed)
	}
	for _, item := range cases {
		if _, ok := healed[item.path]; !ok {
			t.Fatalf("healed paths missing %q: %v", item.path, healed)
		}
		var got string
		if err := pool.QueryRow(ctx, `SELECT poster_path FROM media_items WHERE content_id = $1`, item.contentID).Scan(&got); err != nil {
			t.Fatalf("load batch healed item: %v", err)
		}
		if got != item.want {
			t.Fatalf("poster_path = %q, want %q", got, item.want)
		}
	}
	var remaining int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM artwork_revision_gc_candidates WHERE original_path = ANY($1)`, paths).Scan(&remaining); err != nil {
		t.Fatalf("count batch heal candidates: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("candidate rows remaining = %d, want 0", remaining)
	}
}

func TestArtworkRevisionGCBatchHealPreservesRetrackedRevision(t *testing.T) {
	pool := artworkRevisionGCTestPool(t)
	ctx := context.Background()
	suffix := time.Now().UnixNano()
	contentID := fmt.Sprintf("gc-batch-heal-retracked-%d", suffix)
	originalPath := fmt.Sprintf("tmdb/movies/%d/poster/original.retracked.webp", suffix)
	workerID := fmt.Sprintf("gc-batch-heal-retracked-worker-%d", suffix)
	newKeys := []string{originalPath, fmt.Sprintf("tmdb/movies/%d/poster/w500.retracked.webp", suffix)}

	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, status, genres, poster_path)
		VALUES ($1, 'movie', 'GC Retracked Heal', 'matched', '{}'::text[], $2)`, contentID, originalPath); err != nil {
		t.Fatalf("seed retracked item: %v", err)
	}
	var candidateID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO artwork_revision_gc_candidates (
			original_path, image_type, object_keys, not_before, next_attempt_at,
			deleted_at, locked_at, locked_by
		) VALUES ($1, 'poster', '{}', NOW() - interval '1 hour', NOW() - interval '1 hour',
			NOW() - interval '1 hour', NOW(), $2)
		RETURNING id`, originalPath, workerID).Scan(&candidateID); err != nil {
		t.Fatalf("seed retracked candidate: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, contentID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM artwork_revision_gc_candidates WHERE original_path = $1`, originalPath)
	})

	tracker := catalog.NewArtworkRevisionTracker(pool)
	if err := tracker.TrackArtworkRevision(ctx, originalPath, "poster", newKeys); err != nil {
		t.Fatalf("retrack revision: %v", err)
	}
	collector := NewArtworkRevisionGarbageCollector(pool, &blockingArtworkRevisionDeleter{started: make(chan struct{})})
	result, err := collector.finishPendingHeals(ctx, []artworkRevisionGCPendingHeal{{
		candidate:    artworkRevisionGCCandidate{id: candidateID, originalPath: originalPath},
		originalPath: originalPath,
	}}, workerID)
	if err != nil {
		t.Fatalf("finishPendingHeals: %v", err)
	}
	if len(result.healedPaths) != 0 || len(result.finalizedIDs) != 0 {
		t.Fatalf("retracked revision was healed or finalized: %+v", result)
	}

	var posterPath string
	if err := pool.QueryRow(ctx, `SELECT poster_path FROM media_items WHERE content_id = $1`, contentID).Scan(&posterPath); err != nil {
		t.Fatalf("load retracked item: %v", err)
	}
	if posterPath != originalPath {
		t.Fatalf("poster_path = %q, want retracked path %q preserved", posterPath, originalPath)
	}
	var deletedAt *time.Time
	var publishedKeys []string
	if err := pool.QueryRow(ctx, `
		SELECT deleted_at, published_keys
		FROM artwork_revision_gc_candidates
		WHERE id = $1`, candidateID).Scan(&deletedAt, &publishedKeys); err != nil {
		t.Fatalf("load retracked candidate: %v", err)
	}
	if deletedAt != nil {
		t.Fatalf("deleted_at = %v, want retracker to clear it", *deletedAt)
	}
	if !slices.Equal(publishedKeys, newKeys) {
		t.Fatalf("published_keys = %v, want retracked manifest %v", publishedKeys, newKeys)
	}
}

func TestArtworkRevisionGCDormantSweep(t *testing.T) {
	pool := artworkRevisionGCTestPool(t)
	ctx := context.Background()
	suffix := time.Now().UnixNano()
	referencedContentID := fmt.Sprintf("gc-dormant-ref-%d", suffix)
	referencedPath := fmt.Sprintf("tmdb/movies/%d/poster/original.ref.webp", suffix)
	orphanPath := fmt.Sprintf("tmdb/movies/%d/poster/original.orphan.webp", suffix)

	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, status, genres, poster_path)
		VALUES ($1, 'movie', 'GC Dormant Ref', 'matched', '{}'::text[], $2)`, referencedContentID, referencedPath); err != nil {
		t.Fatalf("seed referenced item: %v", err)
	}
	for _, path := range []string{referencedPath, orphanPath} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO artwork_revision_gc_candidates (
				original_path, image_type, object_keys, not_before, next_attempt_at
			) VALUES ($1, 'poster', '{}', NOW() - interval '2 days', NULL)`, path); err != nil {
			t.Fatalf("seed dormant candidate: %v", err)
		}
	}
	// Age both rows past the recheck interval; a reference that vanished
	// through an untriggered surface looks exactly like the orphan row.
	if _, err := pool.Exec(ctx, `
		UPDATE artwork_revision_gc_candidates
		SET updated_at = NOW() - interval '2 days'
		WHERE original_path = ANY($1)`, []string{referencedPath, orphanPath}); err != nil {
		t.Fatalf("age dormant candidates: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1`, referencedContentID)
		_, _ = pool.Exec(ctx, `DELETE FROM artwork_revision_gc_candidates WHERE original_path = ANY($1)`, []string{referencedPath, orphanPath})
	})
	// Start a sweep cycle just before both rows.
	placeDormantCursor(t, pool, dormantCandidateID(t, pool, referencedPath)-1)
	referencedVersion := dormantCandidateVersion(t, pool, referencedPath)

	deleter := &blockingArtworkRevisionDeleter{started: make(chan struct{})}
	collector := NewArtworkRevisionGarbageCollector(pool, deleter)
	checked, requeued, err := collector.sweepDormant(ctx, artworkRevisionGCBatchSize)
	if err != nil {
		t.Fatalf("sweepDormant: %v", err)
	}
	if checked < 2 {
		t.Fatalf("checked = %d, want at least the two seeded rows", checked)
	}
	if requeued < 1 {
		t.Fatalf("requeued = %d, want at least the orphan row", requeued)
	}

	var orphanNext, referencedNext *time.Time
	if err := pool.QueryRow(ctx, `
		SELECT next_attempt_at FROM artwork_revision_gc_candidates WHERE original_path = $1`, orphanPath).Scan(&orphanNext); err != nil {
		t.Fatalf("load orphan candidate: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT next_attempt_at FROM artwork_revision_gc_candidates WHERE original_path = $1`, referencedPath).Scan(&referencedNext); err != nil {
		t.Fatalf("load referenced candidate: %v", err)
	}
	if orphanNext == nil {
		t.Fatal("orphan dormant row was not re-armed by the sweep")
	}
	if referencedNext != nil {
		t.Fatalf("referenced dormant row was re-armed: %v", *referencedNext)
	}
	if got := dormantCandidateVersion(t, pool, referencedPath); got != referencedVersion {
		t.Fatalf("referenced dormant row was rewritten: row version %s, want %s", got, referencedVersion)
	}

	// A second upload between selection and requeue keeps the revision
	// parked. The sweep must not count it as requeued.
	if _, err := pool.Exec(ctx, `UPDATE artwork_revision_gc_candidates
		SET next_attempt_at = NULL, updated_at = NOW() - interval '2 days'
		WHERE original_path = $1`, orphanPath); err != nil {
		t.Fatal(err)
	}
	placeDormantCursor(t, pool, dormantCandidateID(t, pool, orphanPath)-1)
	retracked := false
	sweepPool := smallPool(t, 1, queryHook(func(_ string, args []any) {
		if len(args) != 1 {
			return
		}
		if paths, ok := args[0].([]string); ok && slices.Contains(paths, orphanPath) {
			retracked = true
			tracker := catalog.NewArtworkRevisionTracker(pool)
			if err := tracker.TrackArtworkRevision(ctx, orphanPath, "poster", []string{orphanPath}); err != nil {
				t.Error(err)
			}
		}
	}))
	checked, requeued, err = NewArtworkRevisionGarbageCollector(sweepPool, deleter).sweepDormant(ctx, 1)
	if err != nil || !retracked || checked != 1 || requeued != 0 {
		t.Fatalf("sweep during upload: retracked %t, checked %d, requeued %d, err %v; want true, 1, 0, nil", retracked, checked, requeued, err)
	}
}

func dormantCandidateID(t *testing.T, pool *pgxpool.Pool, path string) int64 {
	t.Helper()
	var id int64
	if err := pool.QueryRow(context.Background(), `
		SELECT id FROM artwork_revision_gc_candidates WHERE original_path = $1`, path).Scan(&id); err != nil {
		t.Fatalf("load candidate id: %v", err)
	}
	return id
}

// dormantCandidateVersion identifies the row version: any UPDATE writes a new
// one with a new ctid and xmin.
func dormantCandidateVersion(t *testing.T, pool *pgxpool.Pool, path string) string {
	t.Helper()
	var version string
	if err := pool.QueryRow(context.Background(), `
		SELECT ctid::text || '/' || xmin::text FROM artwork_revision_gc_candidates WHERE original_path = $1`, path).Scan(&version); err != nil {
		t.Fatalf("load candidate version: %v", err)
	}
	return version
}

// placeDormantCursor points the dormant sweep's cursor at afterID and restores
// the shared cursor row when the test ends. Position 0 has a new cycle due; any
// other position is part of a cycle that started now.
func placeDormantCursor(t *testing.T, pool *pgxpool.Pool, afterID int64) {
	t.Helper()
	ctx := context.Background()
	var savedAfterID int64
	var savedStarted string
	if err := pool.QueryRow(ctx, `
		SELECT after_id, cycle_started_at::text FROM artwork_revision_gc_dormant_cursor`).Scan(&savedAfterID, &savedStarted); err != nil {
		t.Fatalf("read dormant cursor: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `
			UPDATE artwork_revision_gc_dormant_cursor SET after_id = $1, cycle_started_at = $2::timestamptz`, savedAfterID, savedStarted)
	})
	if _, err := pool.Exec(ctx, `
		UPDATE artwork_revision_gc_dormant_cursor
		SET after_id = $1::bigint, cycle_started_at = CASE WHEN $1::bigint = 0 THEN '-infinity' ELSE NOW() END`, afterID); err != nil {
		t.Fatalf("place dormant cursor: %v", err)
	}
}

type callbackArtworkRevisionDeleter struct {
	delete func(context.Context, []string) (int, error)
}

func (d callbackArtworkRevisionDeleter) Delete(ctx context.Context, keys []string) (int, error) {
	return d.delete(ctx, keys)
}

func TestArtworkRevisionGCRunRetainsPartialDeletionForHealing(t *testing.T) {
	for _, failure := range []string{"error", "short", "canceled"} {
		t.Run(failure, func(t *testing.T) {
			pool := artworkRevisionGCTestPool(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			contentID := fmt.Sprintf("gc-partial-%d", time.Now().UnixNano())
			path := "tmdb/movies/" + contentID + "/poster/original.old.webp"
			if _, err := pool.Exec(ctx, `INSERT INTO artwork_revision_gc_candidates
				(original_path, object_keys, not_before, next_attempt_at)
				VALUES ($1, $2, NOW() - interval '1 hour', NOW() - interval '1 hour')`,
				path, []string{path, path + ".variant"}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, contentID)
				_, _ = pool.Exec(context.Background(), `DELETE FROM artwork_revision_gc_candidates WHERE original_path = $1`, path)
			})
			calls := 0
			deleter := callbackArtworkRevisionDeleter{delete: func(ctx context.Context, keys []string) (int, error) {
				calls++
				if calls > 1 {
					return len(keys), nil
				}
				_, err := pool.Exec(ctx, `INSERT INTO media_items
					(content_id, type, title, status, genres, poster_path, poster_source_path)
					VALUES ($1, 'movie', 'Partial deletion test', 'matched', '{}', $2, 'https://images.example/poster.jpg')`, contentID, path)
				if err != nil {
					return 0, err
				}
				if failure == "canceled" {
					cancel()
					return 1, ctx.Err()
				}
				if failure == "short" {
					return 1, nil
				}
				return 1, errors.New("partial storage failure")
			}}
			collector := NewArtworkRevisionGarbageCollector(pool, deleter)
			_, _ = collector.Run(ctx)
			ctx = t.Context()
			var deletedAt, nextAttempt *time.Time
			if err := pool.QueryRow(ctx, `SELECT deleted_at, next_attempt_at FROM artwork_revision_gc_candidates WHERE original_path = $1`, path).Scan(&deletedAt, &nextAttempt); err != nil {
				t.Fatal(err)
			}
			if deletedAt == nil || nextAttempt == nil {
				t.Fatalf("partial deletion lost durable healing state: deleted_at=%v next_attempt_at=%v", deletedAt, nextAttempt)
			}
			if calls != 1 {
				t.Fatalf("delete calls = %d, want one bounded batch attempt", calls)
			}
			if _, err := pool.Exec(ctx, `UPDATE artwork_revision_gc_candidates SET next_attempt_at = NOW(), locked_at = NULL, locked_by = '' WHERE original_path = $1`, path); err != nil {
				t.Fatal(err)
			}
			stats, err := collector.Run(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var poster string
			if err := pool.QueryRow(ctx, `SELECT poster_path FROM media_items WHERE content_id = $1`, contentID).Scan(&poster); err != nil {
				t.Fatal(err)
			}
			if poster != "https://images.example/poster.jpg" || stats.Healed != 1 {
				t.Fatalf("poster=%q stats=%+v, want healed reference", poster, stats)
			}
		})
	}
}

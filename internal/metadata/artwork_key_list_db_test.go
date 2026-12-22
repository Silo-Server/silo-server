package metadata

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/catalog"
)

// TestArtworkKeyListIsStoredOnceDB tracks a finished upload: its key list is
// stored once, still proves which sizes exist, and still names every object
// the collector has to delete.
func TestArtworkKeyListIsStoredOnceDB(t *testing.T) {
	pool := artworkRevisionGCTestPool(t)
	ctx := t.Context()
	original := fmt.Sprintf("tmdb/movies/%d/poster/original.once.webp", time.Now().UnixNano())
	// A size no current ladder names, as an earlier one stored.
	retired := artworkkey.Variant(original, "w780")
	keys := append(artworkkey.ObjectKeys(original, ImageCacheImagePoster), retired)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM artwork_revision_gc_candidates WHERE original_path = $1`, original)
	})
	if err := catalog.NewArtworkRevisionTracker(pool).TrackArtworkRevision(ctx, original, ImageCacheImagePoster, keys); err != nil {
		t.Fatal(err)
	}

	var id int64
	var objectKeys, publishedKeys []string
	var missingRung bool
	if err := pool.QueryRow(ctx, `
		SELECT id, object_keys, published_keys, `+ladderMissingRungSQL("$1", ladderRungLiteral(ImageCacheImagePoster))+`
		FROM artwork_revision_gc_candidates WHERE original_path = $1`, original).Scan(&id, &objectKeys, &publishedKeys, &missingRung); err != nil {
		t.Fatal(err)
	}
	if len(objectKeys) != 0 || !slices.Equal(publishedKeys, keys) {
		t.Errorf("object_keys %v and published_keys %v, want the list in published_keys alone", objectKeys, publishedKeys)
	}
	if missingRung {
		t.Error("the size backfill would cache the revision again")
	}

	const worker = "key-list-test"
	if _, err := pool.Exec(ctx, `UPDATE artwork_revision_gc_candidates SET locked_at = NOW(), locked_by = $2 WHERE id = $1`, id, worker); err != nil {
		t.Fatal(err)
	}
	deleter := &blockingArtworkRevisionDeleter{started: make(chan struct{})}
	collector := NewArtworkRevisionGarbageCollector(pool, deleter)
	if _, _, err := collector.processCandidatesToHeal(ctx, []artworkRevisionGCCandidate{{id: id, originalPath: original}}, worker); err != nil {
		t.Fatal(err)
	}
	if len(deleter.deleted) != 1 || !slices.Equal(slices.Sorted(slices.Values(deleter.deleted[0])), slices.Sorted(slices.Values(keys))) {
		t.Errorf("the collector deleted %v, want %v", deleter.deleted, keys)
	}
}

// TestDuplicateKeyListsAreDroppedFromLiveRevisionsDB covers rows tracked while
// the list was stored twice.
func TestDuplicateKeyListsAreDroppedFromLiveRevisionsDB(t *testing.T) {
	pool := artworkRevisionGCTestPool(t)
	ctx := t.Context()
	prefix := fmt.Sprintf("tmdb/movies/%d/", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM artwork_revision_gc_candidates WHERE starts_with(original_path, $1)`, prefix)
	})
	rows, err := pool.Query(ctx, `
		INSERT INTO artwork_revision_gc_candidates (original_path, image_type, object_keys, published_keys, not_before, next_attempt_at, updated_at)
		VALUES
			($1 || 'same', 'poster', '{a,b}', '{a,b}', NOW(), NULL, '2020-01-01'),
			($1 || 'other', 'poster', '{a,b}', '{a}', NOW(), NULL, '2020-01-01'),
			($1 || 'unpublished', 'poster', '{a}', NULL, NOW(), NULL, '2020-01-01'),
			($1 || 'untyped', '', '{a}', '{a}', NOW(), NULL, '2020-01-01'),
			($1 || 'due', 'poster', '{a}', '{a}', NOW(), NOW(), '2020-01-01')
		RETURNING id`, prefix)
	if err != nil {
		t.Fatal(err)
	}
	var first, last int64
	for rows.Next() {
		if err := rows.Scan(&last); err != nil {
			t.Fatal(err)
		}
		if first == 0 {
			first = last
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	keepLadderState(t, pool)
	setVersion := func(version int) {
		if _, err := pool.Exec(ctx, `UPDATE image_ladder_backfill_state SET backfilled_version = $1 WHERE id = 1`, version); err != nil {
			t.Fatal(err)
		}
	}

	collector := NewArtworkRevisionGarbageCollector(pool, &blockingArtworkRevisionDeleter{started: make(chan struct{})})
	cleared := func() (names []string) {
		if err := collector.dropDuplicateKeyLists(ctx, first-1, last); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `
			SELECT COALESCE(array_agg(substr(original_path, length($1) + 1)), '{}') FROM artwork_revision_gc_candidates
			WHERE starts_with(original_path, $1) AND object_keys = '{}' AND updated_at = '2020-01-01'`, prefix).Scan(&names); err != nil {
			t.Fatal(err)
		}
		return names
	}
	setVersion(artworkkey.LadderVersion - 1)
	if names := cleared(); len(names) != 0 {
		t.Errorf("cleared %v while older servers may still read object_keys, want none", names)
	}
	setVersion(artworkkey.LadderVersion)
	if names := cleared(); !slices.Equal(names, []string{"same"}) {
		t.Errorf("cleared %v, want only the live revision whose lists match", names)
	}
}

// TestDuplicateKeyListsSkipRevisionsInUseDB clears more rows than one batch
// while another transaction holds one of them. Waiting for that row with
// others locked is how the sweep and a publication deadlocked.
func TestDuplicateKeyListsSkipRevisionsInUseDB(t *testing.T) {
	pool := artworkRevisionGCTestPool(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	prefix := fmt.Sprintf("tmdb/movies/%d/", time.Now().UnixNano())
	keepLadderState(t, pool)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM artwork_revision_gc_candidates WHERE starts_with(original_path, $1)`, prefix)
	})
	if _, err := pool.Exec(ctx, `UPDATE image_ladder_backfill_state SET backfilled_version = $1 WHERE id = 1`, artworkkey.LadderVersion); err != nil {
		t.Fatal(err)
	}
	const rows = 2*duplicateKeyListBatchSize + 1
	var first, last int64
	if err := pool.QueryRow(ctx, `
		WITH tracked AS (
			INSERT INTO artwork_revision_gc_candidates (original_path, image_type, object_keys, published_keys, not_before)
			SELECT $1 || g, 'poster', '{a,b}', '{a,b}', NOW() FROM generate_series(1, $2::int) g
			RETURNING id
		)
		SELECT min(id), max(id) FROM tracked`, prefix, rows).Scan(&first, &last); err != nil {
		t.Fatal(err)
	}
	publication, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = publication.Rollback(context.Background()) }()
	if _, err := publication.Exec(ctx, `UPDATE artwork_revision_gc_candidates SET updated_at = NOW() WHERE id = $1`, first+1); err != nil {
		t.Fatal(err)
	}

	collector := NewArtworkRevisionGarbageCollector(pool, &blockingArtworkRevisionDeleter{started: make(chan struct{})})
	if err := collector.dropDuplicateKeyLists(ctx, first-1, last); err != nil {
		t.Fatalf("clearing key lists beside a publication: %v", err)
	}
	var left []int64
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(array_agg(id), '{}') FROM artwork_revision_gc_candidates
		WHERE starts_with(original_path, $1) AND object_keys <> '{}'`, prefix).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(left, []int64{first + 1}) {
		t.Errorf("%d of %d rows keep both lists, want only the one in use", len(left), rows)
	}
}

// keepLadderState restores the shared image size backfill state after a test.
func keepLadderState(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	var version int
	if err := pool.QueryRow(t.Context(), `SELECT backfilled_version FROM image_ladder_backfill_state WHERE id = 1`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `UPDATE image_ladder_backfill_state SET backfilled_version = $1 WHERE id = 1`, version); err != nil {
			t.Errorf("restore the image size backfill state: %v", err)
		}
	})
}

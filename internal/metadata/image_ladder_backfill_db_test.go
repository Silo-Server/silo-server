package metadata

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
)

// TestLadderBackfillCandidatesDB runs the ladder backfill candidate query
// against the migrated schema. Every cached backdrop surface (the item, its
// localization, an extra backdrop, and a season) stays a candidate while its manifest
// predates the backdrop's widest rung, and drops out once the manifest lists
// it.
func TestLadderBackfillCandidatesDB(t *testing.T) {
	pool := imageCacheQueueTestPool(t)

	// EXPLAIN plans every UNION arm, so a column the schema lacks fails here.
	if _, err := pool.Exec(t.Context(), "EXPLAIN "+ladderCandidateRowsSQL()); err != nil {
		t.Fatalf("EXPLAIN ladder candidates: %v", err)
	}

	contentID := fmt.Sprintf("zz-ladder-backfill-%d", time.Now().UnixNano())
	originals, extraID := seedLadderBackdrops(t, pool, contentID)
	all := []string{ImageCacheTargetItem, ImageCacheTargetItemBackdrop, ImageCacheTargetItemLocalization, ImageCacheTargetSeason}

	if got := ladderBackdropCandidates(t, pool, contentID, extraID); !slices.Equal(got, all) {
		t.Fatalf("without manifests, candidates = %v, want %v", got, all)
	}

	// Artwork cached under the previous ladder has every rung but the new one.
	recordLadderManifests(t, pool, originals, []string{"original", "w1920", "w1280", "w300"})
	if got := ladderBackdropCandidates(t, pool, contentID, extraID); !slices.Equal(got, all) {
		t.Fatalf("with previous-ladder manifests, candidates = %v, want %v", got, all)
	}

	recordLadderManifests(t, pool, originals, artworkkey.VariantNames(artworkkey.ImageBackdrop))
	if got := ladderBackdropCandidates(t, pool, contentID, extraID); len(got) != 0 {
		t.Fatalf("with current-ladder manifests, candidates = %v, want none", got)
	}
}

// TestLadderBackfillSkipsCandidatesHeldByJobsDB checks which job states keep a
// ladder candidate out of an EnqueueLadderBackfill batch. A job for the same
// source that is queued, running, or parked after failing holds the row. No job,
// a succeeded job, a failed job whose cooldown is over, or a job for an older
// source or another image type leaves it to be enqueued.
//
// It also checks which of them let the backfill finish: only a job that failed
// for good. One such image must not hold the backfill open, and an image that may
// still recover must, because no sweep queues it again once the backfill is
// recorded as finished.
func TestLadderBackfillSkipsCandidatesHeldByJobsDB(t *testing.T) {
	pool := imageCacheQueueTestPool(t)
	ctx := t.Context()

	contentID := fmt.Sprintf("zz-ladder-held-%d", time.Now().UnixNano())
	const (
		source = "https://image.tmdb.org/t/p/original/poster.jpg"
		gone   = "imagecache: download: unexpected status 404"
	)
	base := "tmdb/movies/" + contentID
	cleanup := func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM metadata_image_cache_jobs WHERE target_content_id = $1`, contentID)
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id = $1`, contentID)
		_, _ = pool.Exec(bg, `DELETE FROM artwork_revision_gc_candidates WHERE original_path LIKE $1 || '%'`, base)
	}
	cleanup()
	t.Cleanup(cleanup)

	// No manifest lists the poster's new rung, so the poster is a candidate.
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, tmdb_id, poster_source_path, poster_path)
		VALUES ($1, 'movie', 'Ladder held', '1', $2, $3)
	`, contentID, source, base+"/poster/original.r1.webp"); err != nil {
		t.Fatalf("seed media item: %v", err)
	}

	cases := []struct {
		name      string
		status    string // empty for no job
		source    string
		imageType string        // defaults to poster
		retry     time.Duration // next_attempt_at relative to now
		lastError string
		held      bool
		finished  bool // whether the backfill counts the poster as done
	}{
		{name: "no job"},
		{name: "queued", status: ImageCacheStatusQueued, source: source, retry: time.Hour, held: true},
		{name: "running", status: ImageCacheStatusRunning, source: source, held: true},
		{name: "failed and parked", status: ImageCacheStatusFailed, source: source, retry: imageCacheFailedCooldown, lastError: "imagecache: download: context deadline exceeded", held: true},
		{name: "source gone, queued for a weekly retry", status: ImageCacheStatusQueued, source: source, retry: imageCacheDeferredRetry, lastError: gone, held: true},
		{name: "source gone, failed for good", status: ImageCacheStatusFailed, source: source, retry: imageCachePermanentPark, lastError: gone, held: true, finished: true},
		{name: "older source failed for good", status: ImageCacheStatusFailed, source: "https://image.tmdb.org/t/p/original/old.jpg", retry: imageCachePermanentPark, lastError: gone},
		{name: "storage not mounted on one server", status: ImageCacheStatusQueued, source: source, retry: time.Hour, lastError: localImageStorageUnavailable + ": /media", held: true},
		{name: "failed with its cooldown over", status: ImageCacheStatusFailed, source: source, retry: -time.Minute},
		{name: "succeeded", status: ImageCacheStatusSucceeded, source: source},
		{name: "queued for an older source", status: ImageCacheStatusQueued, source: "https://image.tmdb.org/t/p/original/old.jpg"},
		{name: "queued for another image type", status: ImageCacheStatusQueued, source: source, imageType: ImageCacheImageLogo},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := pool.Exec(ctx, `DELETE FROM metadata_image_cache_jobs WHERE target_content_id = $1`, contentID); err != nil {
				t.Fatalf("clear jobs: %v", err)
			}
			if tc.status != "" {
				if _, err := pool.Exec(ctx, `
					INSERT INTO metadata_image_cache_jobs (
						target_type, target_content_id, series_id, source_path, provider_id,
						provider_content_id, content_type, image_type, target_language,
						status, next_attempt_at, locked_at, last_error
					)
					VALUES (
						'item', $1, $1, $2, 'tmdb', '1', 'movie', $5, '',
						$3::text, NOW() + $4::double precision * interval '1 second',
						CASE WHEN $3::text = 'running' THEN NOW() END, $6
					)
				`, contentID, tc.source, tc.status, tc.retry.Seconds(), cmp.Or(tc.imageType, ImageCacheImagePoster), tc.lastError); err != nil {
					t.Fatalf("seed job: %v", err)
				}
			}

			// Read the statement EnqueueLadderBackfill sends without enqueueing
			// anything; the limit leaves room for every candidate in a shared
			// database.
			var enqueueable int
			if err := pool.QueryRow(ctx, `
				SELECT count(*)
				FROM (`+ladderBackfillBatchSQL()+`) batch
				WHERE batch.target_type = 'item'
				  AND batch.image_type = 'poster'
				  AND batch.target_content_id = $2
			`, math.MaxInt32, contentID).Scan(&enqueueable); err != nil {
				t.Fatalf("query ladder backfill batch: %v", err)
			}
			want := 1
			if tc.held {
				want = 0
			}
			if enqueueable != want {
				t.Fatalf("enqueueable candidates = %d, want %d", enqueueable, want)
			}
			// Read the rows behind the completion check; the check itself
			// covers every fixture in a shared database.
			var finished bool
			if err := pool.QueryRow(ctx, `
				SELECT NOT EXISTS (
					SELECT 1 FROM (`+ladderRemainingRowsSQL(ladderCandidateRowsSQL())+`) remaining
					WHERE remaining.target_type = 'item' AND remaining.image_type = 'poster' AND remaining.target_content_id = $1
				)`, contentID).Scan(&finished); err != nil {
				t.Fatalf("query remaining ladder artwork: %v", err)
			}
			if finished != tc.finished {
				t.Fatalf("poster counts as done = %v, want %v", finished, tc.finished)
			}
		})
	}
}

// ladderPlanNode is one node of an EXPLAIN (ANALYZE, FORMAT JSON) plan.
type ladderPlanNode struct {
	Relation string  `json:"Relation Name"`
	Rows     float64 `json:"Actual Rows"`
	Filtered float64 `json:"Rows Removed by Filter"`
	Compared float64 `json:"Rows Removed by Join Filter"`
	Loops    float64 `json:"Actual Loops"`
	Plans    []ladderPlanNode
}

// work returns how many rows the plan read from relation, and how many pairs of
// rows it compared and dropped in joins.
func (n ladderPlanNode) work(relation string) (read, compared float64) {
	if n.Relation == relation {
		read = (n.Rows + n.Filtered) * n.Loops
	}
	compared = n.Compared * n.Loops
	for _, child := range n.Plans {
		r, c := child.work(relation)
		read, compared = read+r, compared+c
	}
	return read, compared
}

// TestLadderBackfillChecksUseIndexesDB runs both checks that end a backfill on a
// catalog with 3,000 images whose job failed for good and 3,000 image manifests.
// The whole-catalog check must find each image's job through the index: comparing
// every left-out image with every such job takes minutes once a catalog has many.
// The check under the lock, after one title was written, must not read every
// manifest, because artwork updates wait for it.
func TestLadderBackfillChecksUseIndexesDB(t *testing.T) {
	pool := imageCacheQueueTestPool(t)
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	const images = 3000
	prefix := fmt.Sprintf("zz-ladder-plan-%d-", time.Now().UnixNano())
	for _, statement := range []string{
		`INSERT INTO media_items (content_id, type, title, poster_source_path, poster_path)
			SELECT $1 || n, 'movie', 'Ladder plan', 'https://image.tmdb.org/t/p/original/' || $1 || n || '.jpg', 'tmdb/movies/' || $1 || n || '/poster/original.r1.webp'
			FROM generate_series(1, $2::int) n`,
		`INSERT INTO artwork_revision_gc_candidates (original_path, image_type, object_keys, not_before)
			SELECT 'tmdb/movies/' || $1 || n || '/poster/original.r1.webp', 'poster', ARRAY['tmdb/movies/' || $1 || n || '/poster/w780.r1.webp'], NOW()
			FROM generate_series(1, $2::int) n`,
		`INSERT INTO metadata_image_cache_jobs (target_type, target_content_id, series_id, source_path, provider_id,
				provider_content_id, content_type, image_type, status, next_attempt_at)
			SELECT 'item', $1 || n, $1 || n, 'https://image.tmdb.org/t/p/original/' || $1 || n || '.jpg', 'tmdb', '1', 'movie', 'poster', 'failed', NOW() + interval '100 years'
			FROM generate_series(1, $2::int) n`,
	} {
		if _, err := tx.Exec(ctx, statement, prefix, images); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	if _, err := tx.Exec(ctx, `ANALYZE media_items, artwork_revision_gc_candidates, metadata_image_cache_jobs`); err != nil {
		t.Fatal(err)
	}
	explain := func(check string, args ...any) ladderPlanNode {
		t.Helper()
		var plan []struct{ Plan ladderPlanNode }
		if err := tx.QueryRow(ctx, `EXPLAIN (ANALYZE, TIMING OFF, FORMAT JSON) SELECT EXISTS (`+check+`)`, args...).Scan(&plan); err != nil {
			t.Fatalf("explain: %v", err)
		}
		return plan[0].Plan
	}

	if _, compared := explain(ladderRemainingRowsSQL(ladderCandidateRowsSQL())).work(""); compared > 10*images {
		t.Errorf("the whole-catalog check compared %.0f pairs of images and jobs for %d left-out images", compared, images)
	}

	// A savepoint has a transaction ID of its own, so this title is the only row
	// written since that ID.
	if _, err := tx.Exec(ctx, `SAVEPOINT edit`); err != nil {
		t.Fatal(err)
	}
	var since string
	if err := tx.QueryRow(ctx, `UPDATE media_items SET title = 'Edited' WHERE content_id = $1 RETURNING xmin::text`, prefix+"1").Scan(&since); err != nil {
		t.Fatal(err)
	}
	if read, _ := explain(ladderRemainingRowsSQL(ladderCandidateRowsSinceSQL()), since).work("artwork_revision_gc_candidates"); read > 10 {
		t.Errorf("the check under the lock read %.0f image manifests for one written title", read)
	}
}

// seedLadderBackdrops caches a provider backdrop on the item, its German
// localization, one extra backdrop row, and a season, returning each
// surface's original key and the extra backdrop's row ID.
func seedLadderBackdrops(t *testing.T, pool *pgxpool.Pool, contentID string) (map[string]string, int64) {
	t.Helper()
	ctx := t.Context()
	base := "tmdb/movies/" + contentID
	originals := map[string]string{
		ImageCacheTargetItem:             base + "/backdrop/original.r1.webp",
		ImageCacheTargetItemLocalization: base + "/localizations/de/backdrop/original.r2.webp",
		ImageCacheTargetItemBackdrop:     base + "/x1/backdrop/original.r3.webp",
		ImageCacheTargetSeason:           base + "/seasons/1/backdrop/original.r4.webp",
	}
	cleanup := func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM media_item_localizations WHERE content_id = $1`, contentID)
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id = $1`, contentID)
		_, _ = pool.Exec(bg, `DELETE FROM artwork_revision_gc_candidates WHERE original_path LIKE $1 || '%'`, base)
	}
	cleanup()
	t.Cleanup(cleanup)

	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, tmdb_id, backdrop_source_path, backdrop_path)
		VALUES ($1, 'movie', 'Ladder backfill', '1', 'https://image.tmdb.org/t/p/original/item.jpg', $2)
	`, contentID, originals[ImageCacheTargetItem]); err != nil {
		t.Fatalf("seed media item: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_item_localizations (content_id, language, backdrop_source_path, backdrop_path)
		VALUES ($1, 'de', 'https://image.tmdb.org/t/p/original/de.jpg', $2)
	`, contentID, originals[ImageCacheTargetItemLocalization]); err != nil {
		t.Fatalf("seed localization: %v", err)
	}
	var extraID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_item_backdrops (content_id, ordinal, source_path, path)
		VALUES ($1, 1, 'https://image.tmdb.org/t/p/original/extra.jpg', $2)
		RETURNING id
	`, contentID, originals[ImageCacheTargetItemBackdrop]).Scan(&extraID); err != nil {
		t.Fatalf("seed extra backdrop: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO seasons (content_id, series_id, season_number, backdrop_source_path, backdrop_path)
		VALUES ($1 || '-s1', $1, 1, 'https://image.tmdb.org/t/p/original/season.jpg', $2)
	`, contentID, originals[ImageCacheTargetSeason]); err != nil {
		t.Fatalf("seed season: %v", err)
	}
	return originals, extraID
}

// ladderBackdropCandidates returns the target types of the item's backdrop
// ladder candidates, sorted, checking that the extra backdrop is targeted by
// its row ID.
func ladderBackdropCandidates(t *testing.T, pool *pgxpool.Pool, contentID string, extraID int64) []string {
	t.Helper()
	rows, err := pool.Query(t.Context(), `
		SELECT c.target_type, c.target_content_id
		FROM (`+ladderCandidateRowsSQL()+`) c
		WHERE c.image_type = 'backdrop' AND c.series_id = $1
		ORDER BY c.target_type
	`, contentID)
	if err != nil {
		t.Fatalf("query ladder candidates: %v", err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var targetType, targetID string
		if err := rows.Scan(&targetType, &targetID); err != nil {
			t.Fatalf("scan ladder candidate: %v", err)
		}
		if targetType == ImageCacheTargetItemBackdrop && targetID != strconv.FormatInt(extraID, 10) {
			t.Fatalf("extra backdrop target_content_id = %q, want its row id %d", targetID, extraID)
		}
		got = append(got, targetType)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate ladder candidates: %v", err)
	}
	return got
}

// recordLadderManifests records a revision manifest listing variants for each
// original, as the cacher does after a successful upload.
func recordLadderManifests(t *testing.T, pool *pgxpool.Pool, originals map[string]string, variants []string) {
	t.Helper()
	for _, original := range originals {
		keys := make([]string, 0, len(variants))
		for _, variant := range variants {
			keys = append(keys, artworkkey.Variant(original, variant))
		}
		if _, err := pool.Exec(t.Context(), `
			INSERT INTO artwork_revision_gc_candidates (original_path, image_type, object_keys, not_before)
			VALUES ($1, 'backdrop', $2, NOW())
			ON CONFLICT (original_path) DO UPDATE SET object_keys = EXCLUDED.object_keys
		`, original, keys); err != nil {
			t.Fatalf("record manifest for %s: %v", original, err)
		}
	}
}

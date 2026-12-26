package metadata

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/imagesize"
)

// posterLargeRung is the widest poster rung, the one the latest ladder
// version added.
var posterLargeRung = imagesize.Variant(artworkkey.ImagePoster, imagesize.Large)

// Only a completed publication advertises artwork: a legacy GC-only record is
// unknown, an upload in progress is a placeholder, a retry keeps the keys the
// last publication made, and a collected revision is a placeholder again.
func TestArtworkPublicationLifecycleDB(t *testing.T) {
	pool := artworkPublicationTestPool(t)
	ctx := t.Context()
	original := fmt.Sprintf("tmdb/movies/publication-life-%d/poster/original.rev.webp", time.Now().UnixNano())
	large, medium := variantKey(original, posterLargeRung), variantKey(original, "w500")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM artwork_revision_gc_candidates WHERE original_path=$1`, original)
	})
	tracker := catalog.NewArtworkRevisionTracker(pool)
	store := NewArtworkPublicationStore(pool)
	read := func() (ArtworkAvailability, bool) {
		t.Helper()
		states, err := store.ArtworkAvailability(ctx, []string{original})
		if err != nil {
			t.Fatal(err)
		}
		state, known := states[original]
		return state, known
	}
	track := func(keys []string) {
		t.Helper()
		if err := tracker.TrackArtworkRevision(ctx, original, "poster", keys); err != nil {
			t.Fatal(err)
		}
	}
	// GC registration alone is not evidence of an incomplete publication.
	if _, err := pool.Exec(ctx, `INSERT INTO artwork_revision_gc_candidates(original_path,image_type,not_before)
        VALUES($1,'poster',NOW())`, original); err != nil {
		t.Fatal(err)
	}
	if state, known := read(); known || selectPublishedVariant(large, state, known) != medium {
		t.Fatal("legacy GC-only row was not left to the established rung")
	}
	track(nil)
	if state, known := read(); selectPublishedVariant(large, state, known) != "" {
		t.Fatal("upload in progress was advertised")
	}
	track([]string{original, large, medium})
	if state, known := read(); selectPublishedVariant(large, state, known) != large {
		t.Fatal("published rung was not advertised")
	}
	track(nil)
	if state, _ := read(); !slices.Contains(state.Published, large) {
		t.Fatal("retry discarded publication")
	}
	if _, err := pool.Exec(ctx, `UPDATE artwork_revision_gc_candidates SET deleted_at = NOW() WHERE original_path=$1`, original); err != nil {
		t.Fatal(err)
	}
	if state, known := read(); !known || selectPublishedVariant(large, state, known) != "" {
		t.Fatal("collected revision was advertised")
	}
}

// A logo_width past the large logo promises an image at least that wide, so a
// logo cached before the ladder had w1920 answers with its original, never a
// narrower rung.
func TestLogoWithoutWidestRungServesOriginal(t *testing.T) {
	original := "tmdb/movies/1/logo/original.rev.webp"
	wide, large, medium := variantKey(original, "w1920"), variantKey(original, "w1280"), variantKey(original, "w500")
	for name, tc := range map[string]struct {
		published []string
		known     bool
		want      string
	}{
		"no manifest":           {nil, false, original},
		"earlier ladder":        {[]string{original, large, medium}, true, original},
		"original not uploaded": {[]string{large, medium}, true, large},
		"current ladder":        {[]string{original, wide, large, medium}, true, wide},
	} {
		if got := selectPublishedVariant(wide, ArtworkAvailability{Published: tc.published}, tc.known); got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}

// A server still on ladder v3 can publish a logo after the v4 backfill
// finished. The database has to reopen the backfill, or that logo never gets
// its w1920.
func TestLogoFromEarlierLadderReopensBackfillDB(t *testing.T) {
	pool := artworkPublicationTestPool(t)
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `UPDATE image_ladder_backfill_state SET backfilled_version = 4 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	publish := func(id string, variants ...string) (version int) {
		t.Helper()
		original := "tmdb/movies/" + id + "/logo/original.rev.webp"
		keys := []string{original}
		for _, variant := range variants {
			keys = append(keys, variantKey(original, variant))
		}
		if _, err := tx.Exec(ctx, `INSERT INTO artwork_revision_gc_candidates(original_path, image_type, not_before, published_keys)
			VALUES ($1, 'logo', NOW(), $2)`, original, keys); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO media_items(content_id, type, title, sort_title, logo_path)
			VALUES ($1, 'movie', $1, $1, $2)`, id, original); err != nil {
			t.Fatal(err)
		}
		if err := tx.QueryRow(ctx, `SELECT backfilled_version FROM image_ladder_backfill_state WHERE id = 1`).Scan(&version); err != nil {
			t.Fatal(err)
		}
		return version
	}
	if got := publish("ladder-fence-v4", "w1920", "w1280", "w500"); got != 4 {
		t.Fatalf("a complete logo set the backfilled version to %d, want 4", got)
	}
	if got := publish("ladder-fence-v3", "w1280", "w500"); got != 3 {
		t.Fatalf("a logo without w1920 left the backfilled version at %d, want 3", got)
	}
}

func artworkPublicationTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

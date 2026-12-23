package metadata

import (
	"context"
	"os"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestArtworkSweepPrefixesPostgres runs the tracked-prefix lookup against the
// migrated schema. Every prefix holding a tracked revision is swept, so a plugin
// gets its prefix covered without core naming it. A namespace artwork links
// never serve, the collection image namespaces with their uploads, and a name
// that isn't lowercase or is tracked under two spellings are left out.
func TestArtworkSweepPrefixesPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	paths := []string{
		"sweeptest-plugin/movies/603/poster/original.aaa.webp",
		"sweeptest-plugin/movies/604/poster/original.bbb.webp",
		"backups/sweeptest/movies/603/poster/original.ccc.webp",
		"collection-images/sweeptest/collage/original.eee.webp",
		"library-posters/sweeptest/poster/original.iii.webp",
		"sweeptest-alias/movies/603/poster/original.fff.webp",
		"SweepTest-Alias/movies/603/poster/original.ggg.webp",
		"SweepTest-Upper/movies/603/poster/original.hhh.webp",
		"sweeptest-no-directory",
		"/sweeptest-leading-slash/poster/original.ddd.webp",
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(),
			`DELETE FROM artwork_revision_gc_candidates WHERE original_path = ANY($1)`, paths)
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO artwork_revision_gc_candidates (original_path, image_type, not_before, next_attempt_at)
		SELECT p, 'poster', now(), NULL FROM unnest($1::text[]) AS p
		ON CONFLICT (original_path) DO NOTHING`, paths); err != nil {
		t.Fatal(err)
	}

	got, aliased, err := NewArtworkStorageSweeper(pool, &fakeArtworkStorage{}).Prefixes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"sweeptest-alias/", "sweeptest-upper/"} {
		if !slices.Contains(aliased, name) {
			t.Errorf("aliased = %v, want %q, tracked under another spelling", aliased, name)
		}
	}
	if !slices.Contains(got, "sweeptest-plugin/") {
		t.Errorf("prefixes = %v, want the plugin prefix sweeptest-plugin/", got)
	}
	for _, unwanted := range []string{"backups/", "collection-images/", "library-posters/", "sweeptest-alias/", "SweepTest-Alias/", "SweepTest-Upper/", "sweeptest-no-directory/", "/"} {
		if slices.Contains(got, unwanted) {
			t.Errorf("prefixes = %v, must not include %q", got, unwanted)
		}
	}
	if !slices.IsSorted(got) {
		t.Errorf("prefixes = %v, want sorted", got)
	}
}

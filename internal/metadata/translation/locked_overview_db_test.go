package translation

import (
	"os"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Provider text doesn't show over a locked overview, so the item still needs a
// translation there. An AI translation of it, or an unlocked item, doesn't.
func TestLockedOverviewStillNeedsTranslationDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	// One connection, which holds the temporary tables.
	config.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(t.Context(), `
		CREATE TEMP TABLE media_items (LIKE public.media_items INCLUDING DEFAULTS);
		CREATE TEMP TABLE media_item_libraries (LIKE public.media_item_libraries INCLUDING DEFAULTS);
		CREATE TEMP TABLE media_item_localizations (LIKE public.media_item_localizations INCLUDING DEFAULTS);
		INSERT INTO media_items (content_id, type, title, status, genres, overview, default_metadata_language, locked_fields)
		SELECT id, 'movie', 'Film', 'matched', '{}', 'Own.', 'en', locks
		FROM (VALUES ('open', '{}'::integer[]), ('locked', ARRAY[1]), ('translated', ARRAY[1])) v(id, locks);
		INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ('open', 1), ('locked', 1), ('translated', 1);
		INSERT INTO media_item_localizations (content_id, language, title, sort_title, overview, tagline, overview_source,
			poster_path, poster_thumbhash, backdrop_path, backdrop_thumbhash, logo_path)
		SELECT id, 'fr', '', '', 'Texte.', '', source, '', '', '', '', ''
		FROM (VALUES ('open', 'provider'), ('locked', 'provider'), ('translated', 'ai')) v(id, source);
	`); err != nil {
		t.Fatal(err)
	}
	repo := NewPgRepository(pool)
	for id, want := range map[string]int{"open": 0, "locked": 1, "translated": 0} {
		missing, err := repo.CountMissingFields(t.Context(), id, "fr")
		if err != nil {
			t.Fatal(err)
		}
		if missing != want {
			t.Errorf("%s: missing fields = %d, want %d", id, missing, want)
		}
	}
	items, err := repo.LibraryItemsMissing(t.Context(), 1, "fr")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(items, []string{"locked"}) {
		t.Errorf("items to translate = %q, want only the locked one", items)
	}
	item, err := repo.ItemText(t.Context(), "locked")
	if err != nil {
		t.Fatal(err)
	}
	if !item.OverviewLocked {
		t.Error("the locked item reads as unlocked")
	}
}

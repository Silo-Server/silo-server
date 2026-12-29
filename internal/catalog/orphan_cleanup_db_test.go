package catalog

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/webhooksync/webhooksynctest"
)

// Use the actual cleanup predicate against the migrated schema and live webhook
// references. A stale Plex-table reference makes this query fail with 42P01.
func TestOrphanCleanupAfterPlexTableDropPostgres(t *testing.T) {
	tx := webhooksynctest.BeginAfterPlexDrop(t)
	suffix := uuid.NewString()
	orphan, webhook := "drop-test-orphan-"+suffix, "drop-test-webhook-"+suffix
	if _, err := tx.Exec(t.Context(), `INSERT INTO media_items(content_id,type,title,status) VALUES ($1,'movie','Orphan','pending'), ($2,'movie','Webhook','pending')`, orphan, webhook); err != nil {
		t.Fatal(err)
	}
	webhooksynctest.SeedItemState(t, tx, webhook, 0)
	rows, err := tx.Query(t.Context(), `SELECT mi.content_id FROM public.media_items mi `+orphanedProvisionalMediaItemPredicate+` AND mi.content_id IN ($1,$2) ORDER BY mi.content_id`, orphan, webhook)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{orphan}) {
		t.Fatalf("cleanup candidates = %v", got)
	}
}

// TestUnusedContentIDsCoversEveryRenamedReferenceDB guards the check that lets a
// movie take its provider's ID without a rename. A table the rename moves but
// the check doesn't read would leave its rows on the old ID when a deleted movie
// comes back.
func TestUnusedContentIDsCoversEveryRenamedReferenceDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	// What may stay behind: rows about the old ID itself, rows that are built
	// again, and work for an item that is gone.
	leftBehind := []string{
		"catalog_item_change_events", "catalog_search_index_events", "catalog_search_unconfirmed_writes",
		"download_change_events", "download_storage_events",
		"item_cowatch", "recommendation_cache",
		"local_artwork_observations", "local_sidecar_fingerprints", "metadata_refresh_debt", "metadata_translation_jobs",
		"release_events",    // checked through movie_availability, which is written with it
		"item_availability", // books
		"media_extras",      // an extra's own ID
	}
	// The columns silo_rename_content_ids moves for a movie: soft references by
	// name, without the ones that name a series, season or episode.
	rows, err := pool.Query(t.Context(), `
		SELECT DISTINCT c.table_name::text
		FROM information_schema.columns c
		JOIN information_schema.tables t ON t.table_schema = c.table_schema AND t.table_name = c.table_name AND t.table_type = 'BASE TABLE'
		WHERE c.table_schema = 'public' AND c.data_type IN ('text', 'character varying', 'character')
		  AND c.column_name IN ('media_item_id', 'content_id', 'library_item_id', 'cover_item', 'item_id', 'similar_item_id', 'source_item_id')
		  AND c.table_name NOT LIKE 'content\_id\_migration%'
		  AND NOT EXISTS (
			SELECT 1 FROM pg_constraint con
			JOIN pg_attribute a ON a.attrelid = con.conrelid AND a.attnum = ANY(con.conkey) AND a.attname = c.column_name
			WHERE con.contype = 'f' AND con.conrelid = format('public.%I', c.table_name)::regclass
			  AND con.confrelid IN ('media_items'::regclass, 'seasons'::regclass, 'episodes'::regclass)
		  )`)
	if err != nil {
		t.Fatal(err)
	}
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range tables {
		if table == "seasons" || slices.Contains(leftBehind, table) || strings.Contains(unusedContentIDsSQL, "public."+table+" ") {
			continue
		}
		t.Errorf("%s can keep a deleted movie's content ID: read it in unusedContentIDsSQL, or list it here with the reason it may stay behind", table)
	}

	// An announcement counts in any library: a file can come back in another one.
	const announced = "local-announced-elsewhere"
	if _, err := pool.Exec(t.Context(), `INSERT INTO movie_availability (library_id, item_id) VALUES (999999, $1)`, announced); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM movie_availability WHERE item_id = $1`, announced)
	})
	unused, err := NewItemRepository(pool).UnusedContentIDs(t.Context(), []string{"local-unused", announced})
	if err != nil || !slices.Equal(unused, []string{"local-unused"}) {
		t.Errorf("unused IDs = %v, %v, want only local-unused", unused, err)
	}
}

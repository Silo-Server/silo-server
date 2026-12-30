package migrations

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

func TestLibraryCollectionMembersMigrationPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("collection_members_%d", time.Now().UnixNano())
	cfg.RuntimeParams["search_path"] = schema
	db := stdlib.OpenDB(*cfg)
	defer db.Close()
	ctx := t.Context()
	exec := func(query string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE SCHEMA " + schema)
	defer func() { _, _ = db.ExecContext(context.Background(), "DROP SCHEMA "+schema+" CASCADE") }()
	exec(`
	CREATE TABLE episodes(content_id text COLLATE "C" PRIMARY KEY);
	CREATE TABLE seasons(content_id text COLLATE "C" PRIMARY KEY);
	CREATE TABLE library_collection_items(collection_id text, media_item_id text COLLATE "C", position int, source_rank int, PRIMARY KEY(collection_id, media_item_id));
	CREATE INDEX idx_library_collection_items_order ON library_collection_items(collection_id,position,source_rank,media_item_id);
	CREATE INDEX library_collection_items_continuation_idx ON library_collection_items(collection_id,COALESCE(position,0),media_item_id);
	INSERT INTO library_collection_items SELECT (n%2)::text,n::text,n,0 FROM generate_series(1,2100) n;`)
	files := fstest.MapFS{}
	for _, name := range []string{
		"20261206153438_library_collection_episode_season_members.sql",
		"20261213141905_backfill_library_collection_members.sql",
		"20261213141908_promote_library_collection_members.sql",
	} {
		data, err := FS.ReadFile("sql/" + name)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = &fstest.MapFile{Data: []byte(strings.ReplaceAll(string(data), "public.", schema+"."))}
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, db, files, goose.WithTableName(schema+".goose_db_version"))
	if err != nil {
		t.Fatal(err)
	}
	queryInt := func(query string) int {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx, query).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	const heap = "SELECT pg_relation_filenode('library_collection_items')"
	before := queryInt(heap)
	// A merge on a running server holds episodes and then writes collection
	// items while the migration wants both.
	merge, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = merge.Rollback() }()
	if _, err := merge.ExecContext(ctx, "LOCK TABLE episodes IN ROW EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	migrated := make(chan error, 1)
	go func() {
		_, err := provider.UpByOne(ctx)
		migrated <- err
	}()
	for deadline := time.Now().Add(5 * time.Second); queryInt("SELECT count(*) FROM pg_locks WHERE relation = 'episodes'::regclass AND NOT granted") == 0; {
		if time.Now().After(deadline) {
			t.Fatal("the migration never asked for the episodes lock")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := merge.ExecContext(ctx, "UPDATE library_collection_items SET source_rank = source_rank WHERE media_item_id = '1'"); err != nil {
		t.Fatalf("a merge that overlaps the migration: %v", err)
	}
	if err := merge.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-migrated; err != nil {
		t.Fatal(err)
	}
	// An old replica can still update a title before its batch has run.
	exec("UPDATE library_collection_items SET position=42 WHERE media_item_id='1'")
	if queryInt("SELECT count(*) FROM library_collection_items WHERE member_id='1'") != 1 {
		t.Fatal("position update left title without a key")
	}
	// An interrupted concurrent build can leave an invalid candidate.
	if _, err := db.ExecContext(ctx, "CREATE UNIQUE INDEX CONCURRENTLY library_collection_items_member_candidate ON library_collection_items(collection_id)"); err == nil {
		t.Fatal("expected duplicate collection IDs to fail the index build")
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
	if queryInt(heap) != before {
		t.Error("migration rewrote the collection table")
	}
	if queryInt("SELECT count(*) FROM library_collection_items WHERE member_id=media_item_id") != 2100 {
		t.Error("missing migrated titles")
	}
	if queryInt("SELECT count(DISTINCT xmin::text) FROM library_collection_items WHERE media_item_id <> '1'") < 2 {
		t.Error("existing items were not backfilled in separate commits")
	}

	exec(`INSERT INTO episodes VALUES ('episode');
	INSERT INTO library_collection_items(collection_id,episode_id) VALUES ('1','episode');
	UPDATE episodes SET content_id='new-id';`)
	// Simulate failure after promotion but before Goose records its version.
	exec("DELETE FROM goose_db_version WHERE version_id=20261213141908")
	if _, err := provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Down(ctx); err == nil {
		t.Fatal("downgrade discarded an episode")
	}
	if queryInt("SELECT count(*) FROM library_collection_items WHERE member_id='new-id'") != 1 {
		t.Fatal("episode rekey lost on downgrade")
	}
	exec("DELETE FROM episodes")
	if _, err := provider.DownTo(ctx, 0); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO library_collection_items(collection_id,media_item_id) VALUES ('1','1')
	ON CONFLICT(collection_id,media_item_id) DO UPDATE SET position=99`)
	if _, err := provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
	if queryInt("SELECT position FROM library_collection_items WHERE member_id='1'") != 99 {
		t.Fatal("title update lost across downgrade and upgrade")
	}
}

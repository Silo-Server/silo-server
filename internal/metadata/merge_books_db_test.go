package metadata_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/bookworks"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// An admin merges two audiobooks, whose status is empty: the merged one and
// its book must go. A merge that kept them would report success and leave an
// edition without files. Books themselves are refused, because the next scan
// would sort their editions out again.
func TestMergeItemsOnBooksDB(t *testing.T) {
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
	tag := fmt.Sprintf("merge-books-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, tag+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE name = $1`, tag)
	})
	works := bookworks.NewService(pool)
	service := metadata.NewMetadataService(nil, nil, nil, catalog.NewItemRepository(pool), nil, nil, nil, nil, catalog.NewFolderRepository(pool), nil,
		scanner.NewFileRepository(pool), nil, nil, nil)
	service.SetBookWorks(works)
	var folder int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('books', $1, true) RETURNING id`, tag).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	add := func(name string) (id, workID string) {
		id = tag + "-" + name
		if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'audiobook', $1, '')`, id); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, folder); err != nil {
			t.Fatal(err)
		}
		if workID, err = works.EnsureWork(ctx, id); err != nil {
			t.Fatal(err)
		}
		return id, workID
	}
	from, fromWork := add("from")
	to, toWork := add("to")

	if err := service.MergeItems(ctx, fromWork, toWork); err == nil {
		t.Fatal("two books were merged as items")
	}
	if err := service.MergeItems(ctx, from, to); err != nil {
		t.Fatal(err)
	}
	var left []string
	if err := pool.QueryRow(ctx, `SELECT array_agg(content_id) FROM media_items WHERE content_id = ANY($1)`, []string{from, fromWork, to, toWork}).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if len(left) != 2 {
		t.Fatalf("items left after the merge = %q, want %s and its book %s", left, to, toWork)
	}
}

package catalog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/overlays"
)

type manualBatchTestFixture struct {
	pool    *pgxpool.Pool
	repo    *LibraryCollectionRepository
	suffix  int64
	libA    int
	libB    int
	colID   string
	smartID string
}

func newManualBatchTestFixture(t *testing.T) *manualBatchTestFixture {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	f := &manualBatchTestFixture{pool: pool, repo: NewLibraryCollectionRepository(pool), suffix: time.Now().UnixNano()}
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, TRUE) RETURNING id`, fmt.Sprintf("batch-col-a-%d", f.suffix)).Scan(&f.libA); err != nil {
		t.Fatalf("seed libA: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, TRUE) RETURNING id`, fmt.Sprintf("batch-col-b-%d", f.suffix)).Scan(&f.libB); err != nil {
		t.Fatalf("seed libB: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id IN ($1, $2)`, f.libA, f.libB)
	})

	for i, name := range []string{"a", "b", "c", "other"} {
		cid := f.id(name)
		imdb := fmt.Sprintf("tt%07d", (f.suffix%1000000)+int64(i))
		if name == "other" {
			imdb = fmt.Sprintf("tt%07d", f.suffix%1000000)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO media_items (content_id, type, title, year, imdb_id, tmdb_id)
			VALUES ($1, 'movie', $2, $3, $4, $5)
		`, cid, name, 2000+i, imdb, strconv.Itoa(500000+i)); err != nil {
			t.Fatalf("seed item %s: %v", name, err)
		}
		folderID := f.libA
		if name == "other" {
			folderID = f.libB
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, cid, folderID); err != nil {
			t.Fatalf("link item %s: %v", name, err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, cid)
		})
	}

	col, err := f.repo.Create(ctx, CreateLibraryCollectionInput{LibraryID: f.libA, Slug: fmt.Sprintf("batch-manual-%d", f.suffix), Title: "Manual", CollectionType: "manual"})
	if err != nil {
		t.Fatalf("create manual collection: %v", err)
	}
	t.Cleanup(func() { _ = f.repo.Delete(context.Background(), col.ID) })
	f.colID = col.ID

	smart, err := f.repo.Create(ctx, CreateLibraryCollectionInput{LibraryID: f.libA, Slug: fmt.Sprintf("batch-smart-%d", f.suffix), Title: "Smart", CollectionType: "smart"})
	if err != nil {
		t.Fatalf("create smart collection: %v", err)
	}
	t.Cleanup(func() { _ = f.repo.Delete(context.Background(), smart.ID) })
	f.smartID = smart.ID
	return f
}

func (f *manualBatchTestFixture) id(name string) string {
	return fmt.Sprintf("batch-col-%s-%d", name, f.suffix)
}

func TestLibraryCollectionManualBatchOpsDB(t *testing.T) {
	f := newManualBatchTestFixture(t)
	ctx := context.Background()

	// Library-scoped external ref resolution avoids false ambiguity from libB.
	sharedIMDb := fmt.Sprintf("tt%07d", f.suffix%1000000)
	scoped, err := NewOverlayRefResolver(f.pool).ResolveExternalRefsInLibraries(ctx, overlays.ExternalRefBatch{IMDbIDs: []string{sharedIMDb}}, []int{f.libA})
	if err != nil || scoped.AmbiguousIMDb[sharedIMDb] || scoped.ByIMDb[sharedIMDb] != f.id("a") {
		t.Fatalf("scoped resolve = %+v, err=%v", scoped, err)
	}
	global, err := NewOverlayRefResolver(f.pool).ResolveExternalRefsInLibraries(ctx, overlays.ExternalRefBatch{IMDbIDs: []string{sharedIMDb}}, nil)
	if err != nil || !global.AmbiguousIMDb[sharedIMDb] {
		t.Fatalf("global resolve should mark %s ambiguous, got %+v err=%v", sharedIMDb, global, err)
	}

	var rev int64
	if err := f.pool.QueryRow(ctx, `SELECT revision FROM library_collection_revisions WHERE collection_id = $1`, f.colID).Scan(&rev); err != nil {
		t.Fatalf("read initial rev: %v", err)
	}
	fixed := func(ids ...string) func(ManualItemLookup) ([]string, error) {
		return func(ManualItemLookup) ([]string, error) { return ids, nil }
	}
	wrongRev := rev + 99
	if _, err := f.repo.ReplaceManualItems(ctx, f.colID, &wrongRev, fixed(f.id("c"), f.id("a"))); !errors.Is(err, ErrLibraryCollectionRevisionMismatch) {
		t.Fatalf("stale rev err = %v", err)
	}
	if _, err := f.repo.ReplaceManualItems(ctx, f.smartID, nil, fixed(f.id("a"))); !errors.Is(err, ErrLibraryCollectionNotManual) {
		t.Fatalf("smart replace err = %v", err)
	}

	rep, err := f.repo.ReplaceManualItems(ctx, f.colID, &rev, fixed(f.id("c"), f.id("other"), f.id("a")))
	if err != nil || rep.ItemCount != 2 || rep.Matched != 2 || rep.Dropped != 1 || rep.Removed != 0 {
		t.Fatalf("replace result = %+v err=%v", rep, err)
	}
	items, err := f.repo.ListItems(ctx, f.colID)
	if err != nil || !slices.Equal([]string{items[0].MediaItemID, items[1].MediaItemID}, []string{f.id("c"), f.id("a")}) {
		t.Fatalf("items after replace = %+v err=%v", items, err)
	}

	patch, err := f.repo.PatchManualItems(ctx, f.colID, func(ManualItemLookup) ([]string, []string, error) {
		return []string{f.id("a"), f.id("b"), f.id("other")}, []string{f.id("c"), "nonexistent-id"}, nil
	})
	if err != nil || patch.ItemCount != 2 || patch.Added != 1 || patch.AlreadyPresent != 1 || patch.Removed != 1 || patch.Dropped != 1 {
		t.Fatalf("patch result = %+v err=%v", patch, err)
	}

	wildcard := int64(-1)
	// All requested items became ineligible after reference resolution.
	if _, err := f.repo.ReplaceManualItems(ctx, f.colID, &wildcard, fixed(f.id("other"))); !errors.Is(err, ErrLibraryCollectionItemNotFound) {
		t.Fatalf("nonempty replacement with no eligible items: %v", err)
	}
	cleared, err := f.repo.ReplaceManualItems(ctx, f.colID, &wildcard, fixed())
	if err != nil || cleared.ItemCount != 0 || cleared.Removed != 2 {
		t.Fatalf("clear result = %+v err=%v", cleared, err)
	}
}

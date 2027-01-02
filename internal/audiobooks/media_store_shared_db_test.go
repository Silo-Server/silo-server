package audiobooks

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/catalog"
)

// A book plays from each overlapping library that scanned it, so only one that
// does not have its file may list it under Issues.
func TestABSIssuesInOverlappingLibrariesDB(t *testing.T) {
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
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	book := fmt.Sprintf("abs-shared-%d", time.Now().UnixNano())
	var owner, sharing, without int
	for name, id := range map[string]*int{"-owner": &owner, "-sharing": &sharing, "-without": &without} {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (name, type, enabled) VALUES ($1, 'audiobooks', true) RETURNING id`, book+name).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	libraries := []int{owner, sharing, without}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM media_files WHERE content_id = $1`, book)
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1`, book)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = ANY($1)`, libraries)
	})
	exec(`INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'audiobook', $1, 'matched', '{}')`, book)
	exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) SELECT $1, unnest($2::int[])`, book, libraries)
	exec(`INSERT INTO media_files (media_folder_id, shared_library_ids, content_id, file_path, file_size, duration, chapters)
		VALUES ($1, ARRAY[$2::int], $3, '/' || $3 || '.m4b', 100, 60, '[{"source":"embedded","title":"One"}]')`, owner, sharing, book)

	store := &ABSMediaStore{Pool: pool, Items: catalog.NewItemRepository(pool)}
	for name, tc := range map[string]struct{ library, broken int }{"owner": {owner, 0}, "sharing": {sharing, 0}, "without": {without, 1}} {
		access := catalog.AccessFilter{AllowedLibraryIDs: []int{tc.library}}
		for _, library := range []int{tc.library, 0} {
			data, err := store.LibraryFilterData(ctx, int64(library), access)
			if err != nil || data.NumIssues != tc.broken {
				t.Errorf("%s (library %d): %d issues, %v, want %d", name, library, data.NumIssues, err, tc.broken)
			}
			for filter, want := range map[abs.Filter]int{
				{Kind: abs.FilterIssues}:                     tc.broken,
				{Kind: abs.FilterTracks, Value: "none"}:      tc.broken,
				{Kind: abs.FilterTracks, Value: "single"}:    1 - tc.broken,
				{Kind: abs.FilterMissing, Value: "chapters"}: tc.broken,
			} {
				if books, _, err := store.ListAudiobooks(ctx, int64(library), 10, 0, access, abs.ItemsQuery{Filter: filter}); err != nil || len(books) != want {
					t.Errorf("%s (library %d): filter %+v lists %d books, %v, want %d", name, library, filter, len(books), err, want)
				}
			}
		}
	}
}

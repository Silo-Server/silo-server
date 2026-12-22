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

	"github.com/Silo-Server/silo-server/internal/access"
)

func TestPatchCustomTagsBatchDB(t *testing.T) {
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

	prefix := fmt.Sprintf("tags-batch-%d", time.Now().UnixNano())
	m1, m2, book := prefix+"-m1", prefix+"-m2", prefix+"-book"
	var moviesLib, bookLib int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name) VALUES('movies',$1) RETURNING id`, prefix+"-m").Scan(&moviesLib); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name) VALUES('ebooks',$1) RETURNING id`, prefix+"-b").Scan(&bookLib); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM catalog_search_index_events WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_item_libraries WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id IN ($1,$2)`, moviesLib, bookLib)
	})

	for _, row := range []struct {
		id, kind string
		lib      int
		tags     []string
	}{
		{m1, "movie", moviesLib, []string{"existing", "drop-me"}},
		{m2, "series", moviesLib, []string{"keep"}},
		{book, "ebook", bookLib, []string{}},
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO media_items(content_id,type,title,genres,default_metadata_language,custom_tags) VALUES($1,$2,'Title','{}','en',$3)`, row.id, row.kind, row.tags); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, row.id, row.lib); err != nil {
			t.Fatal(err)
		}
	}

	repo := NewItemRepository(pool)

	// Book fails atomically with ErrCustomTagsUnsupported; m1 untouched.
	if _, _, err := repo.PatchCustomTagsBatch(ctx, []string{m1, book}, []string{"gore"}, nil); !errors.Is(err, ErrCustomTagsUnsupported) {
		t.Fatalf("book err = %v, want ErrCustomTagsUnsupported", err)
	}

	// Curated library scope denial fails atomically with ErrMetadataCurationScope.
	restrictedCtx := access.WithMetadataCurationAuthorizer(ctx, func(_ context.Context, libraryIDs []int) error {
		if slices.Contains(libraryIDs, moviesLib) {
			return access.ErrMetadataCurationScope
		}
		return nil
	})
	if _, _, err := repo.PatchCustomTagsBatch(restrictedCtx, []string{m1}, []string{"gore"}, nil); !errors.Is(err, access.ErrMetadataCurationScope) {
		t.Fatalf("curation scope err = %v, want ErrMetadataCurationScope", err)
	}

	// Valid delta updates both m1 and m2 atomically and enqueues search upserts.
	changed, unchanged, err := repo.PatchCustomTagsBatch(ctx, []string{m2, m1}, []string{"noir"}, []string{"drop-me"})
	if err != nil {
		t.Fatalf("PatchCustomTagsBatch: %v", err)
	}
	if len(changed) != 2 || unchanged != 0 {
		t.Fatalf("changed=%v unchanged=%d; want 2 changed, 0 unchanged", changed, unchanged)
	}
	var tags1, tags2 []string
	if err := pool.QueryRow(ctx, `SELECT custom_tags FROM media_items WHERE content_id = $1`, m1).Scan(&tags1); err != nil || !slices.Equal(tags1, []string{"existing", "noir"}) {
		t.Fatalf("m1 tags = %v, err=%v; want [existing noir]", tags1, err)
	}
	if err := pool.QueryRow(ctx, `SELECT custom_tags FROM media_items WHERE content_id = $1`, m2).Scan(&tags2); err != nil || !slices.Equal(tags2, []string{"keep", "noir"}) {
		t.Fatalf("m2 tags = %v, err=%v; want [keep noir]", tags2, err)
	}

	// Re-applying same delta is an idempotent no-op (0 updated, 2 unchanged).
	changed, unchanged, err = repo.PatchCustomTagsBatch(ctx, []string{m1, m2}, []string{"noir"}, []string{"drop-me"})
	if err != nil || len(changed) != 0 || unchanged != 2 {
		t.Fatalf("replay changed=%v unchanged=%d err=%v; want 0 changed, 2 unchanged", changed, unchanged, err)
	}

	// Exceeding MaxCustomTags (50) on any item fails atomically before any update.
	fill := make([]string, 0, 49)
	for i := range 49 {
		fill = append(fill, "tag-"+strconv.Itoa(i))
	}
	if _, _, err := repo.PatchCustomTagsBatch(ctx, []string{m1}, fill, nil); !errors.Is(err, ErrCustomTagsBoundExceeded) {
		t.Fatalf("over-50 err = %v, want ErrCustomTagsBoundExceeded", err)
	}
}

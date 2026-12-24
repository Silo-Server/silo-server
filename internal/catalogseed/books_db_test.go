package catalogseed

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// A bundle written by hand, or by a server that did export them, can hold
// books. They arrive without their editions, so the import leaves them out
// with everything that belongs to them.
func TestDropBooksLeavesNothingOfThem(t *testing.T) {
	bundle := &Bundle{
		Items:        []ItemRecord{{ContentID: "w", Type: "book"}, {ContentID: "e", Type: "ebook"}},
		People:       []PersonRecord{{ContentID: "w"}, {ContentID: "e"}},
		Embeddings:   []EmbeddingRecord{{MediaItemID: "w"}, {MediaItemID: "e"}},
		Files:        []FileRecord{{ContentID: "e"}},
		LibraryLinks: []LibraryLinkRecord{{ContentID: "w"}, {ContentID: "e"}},
	}
	dropBooks(bundle)
	if len(bundle.Items) != 1 || len(bundle.People) != 1 || len(bundle.Embeddings) != 1 || len(bundle.Files) != 1 || len(bundle.LibraryLinks) != 1 ||
		bundle.Items[0].ContentID != "e" || bundle.People[0].ContentID != "e" || bundle.Embeddings[0].MediaItemID != "e" || bundle.LibraryLinks[0].ContentID != "e" {
		t.Fatalf("bundle after dropping its books = %+v", bundle)
	}
}

// A bundle carries editions but not the links to their books. Exporting the
// books too would leave the receiving server with empty ones beside those it
// makes itself, so they stay out and the import links the editions.
func TestSeedLeavesBooksToTheReceiverDB(t *testing.T) {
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
	tag := fmt.Sprintf("seed-books-%d", time.Now().UnixNano())
	workID, editionID := tag+"-work", tag+"-edition"
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name) VALUES ('books', $1) RETURNING id`, tag).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, tag+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE name = $1`, tag)
	})
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'book', 'Book', 'matched'), ($2, 'audiobook', 'Book', '')`, workID, editionID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO book_editions (edition_content_id, work_content_id, link_source) VALUES ($1, $2, 'single')`, editionID, workID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, editionID, folderID); err != nil {
		t.Fatal(err)
	}

	bundle, err := NewService(pool, nil, nil).Export(ctx, ExportOptions{LibraryIDs: []int{folderID}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1`, editionID); err != nil {
		t.Fatal(err)
	}
	var linked []string
	importer := NewService(pool, nil, nil).WithBooks(func(_ context.Context, id string) (string, error) {
		linked = append(linked, id)
		return "", nil
	})
	result, err := importer.Import(ctx, bundle, ImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.ItemsCreated != 1 || result.LinksCreated != 1 || len(linked) != 1 || linked[0] != editionID {
		t.Fatalf("import created %d items and %d library links and linked %q, want only the edition", result.ItemsCreated, result.LinksCreated, linked)
	}
}

package catalog

import (
	"maps"
	"testing"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/bookid"
)

// A work id read from a book's files outranks a provider's: an answer, a reset
// and an Identify leave it alone, and only the files take it back.
func TestFileWorkIDOutranksProviderDB(t *testing.T) {
	pool := newTestPool(t)
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	id := "file-work-" + uuid.NewString()
	var folderID int
	if err := tx.QueryRow(ctx, `INSERT INTO media_folders (type, name) VALUES ('ebooks', $1) RETURNING id`, id).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'ebook', 'Book', 'pending')`, id)
	for _, path := range []string{"a.epub", "b.mobi"} {
		exec(`INSERT INTO media_files (content_id, media_folder_id, file_path, observed_root_path, canonical_root_path, file_size) VALUES ($1, $2, $3, $3, $3, 1)`,
			id, folderID, "/"+id+"/"+path)
	}
	fileNames := func(path string, workIDs map[string]string) {
		t.Helper()
		exec(`INSERT INTO book_info_files (media_folder_id, root_path, content_id, fingerprint, work_ids) VALUES ($1, $2, $3, 'f', $4)
			ON CONFLICT (media_folder_id, root_path) DO UPDATE SET work_ids = EXCLUDED.work_ids`, folderID, "/"+id+"/"+path, id, workIDs)
		if err := SyncFileWorkClaimsTx(ctx, tx, id); err != nil {
			t.Fatal(err)
		}
	}
	answer := func(source string, claims ...bookid.WorkClaim) {
		t.Helper()
		if err := ApplyWorkClaimsTx(ctx, tx, id, "ebook", []bookid.WorkClaims{{Source: source, Claims: claims}}); err != nil {
			t.Fatal(err)
		}
	}
	want := func(step string, want map[string]string) {
		t.Helper()
		var got map[string]string
		if err := tx.QueryRow(ctx, `SELECT COALESCE(jsonb_object_agg(provider || ' ' || source, provider_id), '{}') FROM media_item_work_ids WHERE content_id = $1`,
			id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(got, want) {
			t.Errorf("%s: claims = %v, want %v", step, got, want)
		}
	}
	openLibrary := func(value string) bookid.WorkClaim {
		return bookid.WorkClaim{Provider: bookid.KeyOpenLibraryWork, ProviderID: value, Evidence: bookid.EvidenceISBN}
	}
	hardcover := bookid.WorkClaim{Provider: bookid.KeyHardcover, ProviderID: "7", Evidence: bookid.EvidenceISBN}

	answer("plugin", openLibrary("OL1W"), hardcover)
	fileNames("a.epub", map[string]string{bookid.KeyOpenLibraryWork: "OL2W"})
	want("file over provider", map[string]string{"openlibrary_work file": "OL2W", "hardcover plugin": "7"})

	answer("plugin", openLibrary("OL1W"), hardcover)
	want("provider answers again", map[string]string{"openlibrary_work file": "OL2W", "hardcover plugin": "7"})
	answer("file", openLibrary("OL3W"))
	want("answer posing as a file", map[string]string{"openlibrary_work file": "OL2W", "hardcover plugin": "7"})
	fileNames("b.mobi", map[string]string{})
	want("another file without an id", map[string]string{"openlibrary_work file": "OL2W", "hardcover plugin": "7"})

	if err := DeleteWorkClaimsTx(ctx, tx, id); err != nil {
		t.Fatal(err)
	}
	want("match cleared", map[string]string{"openlibrary_work file": "OL2W"})

	fileNames("a.epub", map[string]string{})
	want("id gone from the file", map[string]string{})
}

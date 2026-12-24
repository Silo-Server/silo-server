package metadata

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// A merge brings the source's files to the surviving book, with what they say:
// the work id they name replaces the one a provider gave the survivor, and is
// still there after the next read of the survivor's files.
func TestMergeKeepsFileWorkIDDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	for name, merge := range map[string]func(source, target string) error{
		"canonicalize": func(source, target string) error {
			return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				return canonicalizeMediaItemReferencesTx(ctx, tx, source, target)
			})
		},
		"rebind": func(source, target string) error {
			return (&MetadataService{dbPool: pool}).rebindItemToExistingItem(ctx, source, target, true)
		},
	} {
		t.Run(name, func(t *testing.T) {
			suffix := uuid.NewString()
			source, target, path := "work-merge-source-"+suffix, "work-merge-target-"+suffix, "/work-merge/"+suffix+".epub"
			var folderID int
			if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name) VALUES ('ebooks', $1) RETURNING id`, suffix).Scan(&folderID); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id IN ($1, $2)`, source, target)
				_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folderID)
			})
			for _, stmt := range []struct {
				sql  string
				args []any
			}{
				{`INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'ebook', 'Source', 'pending'), ($2, 'ebook', 'Target', 'matched')`, []any{source, target}},
				{`INSERT INTO media_files (content_id, media_folder_id, file_path, observed_root_path, canonical_root_path, file_size) VALUES ($1, $2, $3, $3, $3, 1)`, []any{source, folderID, path}},
				{`INSERT INTO book_info_files (media_folder_id, root_path, content_id, fingerprint, work_ids) VALUES ($1, $2, $3, 'f', '{"openlibrary_work":"OL1W"}')`, []any{folderID, path, source}},
				{`INSERT INTO media_item_work_ids (content_id, provider, provider_id, evidence, source)
					VALUES ($1, 'hardcover', '1', 'isbn', 'plugin'), ($2, 'openlibrary_work', 'OL2W', 'isbn', 'plugin'), ($2, 'hardcover', '2', 'isbn', 'plugin')`, []any{source, target}},
			} {
				if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
					t.Fatal(err)
				}
			}
			sync := func(id string) {
				t.Helper()
				if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return catalog.SyncFileWorkClaimsTx(ctx, tx, id) }); err != nil {
					t.Fatal(err)
				}
			}
			want := func(step string) {
				t.Helper()
				var got string
				if err := pool.QueryRow(ctx, `SELECT string_agg(provider_id || ' ' || source, ', ' ORDER BY provider) FROM media_item_work_ids WHERE content_id = $1`, target).Scan(&got); err != nil {
					t.Fatal(err)
				}
				if want := "2 plugin, OL1W file"; got != want {
					t.Errorf("%s: claims = %q, want %q", step, got, want)
				}
			}
			sync(source)
			if err := merge(source, target); err != nil {
				t.Fatal(err)
			}
			want("merge")
			sync(target)
			want("next read of the files")
		})
	}
}

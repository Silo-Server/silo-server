package metadata

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

// A merge brings the source's files to the surviving book, so a work id those
// files name replaces the one a provider gave the survivor.
func TestMergeKeepsFileWorkIDDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	for name, merge := range map[string]func(source, target string) error{
		"canonicalize": func(source, target string) error {
			tx, err := pool.Begin(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if err := canonicalizeMediaItemReferencesTx(ctx, tx, source, target); err != nil {
				return err
			}
			return tx.Commit(ctx)
		},
		"rebind": func(source, target string) error {
			return (&MetadataService{dbPool: pool}).rebindItemToExistingItem(ctx, source, target, true)
		},
	} {
		t.Run(name, func(t *testing.T) {
			suffix := uuid.NewString()
			source, target := "work-merge-source-"+suffix, "work-merge-target-"+suffix
			if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'ebook', 'Source', 'pending'), ($2, 'ebook', 'Target', 'matched')`, source, target); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id IN ($1, $2)`, source, target)
			})
			if _, err := pool.Exec(ctx, `INSERT INTO media_item_work_ids (content_id, provider, provider_id, evidence, source)
				VALUES ($1, 'openlibrary_work', 'OL1W', 'file', 'file'), ($1, 'hardcover', '1', 'isbn', 'plugin'),
				       ($2, 'openlibrary_work', 'OL2W', 'isbn', 'plugin'), ($2, 'hardcover', '2', 'isbn', 'plugin')`, source, target); err != nil {
				t.Fatal(err)
			}
			if err := merge(source, target); err != nil {
				t.Fatal(err)
			}
			var got string
			if err := pool.QueryRow(ctx, `SELECT string_agg(provider_id || ' ' || source, ', ' ORDER BY provider) FROM media_item_work_ids WHERE content_id = $1`, target).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if want := "2 plugin, OL1W file"; got != want {
				t.Errorf("claims after the merge = %q, want %q", got, want)
			}
		})
	}
}

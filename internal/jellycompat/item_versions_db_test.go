package jellycompat

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// The Jellyfin API serves no audiobook's files, however its type is spelled in
// the database: the viewer filter matches the exact names only.
func TestItemVersionsRefuseExcludedTypesDB(t *testing.T) {
	pool := newCompatTestPool(t)
	ctx := t.Context()
	prefix := "item-versions-" + uuid.NewString()[:8] + "-"
	var library int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('mixed', $1, true) RETURNING id`, prefix).Scan(&library); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM media_files WHERE media_folder_id = $1`, library)
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id = $1`, library)
	})
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	content := &directContentService{detailSvc: catalog.NewDetailService(catalog.NewItemRepository(pool), catalog.NewEpisodeRepository(pool),
		catalog.NewSeasonRepository(pool), catalog.NewPersonRepository(pool), scanner.NewFileRepository(pool))}
	for itemType, refused := range map[string]bool{"movie": false, "audiobook": true, "Audiobook": true, "podcast ": true} {
		id := prefix + itemType
		exec(`INSERT INTO media_items (content_id, type, title, status) VALUES ($1, $2, $1, 'matched')`, id, itemType)
		exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, library)
		exec(`INSERT INTO media_files (content_id, media_folder_id, file_path, file_size) VALUES ($1, $2, '/' || $1, 1)`, id, library)
		versions, err := content.GetItemVersions(ctx, &Session{}, id)
		httpErr, isHTTP := errors.AsType[*HTTPError](err)
		if refused && (!isHTTP || httpErr.StatusCode != http.StatusNotFound) || !refused && (err != nil || len(versions) != 1) {
			t.Errorf("type %q: %d versions, err %v; want refused = %v", itemType, len(versions), err, refused)
		}
	}
}

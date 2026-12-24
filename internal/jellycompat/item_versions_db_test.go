package jellycompat

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// Seek previews and skip buttons read an item's versions without its detail.
// They must refuse what the detail refuses, including a library the viewer
// can't open and an audiobook type the viewer filter doesn't match by name, and
// open the same file by default.
func TestItemVersionsMatchTheDetailDB(t *testing.T) {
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
	// The larger file is added last, so the catalog's best-first order and the
	// Jellyfin order disagree. As parts, the second one holds the saved point.
	add := func(name, itemType, partKind string) (id string, files []int) {
		t.Helper()
		id = prefix + name
		if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status) VALUES ($1, $2, $1, 'matched')`, id, itemType); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, library); err != nil {
			t.Fatal(err)
		}
		for part := 1; part <= 2; part++ {
			var file int
			if err := pool.QueryRow(ctx, `INSERT INTO media_files (content_id, media_folder_id, file_path, file_size, duration,
				presentation_kind, presentation_group_key, presentation_part_index, presentation_part_total)
				VALUES ($1, $2, '/' || $1 || $3::int, $3::int, 120, $4, $1, CASE WHEN $4 = '' THEN 0 ELSE $3::int END, CASE WHEN $4 = '' THEN 0 ELSE 2 END)
				RETURNING id`, id, library, part, partKind).Scan(&file); err != nil {
				t.Fatal(err)
			}
			files = append(files, file)
		}
		return id, files
	}
	movie, movieFiles := add("movie", "movie", "")
	split, splitFiles := add("split", "movie", "multipart_movie")
	audiobook, _ := add("audiobook", "Audiobook", "")

	store := newJellycompatUserStore(t)
	if _, err := userstore.SavePlaybackReport(ctx, store, userstore.PlaybackReport{ProfileID: "profile-1", MediaItemID: split, Position: 155, Duration: 240,
		Hints: &userstore.VersionHints{FileID: splitFiles[1], FilePositionSeconds: new(35.0)}, Session: userstore.PlaybackSample{SessionID: "app"}}); err != nil {
		t.Fatal(err)
	}
	content := &directContentService{storeProvider: compatTestUserStoreProvider{store: store},
		detailSvc: catalog.NewDetailService(catalog.NewItemRepository(pool), catalog.NewEpisodeRepository(pool),
			catalog.NewSeasonRepository(pool), catalog.NewPersonRepository(pool), scanner.NewFileRepository(pool))}
	session := &Session{StreamAppUserID: 1, ProfileID: "profile-1"}

	for id, first := range map[string]int{movie: movieFiles[0], split: splitFiles[1]} {
		detail, err := content.GetItemDetail(ctx, session, id, nil)
		if err != nil || len(detail.Versions) != 2 || detail.Versions[0].FileID != first {
			t.Fatalf("%s: detail %+v, %v; want file %d first", id, detail, err, first)
		}
		versions, err := content.GetItemVersions(ctx, session, id)
		if err != nil || len(versions) != 2 || versions[0].FileID != first {
			t.Errorf("%s: versions %+v, %v; want file %d first", id, versions, err, first)
		}
	}
	refused := func(name, id string) {
		t.Helper()
		_, err := content.GetItemVersions(ctx, session, id)
		if httpErr, ok := errors.AsType[*HTTPError](err); !ok || httpErr.StatusCode != http.StatusNotFound {
			t.Errorf("%s: err %v, want 404", name, err)
		}
	}
	refused("audiobook", audiobook)
	content.accessFilter = func(context.Context, int, string) catalog.AccessFilter {
		return catalog.AccessFilter{AllowedLibraryIDs: []int{}}
	}
	refused("viewer without the library", movie)
}

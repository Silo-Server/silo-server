package jellycompat

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/downloads"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

// unprobedMovieFiles holds a probed 1080p file and a 2160p file whose first
// probe failed: a page shows it without details, and waiting for a probe
// repairs it.
type unprobedMovieFiles struct{ probed, unprobed *models.MediaFile }

func (f *unprobedMovieFiles) GetByContentID(context.Context, string) ([]*models.MediaFile, error) {
	return []*models.MediaFile{f.probed, f.unprobed}, nil
}

func (*unprobedMovieFiles) GetByEpisodeID(context.Context, string) ([]*models.MediaFile, error) {
	return nil, nil
}

func (f *unprobedMovieFiles) EnsureProbeForPage(_ context.Context, file *models.MediaFile) (*models.MediaFile, error) {
	if file.Resolution == "" {
		return file, errors.New("incomplete")
	}
	return file, nil
}

func (*unprobedMovieFiles) EnsureProbeOnly(_ context.Context, file *models.MediaFile) (*models.MediaFile, error) {
	if file.Resolution == "" {
		file.Resolution = "2160p"
	}
	return file, nil
}

func (f *unprobedMovieFiles) EnsureCopySafetyCached(ctx context.Context, file *models.MediaFile) (*models.MediaFile, error) {
	return f.EnsureProbeOnly(ctx, file)
}

// Reads that pick the file to send wait for its details, where an item page
// shows what is stored.
func TestReadsThatServeAFileWaitForItsDetailsDB(t *testing.T) {
	pool := newCompatTestPool(t)
	id := "file-details-" + uuid.NewString()
	if _, err := pool.Exec(t.Context(), `WITH library AS (INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id),
		item AS (INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'movie', $1, 'matched') RETURNING content_id)
		INSERT INTO media_item_libraries (content_id, media_folder_id) SELECT content_id, id FROM item, library`, id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, id)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE name = $1`, id)
	})
	newFiles := func() (*unprobedMovieFiles, *catalog.DetailService) {
		files := &unprobedMovieFiles{
			probed:   &models.MediaFile{ID: 1, ContentID: id, FilePath: "/movie-1080p.mkv", Resolution: "1080p"},
			unprobed: &models.MediaFile{ID: 2, ContentID: id, FilePath: "/movie.mkv"},
		}
		details := catalog.NewDetailService(catalog.NewItemRepository(pool), catalog.NewEpisodeRepository(pool),
			catalog.NewSeasonRepository(pool), catalog.NewPersonRepository(pool), files)
		details.SetProbeEnsurer(files)
		return files, details
	}

	files, details := newFiles()
	if _, err := details.GetItemDetail(t.Context(), id, catalog.AccessFilter{}); err != nil || files.unprobed.Resolution != "" {
		t.Fatalf("item page: err %v, resolution %q; want the stored row", err, files.unprobed.Resolution)
	}

	for name, send := range map[string]func(h *PlaybackHandler, itemID string){
		"download":      func(h *PlaybackHandler, itemID string) { serveDownload(h, http.MethodHead, itemID, nil) },
		"static stream": func(h *PlaybackHandler, itemID string) { serveStaticStream(h, itemID, "Static=true") },
		"PlaybackInfo":  func(h *PlaybackHandler, itemID string) { servePlaybackInfo(h, itemID, "{}") },
		"offline manifest": func(*PlaybackHandler, string) {
			manifests := downloads.NewManifestBuilder(details, nil, nil, nil)
			if _, err := manifests.Build(t.Context(), &downloads.Download{ContentID: id}, catalog.AccessFilter{}); err != nil {
				t.Errorf("offline manifest: %v", err)
			}
		},
	} {
		files, details = newFiles()
		handler, _, _ := newStaticDirectPlayHandler(t)
		handler.content, handler.deviceProfiles = &directContentService{detailSvc: details}, NewDeviceProfileStore(time.Hour, nil)
		handler.downloads = newTestDownloadService(true, true, files.probed, files.unprobed)
		send(handler, handler.codec.EncodeStringID(EncodedIDItem, id))
		if files.unprobed.Resolution != "2160p" {
			t.Errorf("%s did not wait for the file's details", name)
		}
	}

	_, details = newFiles()
	room, err := watchtogether.NewCatalogSelectionResolver(details).ResolveSelection(t.Context(), 1, "profile-1", watchtogether.SelectItemInput{ContentID: id})
	if err != nil || *room.FileID != 2 {
		t.Errorf("Watch Together selection = %+v, %v; want the 2160p file", room, err)
	}
}

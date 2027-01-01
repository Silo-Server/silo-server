package jellycompat

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/catalog"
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

func (*unprobedMovieFiles) EnsureCopySafetyCached(_ context.Context, file *models.MediaFile) (*models.MediaFile, error) {
	return file, nil
}

// A download and a Watch Together room send the version they read, so both wait
// for its details as playback does, where an item page shows what is stored.
func TestReadsThatServeAFileWaitForItsDetailsDB(t *testing.T) {
	pool := newCompatTestPool(t)
	id := "file-details-" + uuid.NewString()
	if _, err := pool.Exec(t.Context(), `INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'movie', $1, 'matched')`, id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, id)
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

	handler, _, _ := newStaticDirectPlayHandler(t)
	handler.content = &directContentService{detailSvc: details}
	handler.downloads = newTestDownloadService(true, true, files.probed, files.unprobed)
	serveDownload(handler, http.MethodHead, handler.codec.EncodeStringID(EncodedIDItem, id), nil)
	if files.unprobed.Resolution != "2160p" {
		t.Error("the download did not wait for the file's details")
	}

	_, details = newFiles()
	room, err := watchtogether.NewCatalogSelectionResolver(details).ResolveSelection(t.Context(), 1, "profile-1", watchtogether.SelectItemInput{ContentID: id})
	if err != nil || *room.FileID != 2 {
		t.Errorf("Watch Together selection = %+v, %v; want the 2160p file", room, err)
	}
}

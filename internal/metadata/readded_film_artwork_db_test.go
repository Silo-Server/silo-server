package metadata_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/metadata/nfo"
)

// filmProvider knows one film and has a backdrop for it.
type filmProvider struct{ id string }

func (p *filmProvider) Slug() string { return "tmdb" }
func (p *filmProvider) Name() string { return "The Movie Database" }
func (p *filmProvider) Search(_ context.Context, query metadata.SearchQuery) ([]metadata.SearchResult, error) {
	return []metadata.SearchResult{{Name: query.Title, Year: query.Year, ProviderIDs: map[string]string{"tmdb": p.id}, Provider: "tmdb"}}, nil
}

func (p *filmProvider) GetMetadata(context.Context, metadata.MetadataRequest) (*metadata.MetadataResult, error) {
	return &metadata.MetadataResult{HasMetadata: true, Title: "Readded Film", Year: 2020, ProviderIDs: map[string]string{"tmdb": p.id}}, nil
}

func (p *filmProvider) GetImages(context.Context, metadata.ImageRequest) ([]metadata.RemoteImage, error) {
	return []metadata.RemoteImage{{ProviderID: "tmdb", URL: "https://image.example/backdrop.jpg", Type: metadata.ImageBackdrop, Width: 1920, Height: 1080}}, nil
}

// A scan can match a film before it has saved which folders the film's files
// lie in, and such a match does not see the folder's artwork. When the library
// was removed and added again, the film's item is still there and matched, so
// the match has to leave a record for the check after the scan to put the
// local backdrop back.
func TestReaddedFilmKeepsLocalArtworkDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	provider := &filmProvider{id: fmt.Sprint(700_000_000 + time.Now().UnixNano()%100_000_000)}
	h := newSeriesRefreshHarness(t, dsn)
	h.service.SetLocalSidecarStore(metadata.NewLocalSidecarRepository(h.pool))
	h.service.SetAutoCacheImages(true)
	h.service.SetImageCacheJobEnqueuer(metadata.NewImageCacheJobRepository(h.pool))
	h.service.SetStaticProviders("en", nfo.NewProvider(), provider)

	root := t.TempDir()
	film := filepath.Join(root, "Readded Film (2020)")
	writeMovieFile(t, film, "Readded Film (2020).mkv")
	writeMovieFile(t, film, "fanart.jpg")
	contentID := "movie-tmdb-" + provider.id
	t.Cleanup(func() {
		_, _ = h.pool.Exec(context.Background(), `DELETE FROM metadata_image_cache_jobs WHERE series_id = $1`, contentID)
		_, _ = h.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, contentID)
	})

	for _, tc := range []struct {
		when  string
		early bool
	}{
		{"library added", false},
		{"library added again", true},
	} {
		folder, err := h.folders.Create(ctx, catalog.CreateFolderInput{Name: "Readded " + provider.id, Type: "movies", Paths: []string{root}})
		if err != nil {
			t.Fatal(err)
		}
		removeLibrary := func() {
			if _, err := h.pool.Exec(context.WithoutCancel(ctx), `DELETE FROM media_folders WHERE id = $1`, folder.ID); err != nil {
				t.Error(err)
			}
		}
		if _, err := h.scan.ScanFolder(ctx, folder); err != nil {
			t.Fatal(err)
		}
		if tc.early {
			if _, err := h.pool.Exec(ctx, `DELETE FROM observed_media_locations WHERE media_folder_id = $1`, folder.ID); err != nil {
				t.Fatal(err)
			}
		}
		if matched, err := h.worker.ProcessAllByFolderAndPathPrefix(ctx, folder.ID, root, time.Now()); err != nil || matched != 1 {
			t.Fatalf("%s: matched %d files, %v; want 1", tc.when, matched, err)
		}
		// This scan saves the folder. Then comes the check after a scan.
		result, err := h.scan.ScanFolder(ctx, folder)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.service.CheckLocalSidecars(ctx, folder.ID, root, result.Sidecars); err != nil {
			t.Fatal(err)
		}
		var backdrop string
		if err := h.pool.QueryRow(ctx, `SELECT backdrop_source_path FROM media_items WHERE content_id = $1`, contentID).Scan(&backdrop); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(backdrop, "file://") {
			t.Errorf("%s: backdrop comes from %q, want the film's own fanart.jpg", tc.when, backdrop)
		}
		removeLibrary()
	}
}

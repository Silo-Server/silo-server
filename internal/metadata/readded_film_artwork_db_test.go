package metadata_test

import (
	"cmp"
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
	"github.com/Silo-Server/silo-server/internal/models"
)

// filmProvider finds one film, knows every ID and has a backdrop.
type filmProvider struct{ id string }

func (p *filmProvider) Slug() string { return "tmdb" }
func (p *filmProvider) Name() string { return "The Movie Database" }
func (p *filmProvider) Search(_ context.Context, query metadata.SearchQuery) ([]metadata.SearchResult, error) {
	return []metadata.SearchResult{{Name: query.Title, Year: query.Year, ProviderIDs: map[string]string{"tmdb": p.id}, Provider: "tmdb"}}, nil
}

func (p *filmProvider) GetMetadata(_ context.Context, req metadata.MetadataRequest) (*metadata.MetadataResult, error) {
	return &metadata.MetadataResult{HasMetadata: true, Title: "Readded Film", Year: 2020, ProviderIDs: map[string]string{"tmdb": cmp.Or(req.ProviderIDs["tmdb"], p.id)}}, nil
}

func (p *filmProvider) GetImages(context.Context, metadata.ImageRequest) ([]metadata.RemoteImage, error) {
	return []metadata.RemoteImage{{ProviderID: "tmdb", URL: "https://image.example/backdrop.jpg", Type: metadata.ImageBackdrop, Width: 1920, Height: 1080}}, nil
}

// A scan can match a film before it has saved which folders the film's files
// lie in, and such a match does not see the folder's NFO and artwork. When the
// library was removed and added again, the film's item is still there and
// matched, so the match has to leave a record for the check after the scan to
// put the local backdrop back and apply the NFO. That check must not change what
// film the item is, nor text that another library or an admin may have chosen.
// It takes about two seconds: each step runs a real match and check on PostgreSQL.
func TestReaddedFilmKeepsLocalArtworkDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	number := 700_000_000 + time.Now().UnixNano()%100_000_000
	provider := &filmProvider{id: fmt.Sprint(number)}
	h := newSeriesRefreshHarness(t, dsn)
	h.service.SetLocalSidecarStore(metadata.NewLocalSidecarRepository(h.pool))
	h.service.SetAutoCacheImages(true)
	h.service.SetImageCacheJobEnqueuer(metadata.NewImageCacheJobRepository(h.pool))
	h.service.SetStaticProviders("en", nfo.NewProvider(), provider)

	root := t.TempDir()
	film := filepath.Join(root, "Readded Film (2020)")
	writeMovieFile(t, film, "Readded Film (2020).mkv")
	writeMovieFile(t, film, "fanart.jpg")
	contentID, otherID := "movie-tmdb-"+provider.id, fmt.Sprintf("movie-tmdb-%d", number+1)
	t.Cleanup(func() {
		_, _ = h.pool.Exec(context.Background(), `DELETE FROM metadata_image_cache_jobs WHERE series_id = ANY($1)`, []string{contentID, otherID})
		_, _ = h.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{contentID, otherID})
	})
	other, err := h.folders.Create(ctx, catalog.CreateFolderInput{Name: "Other " + provider.id, Type: "movies", Paths: []string{t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = h.pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, other.ID)
	})
	const remote, local = "https://image.example/backdrop.jpg", "file://"
	assertBackdrop := func(when, want string) (title string) {
		t.Helper()
		var source string
		if err := h.pool.QueryRow(ctx, `SELECT backdrop_source_path, title FROM media_items WHERE content_id = $1`, contentID).Scan(&source, &title); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if !strings.HasPrefix(source, want) {
			t.Errorf("%s: backdrop comes from %q, want %s", when, source, want)
		}
		return title
	}

	assertFilm := func(when string, folder *models.MediaFolder, want string) {
		t.Helper()
		var linked string
		if err := h.pool.QueryRow(ctx, `SELECT content_id FROM media_files WHERE media_folder_id = $1`, folder.ID).Scan(&linked); err != nil || linked != want {
			t.Errorf("%s: file linked to %q, %v; want %s", when, linked, err, want)
		}
	}
	writeNFO := func(text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(film, "movie.nfo"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	removeLibrary := func(folder *models.MediaFolder) {
		if _, err := h.pool.Exec(context.WithoutCancel(ctx), `DELETE FROM media_folders WHERE id = $1`, folder.ID); err != nil {
			t.Error(err)
		}
	}
	// addAndMatch adds the library and matches its film, if early before the
	// scan has saved the film's folder.
	addAndMatch := func(when string, early bool) *models.MediaFolder {
		t.Helper()
		folder, err := h.folders.Create(ctx, catalog.CreateFolderInput{Name: "Readded " + provider.id, Type: "movies", Paths: []string{root}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { removeLibrary(folder) })
		if _, err := h.scan.ScanFolder(ctx, folder); err != nil {
			t.Fatal(err)
		}
		if early {
			if _, err := h.pool.Exec(ctx, `DELETE FROM observed_media_locations WHERE media_folder_id = $1`, folder.ID); err != nil {
				t.Fatal(err)
			}
		}
		if matched, err := h.worker.ProcessAllByFolderAndPathPrefix(ctx, folder.ID, root, time.Now()); err != nil || matched != 1 {
			t.Fatalf("%s: matched %d files, %v; want 1", when, matched, err)
		}
		return folder
	}
	// scanAndCheck scans, which saves the film's folder, and runs the check that
	// follows a scan.
	scanAndCheck := func(folder *models.MediaFolder) {
		t.Helper()
		result, err := h.scan.ScanFolder(ctx, folder)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.service.CheckLocalSidecars(ctx, folder.ID, root, result.Sidecars); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		when string
		nfo  string
		// setup runs with the content ID and the other library's ID.
		setup string
		early bool
		// The backdrop after the match and after the check, and the title then.
		matched, checked, title string
	}{
		{when: "library added", matched: local, checked: local, title: "Readded Film"},
		{when: "added again", early: true, matched: remote, checked: local, title: "Readded Film"},
		{
			when: "added again with the NFO of another film", early: true,
			nfo:     fmt.Sprintf("<movie><title>Other Film</title><tmdbid>%d</tmdbid></movie>", number+1),
			matched: remote, checked: remote, title: "Readded Film",
		},
		{
			when: "added again with an NFO", early: true,
			nfo:     "<movie><title>Title of the NFO</title></movie>",
			matched: remote, checked: local, title: "Title of the NFO",
		},
		{
			when:    "added again and matched after its folder was saved",
			nfo:     "<movie><title>Title of the NFO</title><tagline>Edited meanwhile</tagline></movie>",
			setup:   `UPDATE media_items SET title = 'Older Title' WHERE content_id = $1 AND $2::int > 0`,
			matched: local, checked: local, title: "Title of the NFO",
		},
		{
			when: "added again while another library has the film", early: true,
			nfo:     "<movie><title>Title Here</title></movie>",
			setup:   `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`,
			matched: remote, checked: local, title: "Title of the NFO",
		},
		{
			when: "added again after an admin identified the film", early: true,
			setup: `WITH gone AS (DELETE FROM media_item_libraries WHERE content_id = $1 AND media_folder_id = $2)
				UPDATE media_items SET identity_chosen_at = NOW() WHERE content_id = $1`,
			matched: remote, checked: local, title: "Title of the NFO",
		},
	} {
		if tc.setup != "" {
			if _, err := h.pool.Exec(ctx, tc.setup, contentID, other.ID); err != nil {
				t.Fatalf("%s: %v", tc.when, err)
			}
		}
		if tc.nfo != "" {
			writeNFO(tc.nfo)
		}
		folder := addAndMatch(tc.when, tc.early)
		assertBackdrop(tc.when+", matched", tc.matched)
		scanAndCheck(folder)
		if title := assertBackdrop(tc.when+", checked", tc.checked); title != tc.title {
			t.Errorf("%s: title is %q, want %q", tc.when, title, tc.title)
		}
		assertFilm(tc.when, folder, contentID)
		removeLibrary(folder)
	}

	// Once a check has run, an ID somebody corrects in the NFO counts again.
	if _, err := h.pool.Exec(ctx, `UPDATE media_items SET identity_chosen_at = NULL WHERE content_id = $1`, contentID); err != nil {
		t.Fatal(err)
	}
	writeNFO(fmt.Sprintf("<movie><title>Readded Film</title><tmdbid>%d</tmdbid></movie>", number))
	folder := addAndMatch("added again with its NFO", false)
	scanAndCheck(folder)
	writeNFO(fmt.Sprintf("<movie><title>Other Film</title><tmdbid>%d</tmdbid></movie>", number+1))
	scanAndCheck(folder)
	assertFilm("NFO corrected", folder, otherID)
}

package metadata_test

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/metadata/nfo"
	"github.com/Silo-Server/silo-server/internal/models"
)

// versionProvider finds one movie, with keywords and a backdrop, once it is up,
// and knows every ID.
type versionProvider struct {
	id       string
	up       bool
	noImages bool
}

func (p *versionProvider) Slug() string { return "tmdb" }
func (p *versionProvider) Name() string { return "The Movie Database" }
func (p *versionProvider) Search(context.Context, metadata.SearchQuery) ([]metadata.SearchResult, error) {
	if !p.up {
		return nil, nil
	}
	return []metadata.SearchResult{{Name: "Two Versions", Year: 2001, ProviderIDs: map[string]string{"tmdb": p.id}, Provider: "tmdb"}}, nil
}

func (p *versionProvider) GetMetadata(_ context.Context, req metadata.MetadataRequest) (*metadata.MetadataResult, error) {
	if !p.up {
		return &metadata.MetadataResult{}, nil
	}
	return &metadata.MetadataResult{
		HasMetadata: true, Title: "Two Versions", Year: 2001, Keywords: []string{"provider"},
		ProviderIDs: map[string]string{"tmdb": cmp.Or(req.ProviderIDs["tmdb"], p.id)},
	}, nil
}

func (p *versionProvider) GetImages(context.Context, metadata.ImageRequest) ([]metadata.RemoteImage, error) {
	if p.noImages {
		return nil, nil
	}
	return []metadata.RemoteImage{{ProviderID: "tmdb", URL: "https://image.example/backdrop.jpg", Type: metadata.ImageBackdrop, Width: 3840, Height: 2160, Rating: 9}}, nil
}

// movieVersions is a library with one movie. It drives a scan's steps one at a
// time: scan, match, retry, check.
type movieVersions struct {
	*seriesRefreshHarness
	provider           *versionProvider
	folder             *models.MediaFolder
	contentID, otherID string
}

func newMovieVersions(t *testing.T) *movieVersions {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	number := 800_000_000 + time.Now().UnixNano()%50_000_000*2
	provider := &versionProvider{id: fmt.Sprint(number), up: true}
	h := newSeriesRefreshHarness(t, dsn)
	h.service.SetLocalSidecarStore(metadata.NewLocalSidecarRepository(h.pool))
	h.service.SetAutoCacheImages(true)
	h.service.SetImageCacheJobEnqueuer(metadata.NewImageCacheJobRepository(h.pool))
	h.service.SetStaticProviders("en", nfo.NewProvider(), provider)
	m := &movieVersions{
		seriesRefreshHarness: h, provider: provider,
		contentID: "movie-tmdb-" + provider.id, otherID: fmt.Sprintf("movie-tmdb-%d", number+1),
	}
	m.folder = m.library(t, t.TempDir())
	t.Cleanup(func() {
		ids := []string{m.contentID, m.otherID}
		_, _ = h.pool.Exec(context.Background(), `DELETE FROM metadata_image_cache_jobs WHERE series_id = ANY($1)`, ids)
		_, _ = h.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, ids)
	})
	return m
}

func (m *movieVersions) library(t *testing.T, root string) *models.MediaFolder {
	t.Helper()
	folder, err := m.folders.Create(t.Context(), catalog.CreateFolderInput{Name: "Versions " + time.Now().String(), Type: "movies", Paths: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = m.pool.Exec(ctx, `DELETE FROM media_items WHERE status <> 'matched' AND content_id IN (SELECT content_id FROM media_files WHERE media_folder_id = $1)`, folder.ID)
		_, _ = m.pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, folder.ID)
	})
	return folder
}

// path is a file of a version that has a folder of its own.
func (m *movieVersions) path(version, suffix string) string {
	return filepath.Join(m.folder.Paths[0], version, "Two Versions (2001)", "Two Versions (2001)"+suffix)
}

// tagged is a file in the one folder that names the movie by its ID. Videos in
// there join the movie without a match.
func (m *movieVersions) tagged(suffix string) string {
	return filepath.Join(m.folder.Paths[0], "Two Versions (2001) {tmdb-"+m.provider.id+"}", "Two Versions (2001) - "+suffix)
}

func (m *movieVersions) write(t *testing.T, path, text string) {
	t.Helper()
	writeMovieFile(t, filepath.Dir(path), filepath.Base(path))
	if text != "" {
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func (m *movieVersions) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := m.pool.Exec(t.Context(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// match runs the queue for the files under a folder of the library.
func (m *movieVersions) match(t *testing.T, folder string) {
	t.Helper()
	if _, err := m.worker.ProcessAllByFolderAndPathPrefix(t.Context(), m.folder.ID, filepath.Join(m.folder.Paths[0], folder), time.Now()); err != nil {
		t.Fatal(err)
	}
}

// scan scans, runs match, or the queue for all files without one, and then the
// check that ends a scan.
func (m *movieVersions) scan(t *testing.T, match func()) {
	t.Helper()
	result, err := m.seriesRefreshHarness.scan.ScanFolder(t.Context(), m.folder)
	if err != nil {
		t.Fatal(err)
	}
	if match == nil {
		match = func() { m.match(t, "") }
	}
	match()
	if _, err := m.service.CheckLocalSidecars(t.Context(), m.folder.ID, m.folder.Paths[0], result.Sidecars); err != nil {
		t.Fatal(err)
	}
}

// expect compares the movie, which all of the library's files must belong to.
func (m *movieVersions) expect(t *testing.T, when, title, keywords, backdrop string) {
	t.Helper()
	m.expectFilesOn(t, when, m.contentID)
	var gotTitle, gotBackdrop string
	var gotKeywords []string
	if err := m.pool.QueryRow(t.Context(), `SELECT title, keywords, backdrop_source_path FROM media_items WHERE content_id = $1`,
		m.contentID).Scan(&gotTitle, &gotKeywords, &gotBackdrop); err != nil {
		t.Fatalf("%s: %v", when, err)
	}
	slices.Sort(gotKeywords)
	if got := strings.Join(gotKeywords, " "); gotTitle != title || got != keywords || !strings.Contains(gotBackdrop, backdrop) {
		t.Errorf("%s: %q with keywords %q and backdrop %q; want %q, %q and %q", when, gotTitle, got, gotBackdrop, title, keywords, backdrop)
	}
}

func (m *movieVersions) expectFilesOn(t *testing.T, when, contentID string) {
	t.Helper()
	var strays int
	if err := m.pool.QueryRow(t.Context(), `SELECT COUNT(*) FROM media_files WHERE media_folder_id = $1 AND content_id IS DISTINCT FROM $2`,
		m.folder.ID, contentID).Scan(&strays); err != nil || strays != 0 {
		t.Errorf("%s: %d files are not on %s, %v", when, strays, contentID, err)
	}
}

func nfoOf(version string) string {
	return "<movie><title>NFO of " + version + "</title><tag>local " + version + "</tag></movie>"
}

const remoteBackdrop = "https://image.example/"

// Each version of a movie is matched with its own files alone, but an NFO or
// artwork beside any of them describes the movie. Which version a scan, a retry
// or another server matches first must not decide for good what the movie shows.
// It takes about ten seconds: each step runs a real scan and match.
func TestMovieUsesLocalFilesOfEveryVersionDB(t *testing.T) {
	for _, described := range []string{"B", "AB"} {
		for _, order := range [][]string{{"A", "B"}, {"B", "A"}} {
			for _, retried := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s described, %s first, retried %t", described, order[0], retried), func(t *testing.T) {
					m := newMovieVersions(t)
					m.write(t, m.path("A", ".mkv"), "")
					m.write(t, m.path("B", ".mkv"), "")
					if retried {
						m.provider.up = false
						m.scan(t, nil)
						m.provider.up = true
					}
					for _, version := range strings.Split(described, "") {
						m.write(t, m.path(version, ".nfo"), nfoOf(version))
						m.write(t, m.path(version, "-fanart.jpg"), "")
					}
					m.scan(t, func() {
						if retried {
							// As for files in a folder of several titles, which the
							// queue leaves to the retry.
							m.exec(t, `DELETE FROM movie_match_queue WHERE media_folder_id = $1`, m.folder.ID)
							m.exec(t, `UPDATE media_items SET status = 'ambiguous' WHERE content_id IN (SELECT content_id FROM media_files WHERE media_folder_id = $1)`, m.folder.ID)
						}
						for _, version := range order {
							if !retried {
								m.match(t, version)
							} else if _, _, err := m.worker.RetryUnmatchedItemsByFolderAndPathPrefix(t.Context(), m.folder.ID, filepath.Join(m.folder.Paths[0], version)); err != nil {
								t.Fatal(err)
							}
						}
					})
					want := described[:1] // The version stored first decides.
					m.expect(t, "after the scan", "NFO of "+want, "local "+want, "/"+want+"/")
				})
			}
		}
	}

	t.Run("an NFO saved before its version", func(t *testing.T) {
		m := newMovieVersions(t)
		m.write(t, m.tagged("1080p.mkv"), "")
		m.write(t, m.tagged("2160p.nfo"), nfoOf("2160p"))
		m.scan(t, nil)
		m.expect(t, "without the version", "Two Versions", "provider", remoteBackdrop)
		m.write(t, m.tagged("2160p.mkv"), "")
		m.scan(t, nil)
		m.expect(t, "with the version", "NFO of 2160p", "local 2160p", remoteBackdrop)
	})

	t.Run("no local files", func(t *testing.T) {
		m := newMovieVersions(t)
		m.provider.noImages = true
		m.write(t, m.path("A", ".mkv"), "")
		m.scan(t, nil)
		m.expect(t, "without an image", "Two Versions", "provider", "")
		m.provider.noImages = false
		m.write(t, m.path("B", ".mkv"), "")
		m.scan(t, nil)
		m.expect(t, "with another version", "Two Versions", "provider", remoteBackdrop)
	})

	t.Run("one version matched again", func(t *testing.T) {
		m := newMovieVersions(t)
		m.write(t, m.path("A", ".mkv"), "")
		m.write(t, m.path("B", ".mkv"), "")
		m.write(t, m.path("B", ".nfo"), nfoOf("B"))
		m.write(t, m.path("B", "-fanart.jpg"), "")
		m.scan(t, nil)
		const rerun = `INSERT INTO movie_match_queue (media_file_id, media_folder_id, rerun_requested)
			SELECT id, media_folder_id, true FROM media_files WHERE file_path = $1`
		m.exec(t, rerun, m.path("A", ".mkv"))
		m.scan(t, nil)
		m.expect(t, "after the rerun", "NFO of B", "local B", "/B/")

		// An ID somebody corrects after a rerun still counts.
		m.exec(t, rerun, m.path("A", ".mkv"))
		m.scan(t, func() {
			m.match(t, "")
			m.write(t, m.path("B", ".nfo"), fmt.Sprintf("<movie><title>Other</title><tmdbid>%s</tmdbid></movie>", strings.TrimPrefix(m.otherID, "movie-tmdb-")))
		})
		m.expectFilesOn(t, "after the correction", m.otherID)
	})

	t.Run("Identify before the check", func(t *testing.T) {
		m := newMovieVersions(t)
		m.write(t, m.path("A", ".mkv"), "")
		m.write(t, m.path("A", ".nfo"), nfoOf("A"))
		m.scan(t, nil)
		m.write(t, m.path("B", ".mkv"), "")
		m.scan(t, func() {
			m.match(t, "")
			if _, err := m.service.Process(t.Context(), metadata.ProcessRequest{
				ContentID: m.contentID, ProviderIDs: map[string]string{"tmdb": m.provider.id}, FolderID: fmt.Sprint(m.folder.ID), Mode: metadata.ModeIdentify,
			}); err != nil {
				t.Fatal(err)
			}
			m.exec(t, `UPDATE media_items SET title = 'Chosen' WHERE content_id = $1`, m.contentID)
		})
		m.expect(t, "with another version", "Chosen", "provider", remoteBackdrop)
	})

	// Another library's files supplied the newer title, so nothing applies again.
	t.Run("another library has the movie", func(t *testing.T) {
		m := newMovieVersions(t)
		m.write(t, m.path("B", ".mkv"), "")
		m.write(t, m.path("B", ".nfo"), nfoOf("B"))
		m.write(t, m.path("B", "-fanart.jpg"), "")
		m.scan(t, nil)
		m.exec(t, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, m.contentID, m.library(t, t.TempDir()).ID)
		m.exec(t, `UPDATE media_items SET title = 'Newer' WHERE content_id = $1`, m.contentID)
		m.write(t, m.path("A", ".mkv"), "")
		m.scan(t, nil)
		m.expect(t, "with another version", "Newer", "local B", "/B/")
	})

	// A library in another language keeps its text to itself.
	t.Run("a version in another language", func(t *testing.T) {
		m := newMovieVersions(t)
		m.write(t, m.path("A", ".mkv"), "")
		m.scan(t, nil)
		m.folder = m.library(t, t.TempDir())
		m.exec(t, `UPDATE media_folders SET metadata_language = 'fr' WHERE id = $1`, m.folder.ID)
		m.service.SetStaticProviders("fr", nfo.NewProvider(), m.provider)
		m.write(t, m.tagged("1080p.mkv"), "")
		m.write(t, m.tagged("2160p.nfo"), nfoOf("2160p"))
		m.scan(t, nil)
		m.write(t, m.tagged("2160p.mkv"), "")
		m.scan(t, nil)
		m.expect(t, "with the version", "Two Versions", "provider", remoteBackdrop)
	})
}

// A movie somebody watched outlives its library. When the library is added
// again the movie is matched already, so its local files, changed meanwhile,
// have to be applied without a match that does so. Text another library or an
// admin chose since stays.
func TestReaddedMovieTakesItsLocalFilesDB(t *testing.T) {
	for _, tc := range []struct {
		name   string
		tagged bool
		setup  string // runs with the content ID and another library's ID
		// before runs with the content ID between the match and the check.
		before string
		title  string
	}{
		{name: "found by its title", title: "NFO of A"},
		{name: "found by its folder's ID", tagged: true, title: "NFO of A"},
		{name: "another library has the movie", setup: `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, title: "Two Versions"},
		{name: "an admin identifies the movie before the check", before: `UPDATE media_items SET identity_chosen_at = NOW(), title = 'Chosen' WHERE content_id = $1`, title: "Chosen"},
		{name: "an admin identified the movie", setup: `UPDATE media_items SET identity_chosen_at = NOW() WHERE content_id = $1 AND $2::int > 0`, title: "Two Versions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMovieVersions(t)
			file := func(suffix string) string { return m.path("A", suffix) }
			if tc.tagged {
				file = func(suffix string) string { return m.tagged("A" + suffix) }
			}
			m.write(t, file(".mkv"), "")
			m.scan(t, nil)
			if tc.setup != "" {
				m.exec(t, tc.setup, m.contentID, m.library(t, t.TempDir()).ID)
			}
			m.exec(t, `DELETE FROM media_folders WHERE id = $1`, m.folder.ID)
			m.write(t, file(".nfo"), nfoOf("A"))
			m.write(t, file("-fanart.jpg"), "")
			m.folder = m.library(t, m.folder.Paths[0])
			m.scan(t, func() {
				m.match(t, "")
				if tc.before != "" {
					m.exec(t, tc.before, m.contentID)
				}
			})
			keywords := "local A"
			if tc.title != "NFO of A" {
				keywords = "provider"
			}
			m.expect(t, "added again", tc.title, keywords, "-fanart.jpg")
		})
	}
}

// An NFO that names another film comes into view because its video joined a
// film by the folder's tag. Nobody corrected the film, so none of its versions
// and their watch history may move, not even when another file in the folder
// changes later. An ID somebody writes into that NFO afterwards still counts.
func TestNewVersionKeepsItsFilmDB(t *testing.T) {
	for _, before := range []bool{true, false} {
		t.Run(fmt.Sprintf("NFO there before its video %t", before), func(t *testing.T) {
			m := newMovieVersions(t)
			other := fmt.Sprintf("<movie><title>Other</title><tmdbid>%s</tmdbid></movie>", strings.TrimPrefix(m.otherID, "movie-tmdb-"))
			m.write(t, m.tagged("1080p.mkv"), "")
			if before {
				m.write(t, m.tagged("2160p.nfo"), other)
			}
			m.scan(t, nil)
			m.write(t, m.tagged("2160p.mkv"), "")
			m.write(t, m.tagged("2160p.nfo"), other)
			m.scan(t, nil)
			m.expectFilesOn(t, "with the version", m.contentID)
			m.write(t, filepath.Join(filepath.Dir(m.tagged("")), "poster.jpg"), "")
			m.scan(t, nil)
			m.expectFilesOn(t, "after a poster was added", m.contentID)
			m.write(t, m.tagged("2160p.nfo"), "<movie><title>Other</title></movie>")
			m.scan(t, nil)
			m.write(t, m.tagged("2160p.nfo"), other)
			m.scan(t, nil)
			m.expectFilesOn(t, "after somebody wrote the ID", m.otherID)
		})
	}
}

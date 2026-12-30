package metadata_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/metadata/nfo"
	"github.com/Silo-Server/silo-server/internal/models"
)

// versionProvider knows one movie, with keywords and a backdrop, once it is up.
type versionProvider struct {
	id       string
	up       bool
	noImages bool
}

func (p *versionProvider) Slug() string { return "tmdb" }
func (p *versionProvider) Name() string { return "The Movie Database" }
func (p *versionProvider) Search(_ context.Context, query metadata.SearchQuery) ([]metadata.SearchResult, error) {
	if !p.up {
		return nil, nil
	}
	return []metadata.SearchResult{{Name: "Two Versions", Year: 2001, ProviderIDs: map[string]string{"tmdb": p.id}, Provider: "tmdb"}}, nil
}

func (p *versionProvider) GetMetadata(_ context.Context, req metadata.MetadataRequest) (*metadata.MetadataResult, error) {
	if !p.up || req.ProviderIDs["tmdb"] == "" {
		return &metadata.MetadataResult{}, nil
	}
	return &metadata.MetadataResult{
		HasMetadata: true, Title: "Two Versions", Year: 2001, Keywords: []string{"provider"},
		ProviderIDs: map[string]string{"tmdb": p.id},
	}, nil
}

func (p *versionProvider) GetImages(context.Context, metadata.ImageRequest) ([]metadata.RemoteImage, error) {
	if p.noImages {
		return nil, nil
	}
	return []metadata.RemoteImage{{ProviderID: "tmdb", URL: "https://image.example/backdrop.jpg", Type: metadata.ImageBackdrop, Width: 3840, Height: 2160, Rating: 9}}, nil
}

// movieVersions is a library with one movie, whose versions lie in folders of
// their own. It drives a scan's steps one at a time: scan, match, retry, check.
type movieVersions struct {
	*seriesRefreshHarness
	provider  *versionProvider
	folder    *models.MediaFolder
	contentID string
}

func newMovieVersions(t *testing.T, dsn string) *movieVersions {
	t.Helper()
	provider := &versionProvider{id: fmt.Sprint(800_000_000 + time.Now().UnixNano()%100_000_000), up: true}
	h := newSeriesRefreshHarness(t, dsn)
	h.service.SetLocalSidecarStore(metadata.NewLocalSidecarRepository(h.pool))
	h.service.SetAutoCacheImages(true)
	h.service.SetImageCacheJobEnqueuer(metadata.NewImageCacheJobRepository(h.pool))
	h.service.SetStaticProviders("en", nfo.NewProvider(), provider)
	folder, err := h.folders.Create(t.Context(), catalog.CreateFolderInput{Name: "Versions " + provider.id, Type: "movies", Paths: []string{t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	m := &movieVersions{seriesRefreshHarness: h, provider: provider, folder: folder, contentID: "movie-tmdb-" + provider.id}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = h.pool.Exec(ctx, `DELETE FROM metadata_image_cache_jobs WHERE series_id = $1`, m.contentID)
		_, _ = h.pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1
			OR content_id IN (SELECT content_id FROM media_files WHERE media_folder_id = $2)`, m.contentID, folder.ID)
		_, _ = h.pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, folder.ID)
	})
	return m
}

func (m *movieVersions) versionDir(version string) string {
	return filepath.Join(m.folder.Paths[0], version)
}

// path is a file of a version, in the folder that version has.
func (m *movieVersions) path(version, suffix string) string {
	return filepath.Join(m.versionDir(version), "Two Versions (2001)", "Two Versions (2001)"+suffix)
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

// scanThen scans, runs match and then the check that ends a scan.
func (m *movieVersions) scanThen(t *testing.T, match func()) {
	t.Helper()
	result, err := m.scan.ScanFolder(t.Context(), m.folder)
	if err != nil {
		t.Fatal(err)
	}
	match()
	if _, err := m.service.CheckLocalSidecars(t.Context(), m.folder.ID, m.folder.Paths[0], result.Sidecars); err != nil {
		t.Fatal(err)
	}
}

// match runs the queue for the files under dir.
func (m *movieVersions) match(t *testing.T, dir string) {
	t.Helper()
	if _, err := m.worker.ProcessAllByFolderAndPathPrefix(t.Context(), m.folder.ID, dir, time.Now()); err != nil {
		t.Fatal(err)
	}
}

// retry matches what the queue left under dir, as a scan does before its check.
func (m *movieVersions) retry(t *testing.T, dir string) {
	t.Helper()
	if _, _, err := m.worker.RetryUnmatchedItemsByFolderAndPathPrefix(t.Context(), m.folder.ID, dir); err != nil {
		t.Fatal(err)
	}
}

// expect compares the movie, which all of the library's files must belong to.
func (m *movieVersions) expect(t *testing.T, when, title, keywords, backdrop string) {
	t.Helper()
	var strays int
	var gotTitle, gotBackdrop string
	var gotKeywords []string
	if err := m.pool.QueryRow(t.Context(), `
		SELECT title, keywords, backdrop_source_path,
			(SELECT COUNT(*) FROM media_files WHERE media_folder_id = $2 AND content_id IS DISTINCT FROM $1)
		FROM media_items WHERE content_id = $1`, m.contentID, m.folder.ID).Scan(&gotTitle, &gotKeywords, &gotBackdrop, &strays); err != nil {
		t.Fatalf("%s: %v", when, err)
	}
	if strays != 0 {
		t.Errorf("%s: %d files are not on the movie", when, strays)
	}
	slices.Sort(gotKeywords)
	if got := strings.Join(gotKeywords, " "); gotTitle != title || got != keywords || !strings.Contains(gotBackdrop, backdrop) {
		t.Errorf("%s: %q with keywords %q and backdrop %q; want %q, %q and %q", when, gotTitle, got, gotBackdrop, title, keywords, backdrop)
	}
}

// TestMovieUsesLocalFilesOfEveryVersionDB covers a movie whose versions are
// matched one after another, each with its own files alone. An NFO or artwork
// beside any of them describes the movie. Which version a scan, a retry or
// another server matches first must not decide the text, lists and artwork the
// movie ends up with, for good.
// It takes about four seconds: each step runs a real scan and match.
func TestMovieUsesLocalFilesOfEveryVersionDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	nfoFor := func(version string) string {
		return "<movie><title>NFO of " + version + "</title><tag>local " + version + "</tag></movie>"
	}
	for _, tc := range []struct {
		name string
		// The versions with an NFO and a backdrop.
		described []string
		want      string
	}{
		{name: "one version described", described: []string{"B"}, want: "B"},
		// The first path decides.
		{name: "both versions described", described: []string{"A", "B"}, want: "A"},
	} {
		for _, first := range []string{"A", "B"} {
			second := map[string]string{"A": "B", "B": "A"}[first]
			prepare := func(t *testing.T) *movieVersions {
				m := newMovieVersions(t, dsn)
				m.write(t, m.path("A", ".mkv"), "")
				m.write(t, m.path("B", ".mkv"), "")
				return m
			}
			describe := func(t *testing.T, m *movieVersions) {
				for _, version := range tc.described {
					m.write(t, m.path(version, ".nfo"), nfoFor(version))
					m.write(t, m.path(version, "-fanart.jpg"), "")
				}
			}
			expect := func(t *testing.T, m *movieVersions) {
				m.expect(t, "after the scan", "NFO of "+tc.want, "local "+tc.want, "/"+tc.want+"/")
				m.scanThen(t, func() {})
				m.expect(t, "after the next scan", "NFO of "+tc.want, "local "+tc.want, "/"+tc.want+"/")
			}

			t.Run(tc.name+", "+first+" matched first", func(t *testing.T) {
				m := prepare(t)
				describe(t, m)
				m.scanThen(t, func() {
					m.match(t, m.versionDir(first))
					m.match(t, m.versionDir(second))
				})
				expect(t, m)
			})

			t.Run(tc.name+", "+first+" matched first by a retry", func(t *testing.T) {
				m := prepare(t)
				m.provider.up = false
				m.scanThen(t, func() { m.match(t, m.folder.Paths[0]) })
				m.provider.up = true
				describe(t, m)
				m.scanThen(t, func() {
					// As for files in a folder of several titles, which the queue
					// leaves to the retry.
					m.exec(t, `DELETE FROM movie_match_queue WHERE media_folder_id = $1`, m.folder.ID)
					m.exec(t, `UPDATE media_items SET status = 'ambiguous' WHERE content_id IN (SELECT content_id FROM media_files WHERE media_folder_id = $1)`, m.folder.ID)
					m.retry(t, m.versionDir(first))
					m.retry(t, m.versionDir(second))
				})
				expect(t, m)
			})
		}
	}

	t.Run("one version matched by a retry", func(t *testing.T) {
		m := newMovieVersions(t, dsn)
		m.write(t, m.path("A", ".mkv"), "")
		m.provider.up = false
		m.scanThen(t, func() { m.match(t, m.folder.Paths[0]) })
		m.provider.up = true
		m.write(t, m.path("A", ".nfo"), nfoFor("A"))
		m.scanThen(t, func() { m.retry(t, m.folder.Paths[0]) })
		m.expect(t, "after the retry", "NFO of A", "local A", "https:")
	})

	t.Run("an NFO saved before its version", func(t *testing.T) {
		m := newMovieVersions(t, dsn)
		name := func(suffix string) string {
			return filepath.Join(m.folder.Paths[0], "Two Versions (2001) {tmdb-"+m.provider.id+"}", "Two Versions (2001) - "+suffix)
		}
		m.write(t, name("1080p.mkv"), "")
		m.write(t, name("2160p.nfo"), nfoFor("2160p"))
		matchAll := func() { m.match(t, m.folder.Paths[0]) }
		m.scanThen(t, matchAll)
		m.expect(t, "without the version", "Two Versions", "provider", "https:")
		m.write(t, name("2160p.mkv"), "")
		m.scanThen(t, matchAll)
		m.expect(t, "with the version", "NFO of 2160p", "local 2160p", "https:")
	})

	t.Run("a described version added later", func(t *testing.T) {
		m := newMovieVersions(t, dsn)
		matchAll := func() { m.match(t, m.folder.Paths[0]) }
		for _, version := range []string{"B", "C", "A"} {
			m.write(t, m.path(version, ".mkv"), "")
			m.write(t, m.path(version, ".nfo"), nfoFor(version))
			m.scanThen(t, matchAll)
			want := min(version, "B")
			m.expect(t, "with version "+version, "NFO of "+want, "local "+want, "https:")
		}
	})

	t.Run("a version matched while a check waits", func(t *testing.T) {
		m := newMovieVersions(t, dsn)
		m.provider.noImages = true // Choosing artwork waits for the check.
		name := func(suffix string) string {
			return filepath.Join(m.folder.Paths[0], "Two Versions (2001) {tmdb-"+m.provider.id+"}", "Two Versions (2001) - "+suffix)
		}
		matchAll := func() { m.match(t, m.folder.Paths[0]) }
		m.write(t, name("2160p.mkv"), "")
		m.write(t, name("2160p.nfo"), nfoFor("2160p"))
		m.scanThen(t, matchAll)
		m.expect(t, "with one version", "NFO of 2160p", "local 2160p", "")

		// This check saw both NFO files, but only the version it had.
		m.write(t, name("1080p.mkv"), "")
		m.write(t, name("1080p.nfo"), nfoFor("1080p"))
		m.write(t, name("2160p.nfo"), nfoFor("2160p, edited"))
		release, locked, err := metadata.NewLocalSidecarRepository(m.pool).LockItem(t.Context(), m.contentID)
		if err != nil || !locked {
			t.Fatalf("locking the movie: %t, %v", locked, err)
		}
		unlock := sync.OnceFunc(release)
		t.Cleanup(unlock) // Closing the pool waits for the lock's connection.
		result, err := m.scan.ScanFolder(t.Context(), m.folder)
		if err != nil {
			t.Fatal(err)
		}
		checked := make(chan error, 1)
		go func() {
			_, err := m.service.CheckLocalSidecars(t.Context(), m.folder.ID, m.folder.Paths[0], result.Sidecars)
			checked <- err
		}()
		for waiting := false; !waiting; {
			select {
			case err := <-checked:
				t.Fatalf("the check didn't wait for the movie: %v", err)
			default:
			}
			if err := m.pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_locks l JOIN pg_database d ON d.oid = l.database
				WHERE d.datname = current_database() AND l.locktype = 'advisory' AND NOT l.granted)`).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
		}
		matchAll()
		unlock()
		if err := <-checked; err != nil {
			t.Fatal(err)
		}
		m.expect(t, "after that check", "NFO of 1080p", "local 1080p", "")
	})

	t.Run("text from another library", func(t *testing.T) {
		m := newMovieVersions(t, dsn)
		folder, err := m.folders.Create(t.Context(), catalog.CreateFolderInput{Name: "More " + m.provider.id, Type: "movies", Paths: []string{t.TempDir()}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = m.pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folder.ID) })
		other := *m
		other.folder = folder
		for _, library := range []*movieVersions{m, &other} {
			library.write(t, library.path("B", ".mkv"), "")
			library.write(t, library.path("B", ".nfo"), nfoFor("B"))
			library.scanThen(t, func() { library.match(t, library.folder.Paths[0]) })
		}
		m.write(t, m.path("B", "-fanart.jpg"), "")
		m.scanThen(t, func() {})
		m.exec(t, `UPDATE media_items SET title = 'Other library' WHERE content_id = $1`, m.contentID)
		m.write(t, m.path("A", ".mkv"), "")
		m.scanThen(t, func() { m.match(t, m.folder.Paths[0]) })
		m.expect(t, "with another version", "Other library", "local B provider", "/B/")
	})

	t.Run("another library without local files", func(t *testing.T) {
		m := newMovieVersions(t, dsn)
		folder, err := m.folders.Create(t.Context(), catalog.CreateFolderInput{Name: "More " + m.provider.id, Type: "movies", Paths: []string{t.TempDir()}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = m.pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folder.ID) })
		other := *m
		other.folder = folder
		m.write(t, m.path("B", ".nfo"), nfoFor("B"))
		for _, library := range []*movieVersions{m, &other} {
			library.write(t, library.path("B", ".mkv"), "")
			library.scanThen(t, func() { library.match(t, library.folder.Paths[0]) })
		}
		m.write(t, m.path("A", ".mkv"), "")
		m.scanThen(t, func() { m.match(t, m.folder.Paths[0]) })
		m.expect(t, "with another version", "NFO of B", "local B", "https:")
	})

	t.Run("a library added again with a tagged folder", func(t *testing.T) {
		m := newMovieVersions(t, dsn)
		dir := filepath.Join(m.folder.Paths[0], "Two Versions (2001) {tmdb-"+m.provider.id+"}")
		matchAll := func() { m.match(t, m.folder.Paths[0]) }
		m.write(t, filepath.Join(dir, "Two Versions (2001).mkv"), "")
		m.scanThen(t, matchAll)
		m.expect(t, "at first", "Two Versions", "provider", "https:")
		m.exec(t, `DELETE FROM media_folders WHERE id = $1`, m.folder.ID)
		m.write(t, filepath.Join(dir, "movie.nfo"), nfoFor("A"))
		m.write(t, filepath.Join(dir, "fanart.jpg"), "")
		folder, err := m.folders.Create(t.Context(), catalog.CreateFolderInput{Name: "Again " + m.provider.id, Type: "movies", Paths: m.folder.Paths})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = m.pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folder.ID) })
		m.folder = folder
		m.scanThen(t, matchAll)
		m.expect(t, "added again", "NFO of A", "local A", "fanart.jpg")
	})

	t.Run("a movie an admin identified", func(t *testing.T) {
		m := newMovieVersions(t, dsn)
		m.write(t, m.path("A", ".mkv"), "")
		m.write(t, m.path("A", ".nfo"), nfoFor("A"))
		matchAll := func() { m.match(t, m.folder.Paths[0]) }
		m.scanThen(t, matchAll)
		m.expect(t, "matched", "NFO of A", "local A", "https:")
		m.exec(t, `UPDATE media_items SET identity_chosen_at = NOW(), title = 'Chosen' WHERE content_id = $1`, m.contentID)
		m.write(t, m.path("B", ".mkv"), "")
		m.scanThen(t, matchAll)
		m.expect(t, "with another version", "Chosen", "local A provider", "https:")
	})
}

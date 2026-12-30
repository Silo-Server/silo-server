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
	"github.com/Silo-Server/silo-server/internal/models"
)

// twoFilms is a movie library and a provider that knows two films.
type twoFilms struct {
	*seriesRefreshHarness
	film, other catalogMovie
	provider    *stubTMDB
	folder      *models.MediaFolder
}

func newTwoFilms(t *testing.T) *twoFilms {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	number := 600_000_000 + time.Now().UnixNano()%50_000_000*2
	f := &twoFilms{
		film:  catalogMovie{tmdb: fmt.Sprint(number), imdb: fmt.Sprintf("tt%d", number), title: "Harbor Lights", year: 1990},
		other: catalogMovie{tmdb: fmt.Sprint(number + 1), imdb: fmt.Sprintf("tt%d", number+1), title: "Winter Parade", year: 1991},
	}
	f.provider = &stubTMDB{movies: []catalogMovie{f.film, f.other}}
	f.seriesRefreshHarness = newSeriesRefreshHarness(t, dsn)
	f.service.SetLocalSidecarStore(metadata.NewLocalSidecarRepository(f.pool))
	f.service.SetStaticProviders("en", nfo.NewProvider(), f.provider)
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{f.id(f.film), f.id(f.other)})
	})
	f.folder = f.library(t, t.TempDir())
	return f
}

func (f *twoFilms) id(film catalogMovie) string { return "movie-tmdb-" + film.tmdb }

func (f *twoFilms) library(t *testing.T, root string) *models.MediaFolder {
	t.Helper()
	folder, err := f.folders.Create(t.Context(), catalog.CreateFolderInput{Name: "Two films " + filepath.Base(root) + time.Now().String(), Type: "movies", Paths: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folder.ID) })
	return folder
}

// scanThen scans, matches, runs between and then the check that ends a scan.
func (f *twoFilms) scanThen(t *testing.T, folder *models.MediaFolder, between func()) {
	t.Helper()
	result, err := f.scan.ScanFolder(t.Context(), folder)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.worker.ProcessAllByFolderAndPathPrefix(t.Context(), folder.ID, folder.Paths[0], time.Now()); err != nil {
		t.Fatal(err)
	}
	between()
	if _, err := f.service.CheckLocalSidecars(t.Context(), folder.ID, folder.Paths[0], result.Sidecars); err != nil {
		t.Fatal(err)
	}
}

func (f *twoFilms) nfo(t *testing.T, dir, name, title string, film *catalogMovie) {
	t.Helper()
	text := "<movie><title>" + title + "</title>"
	if film != nil {
		text += "<tmdbid>" + film.tmdb + "</tmdbid>"
	}
	writeMovieFile(t, dir, name)
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text+"</movie>"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (f *twoFilms) title(t *testing.T) string {
	t.Helper()
	var title string
	if err := f.pool.QueryRow(t.Context(), `SELECT title FROM media_items WHERE content_id = $1`, f.id(f.film)).Scan(&title); err != nil {
		t.Fatal(err)
	}
	return title
}

// An NFO that names another film comes into view because its video joined a
// film by the folder's tag. Nobody corrected the film, so none of its versions
// and their watch history may move, not even when another file in the folder
// changes later. An ID somebody writes into that NFO afterwards still counts.
func TestNewVersionKeepsItsFilmDB(t *testing.T) {
	for _, before := range []bool{true, false} {
		t.Run(fmt.Sprintf("NFO there before its video %t", before), func(t *testing.T) {
			f := newTwoFilms(t)
			dir := filepath.Join(f.folder.Paths[0], fmt.Sprintf("Harbor Lights (1990) {tmdb-%s}", f.film.tmdb))
			expect := func(when string, film catalogMovie) {
				t.Helper()
				for name, link := range f.links(t, f.folder.ID) {
					if link[0] != f.id(film) {
						t.Errorf("%s: %s is on %s, want %s", when, name, link[0], f.id(film))
					}
				}
			}
			scan := func() { f.scanThen(t, f.folder, func() {}) }
			name := "Harbor Lights (1990) - 2160p"
			writeMovieFile(t, dir, "Harbor Lights (1990) - 1080p.mkv")
			if before {
				f.nfo(t, dir, name+".nfo", "Winter Parade", &f.other)
			}
			scan()
			writeMovieFile(t, dir, name+".mkv")
			if !before {
				f.nfo(t, dir, name+".nfo", "Winter Parade", &f.other)
			}
			scan()
			expect("with the version", f.film)
			scan()
			expect("after another scan", f.film)
			writeMovieFile(t, dir, "poster.jpg")
			scan()
			expect("after a poster was added", f.film)
			f.nfo(t, dir, name+".nfo", "Winter Parade", nil)
			scan()
			f.nfo(t, dir, name+".nfo", "Winter Parade", &f.other)
			scan()
			expect("after somebody wrote the ID", f.other)
		})
	}
}

// A mark asks the next check to apply files nobody edited. Text chosen between
// the match that left it and that check is newer than those files and stays.
func TestOlderNFOKeepsNewerTextDB(t *testing.T) {
	const name = "Harbor Lights (1990)"
	identify := func(t *testing.T, f *twoFilms) {
		t.Helper()
		if _, err := f.service.Process(t.Context(), metadata.ProcessRequest{
			ContentID: f.id(f.film), ProviderIDs: map[string]string{"tmdb": f.film.tmdb}, FolderID: fmt.Sprint(f.folder.ID), Mode: metadata.ModeIdentify,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, by := range []string{"Identify", "another library"} {
		t.Run(by+" after a version joined", func(t *testing.T) {
			f := newTwoFilms(t)
			dir := filepath.Join(f.folder.Paths[0], "A", name)
			writeMovieFile(t, dir, name+".mkv")
			f.nfo(t, dir, name+".nfo", "Old NFO", nil)
			f.scanThen(t, f.folder, func() {})
			if got := f.title(t); got != "Old NFO" {
				t.Fatalf("title %q before", got)
			}
			// In a folder of its own, so it gets a match and does not join by its folder.
			writeMovieFile(t, filepath.Join(f.folder.Paths[0], "B", name), name+".mkv")
			want := f.film.title
			f.scanThen(t, f.folder, func() {
				if by == "Identify" {
					identify(t, f)
					return
				}
				want = "Newer NFO"
				second := f.library(t, t.TempDir())
				dir := filepath.Join(second.Paths[0], name)
				writeMovieFile(t, dir, name+".mkv")
				f.scanThen(t, second, func() {})
				f.nfo(t, dir, name+".nfo", want, nil)
				f.scanThen(t, second, func() {})
			})
			if got := f.title(t); got != want {
				t.Errorf("title is %q, want the newer %q", got, want)
			}
		})
	}
	for _, versions := range []string{"ABC", "CD"} {
		t.Run("versions "+versions+" in a library in another language", func(t *testing.T) {
			f := newTwoFilms(t)
			writeMovieFile(t, filepath.Join(f.folder.Paths[0], name), name+".mkv")
			f.scanThen(t, f.folder, func() {})
			french := f.library(t, t.TempDir())
			if _, err := f.pool.Exec(t.Context(), `UPDATE media_folders SET metadata_language = 'fr' WHERE id = $1`, french.ID); err != nil {
				t.Fatal(err)
			}
			f.service.SetStaticProviders("fr", nfo.NewProvider(), f.provider)
			for _, version := range strings.Split(versions, "") {
				dir, file := filepath.Join(french.Paths[0], version, name), name
				if version >= "C" {
					dir = filepath.Join(french.Paths[0], name+" {tmdb-"+f.film.tmdb+"}")
					file += " - " + version
				}
				writeMovieFile(t, dir, file+".mkv")
				if version == "A" || version == "C" { // the one beside C is for D
					if err := os.WriteFile(filepath.Join(dir, strings.Replace(file, " - C", " - D", 1)+".nfo"), []byte("<movie><title>Lumières du port</title><plot>Un port.</plot></movie>"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				f.scanThen(t, french, func() {})
				var overview string
				if err := f.pool.QueryRow(t.Context(), `SELECT COALESCE(overview, '') FROM media_items WHERE content_id = $1`, f.id(f.film)).Scan(&overview); err != nil {
					t.Fatal(err)
				}
				if title := f.title(t); title != f.film.title || overview != "" {
					t.Errorf("after version %s the film's own text is %q, %q; want %q and none", version, title, overview, f.film.title)
				}
			}
		})
	}
	t.Run("Identify after a scheduled refresh matched the film", func(t *testing.T) {
		f := newTwoFilms(t)
		known := f.provider.movies
		f.provider.movies = nil
		dir := filepath.Join(f.folder.Paths[0], name)
		writeMovieFile(t, dir, name+".mkv")
		f.scanThen(t, f.folder, func() {})
		f.provider.movies = known
		f.nfo(t, dir, name+".nfo", "Old NFO", nil)
		if _, err := f.service.Process(t.Context(), metadata.ProcessRequest{
			ContentID: f.links(t, f.folder.ID)[name+".mkv"][0], FolderID: fmt.Sprint(f.folder.ID), Mode: metadata.ModeScheduledRefresh,
		}); err != nil {
			t.Fatal(err)
		}
		identify(t, f)
		f.scanThen(t, f.folder, func() {})
		if got := f.title(t); got != f.film.title {
			t.Errorf("title is %q, want the chosen %q", got, f.film.title)
		}
	})
}

// A version can join before its scan has saved its folder. Until then the NFO in
// it is out of view, so no check in between may use up the version's mark. The
// match of a library in another language leaves the mark another way.
func TestJoinedVersionWaitsForItsFolderDB(t *testing.T) {
	const name = "Harbor Lights (1990)"
	for _, language := range []string{"en", "fr"} {
		t.Run(language, func(t *testing.T) {
			f := newTwoFilms(t)
			if language != "en" {
				writeMovieFile(t, filepath.Join(f.folder.Paths[0], name), name+".mkv")
				f.scanThen(t, f.folder, func() {})
				f.folder = f.library(t, t.TempDir())
				if _, err := f.pool.Exec(t.Context(), `UPDATE media_folders SET metadata_language = $2 WHERE id = $1`, f.folder.ID, language); err != nil {
					t.Fatal(err)
				}
				f.service.SetStaticProviders(language, nfo.NewProvider(), f.provider)
			}
			root := f.folder.Paths[0]
			first, second := filepath.Join(root, "A", name), filepath.Join(root, "B", name)
			writeMovieFile(t, first, name+".mkv")
			f.scanThen(t, f.folder, func() {})
			writeMovieFile(t, first, name+"-fanart.jpg")
			writeMovieFile(t, second, name+".mp4")
			f.nfo(t, second, "movie.nfo", "Winter Parade", &f.other)
			if _, err := f.scan.ScanFolder(t.Context(), f.folder); err != nil {
				t.Fatal(err)
			}
			if _, err := f.pool.Exec(t.Context(), `DELETE FROM observed_media_locations WHERE media_folder_id = $1 AND observed_root_path = $2`, f.folder.ID, second); err != nil {
				t.Fatal(err)
			}
			if _, err := f.worker.ProcessAllByFolderAndPathPrefix(t.Context(), f.folder.ID, root, time.Now()); err != nil {
				t.Fatal(err)
			}
			if got := f.links(t, f.folder.ID)[name+".mp4"][0]; got != f.id(f.film) {
				t.Fatalf("the version is on %q, want %s", got, f.id(f.film))
			}
			if _, err := f.service.CheckLocalSidecarTarget(t.Context(), metadata.RefreshTargetItem, f.id(f.film)); err != nil {
				t.Fatal(err)
			}
			result, err := f.scan.ScanSubtree(t.Context(), f.folder, first)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.service.CheckLocalSidecars(t.Context(), f.folder.ID, first, result.Sidecars); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				f.scanThen(t, f.folder, func() {})
			}
			for path, link := range f.links(t, f.folder.ID) {
				if link[0] != f.id(f.film) {
					t.Errorf("%s is on %s, want %s", path, link[0], f.id(f.film))
				}
			}
		})
	}
}

// A film of a library that was added again is matched before the scan saved its
// folder. Its files are applied without counting as an edit, also when the
// scheduled check, or a scan of one folder, comes before a scan that reads all
// of its folders.
func TestReaddedFilmWaitsForItsScanDB(t *testing.T) {
	const name = "Harbor Lights (1990)"
	f := newTwoFilms(t)
	root := f.folder.Paths[0]
	dir := filepath.Join(root, "A", name)
	writeMovieFile(t, dir, name+".mkv")
	writeMovieFile(t, filepath.Join(root, "B", name), name+".mp4")
	f.scanThen(t, f.folder, func() {})
	if _, err := f.pool.Exec(t.Context(), `DELETE FROM media_folders WHERE id = $1`, f.folder.ID); err != nil {
		t.Fatal(err)
	}
	f.nfo(t, dir, "movie.nfo", "Winter Parade", &f.other)
	f.folder = f.library(t, root)
	if _, err := f.scan.ScanFolder(t.Context(), f.folder); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(t.Context(), `DELETE FROM observed_media_locations WHERE media_folder_id = $1`, f.folder.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.worker.ProcessAllByFolderAndPathPrefix(t.Context(), f.folder.ID, root, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.CheckLocalSidecarTarget(t.Context(), metadata.RefreshTargetItem, f.id(f.film)); err != nil {
		t.Fatal(err)
	}
	one := filepath.Join(root, "B", name)
	result, err := f.scan.ScanSubtree(t.Context(), f.folder, one)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.CheckLocalSidecars(t.Context(), f.folder.ID, one, result.Sidecars); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		f.scanThen(t, f.folder, func() {})
	}
	for path, link := range f.links(t, f.folder.ID) {
		if link[0] != f.id(f.film) {
			t.Errorf("%s is on %s, want %s", path, link[0], f.id(f.film))
		}
	}
}

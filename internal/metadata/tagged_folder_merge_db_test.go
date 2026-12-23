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

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/catalog/filesplit"
	"github.com/Silo-Server/silo-server/internal/catalog/reattribute"
	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/libraryingest"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/metadata/nfo"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/notifications"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// catalogMovie is one title the stub TMDB knows.
type catalogMovie struct {
	tmdb, imdb, tvdb, title string
	year                    int
}

func (m catalogMovie) ids() map[string]string {
	ids := map[string]string{"tmdb": m.tmdb, "imdb": m.imdb}
	if m.tvdb != "" {
		ids["tvdb"] = m.tvdb
	}
	return ids
}

// stubTMDB answers like the TMDB plugin: a search with a TMDB, IMDb or TVDB ID
// looks that ID up, and only a search without one falls back to the title.
// Its title search is loose the way TMDB's is: every title of the year that
// shares a word with the query comes back.
type stubTMDB struct {
	mu       sync.Mutex
	movies   []catalogMovie
	searches int
}

func (p *stubTMDB) Slug() string { return "tmdb" }
func (p *stubTMDB) Name() string { return "The Movie Database" }
func (p *stubTMDB) find(ids map[string]string) (catalogMovie, bool) {
	for _, key := range []string{"tmdb", "imdb", "tvdb"} {
		value := ids[key]
		if value == "" {
			continue
		}
		for _, movie := range p.movies {
			if movie.ids()[key] == value {
				return movie, true
			}
		}
		return catalogMovie{}, false
	}
	return catalogMovie{}, false
}

func (p *stubTMDB) Search(_ context.Context, query metadata.SearchQuery) ([]metadata.SearchResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.searches++
	result := func(m catalogMovie) metadata.SearchResult {
		return metadata.SearchResult{Name: m.title, Year: m.year, ProviderIDs: m.ids(), Provider: "tmdb"}
	}
	if query.ProviderIDs["tmdb"] != "" || query.ProviderIDs["imdb"] != "" || query.ProviderIDs["tvdb"] != "" {
		if movie, ok := p.find(query.ProviderIDs); ok {
			return []metadata.SearchResult{result(movie)}, nil
		}
		return nil, nil
	}
	var out []metadata.SearchResult
	words := strings.Fields(strings.ToLower(query.Title))
	for _, movie := range p.movies {
		if query.Year != 0 && (movie.year < query.Year-1 || movie.year > query.Year+1) {
			continue
		}
		for _, word := range words {
			if strings.Contains(strings.ToLower(movie.title), word) {
				out = append(out, result(movie))
				break
			}
		}
	}
	return out, nil
}

func (p *stubTMDB) GetMetadata(_ context.Context, req metadata.MetadataRequest) (*metadata.MetadataResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	movie, ok := p.find(req.ProviderIDs)
	if !ok {
		return &metadata.MetadataResult{}, nil
	}
	return &metadata.MetadataResult{
		HasMetadata: true,
		Title:       movie.title,
		Year:        movie.year,
		ReleaseDate: fmt.Sprintf("%d-06-01", movie.year),
		ProviderIDs: movie.ids(),
	}, nil
}

// ingestHarness runs the production scan → classify → match path for movie
// libraries against Postgres: the scanner, the movie match queue, the match
// worker and the library ingest executor that drives them.
type ingestHarness struct {
	scan     *scanner.Scanner
	pool     *pgxpool.Pool
	folders  *catalog.FolderRepository
	executor *libraryingest.Executor
	service  *metadata.MetadataService
}

func newIngestHarness(t *testing.T, providers ...metadata.Provider) *ingestHarness {
	t.Helper()
	return newMovieIngestHarness(t, true, providers...)
}

// finalPassMatcher leaves the movie queue untouched until the walk finishes.
type finalPassMatcher struct{ libraryingest.Matcher }

func (finalPassMatcher) ProcessBatchByFolderAndPathPrefix(context.Context, int, string, time.Time) (int, error) {
	return 0, nil
}

func newMovieIngestHarness(t *testing.T, concurrent bool, providers ...metadata.Provider) *ingestHarness {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	files := scanner.NewFileRepository(pool)
	folders := catalog.NewFolderRepository(pool)
	skipped := metadata.NewSkippedRootRepository(pool)
	service := metadata.NewMetadataService(metadata.NewChainRepository(pool), nil, nil,
		catalog.NewItemRepository(pool), catalog.NewProviderIDRepository(pool),
		catalog.NewEpisodeRepository(pool), catalog.NewSeasonRepository(pool),
		catalog.NewLibraryItemRepository(pool), folders,
		nil, files, skipped, nil, catalog.NewRootClaimRepository(pool))
	service.SetLibraryRootResolver(folders)
	metadata.MatchWithProvidersForTest(service, "en", providers...)

	movieQueue := metadata.NewMovieMatchQueueRepository(pool, files)
	worker := metadata.NewMatchWorker(service, files, 2, 10, time.Hour)
	worker.SetMovieFileClaimer(movieQueue)

	scan := scanner.NewScanner(files, "", nil, 1, false, 0)
	scan.SetMetadataQueueProducer(metadata.NewMatchQueueCoordinator(movieQueue, metadata.NewSeriesRootMatchQueueRepository(pool)))
	scan.SetMovieQueueSyncer(movieQueue)

	var matcher libraryingest.Matcher = worker
	if !concurrent {
		matcher = finalPassMatcher{worker}
	}
	return &ingestHarness{
		scan:     scan,
		pool:     pool,
		service:  service,
		folders:  folders,
		executor: libraryingest.NewExecutor(scan, matcher, folders, skipped, nil, nil),
	}
}

// movieLibrary creates a movie library over root and removes it, with every
// item its files reached, when the test ends.
func (h *ingestHarness) movieLibrary(t *testing.T, root string) *models.MediaFolder {
	t.Helper()
	ctx := context.Background()
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	folder, err := h.folders.Create(ctx, catalog.CreateFolderInput{
		Name:  fmt.Sprintf("Tagged merge %d", time.Now().UnixNano()),
		Type:  "movies",
		Paths: []string{root},
	})
	if err != nil {
		t.Fatalf("create library: %v", err)
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = h.pool.Exec(cleanup, `
			DELETE FROM media_items WHERE content_id IN (
				SELECT content_id FROM media_files WHERE media_folder_id = $1 AND content_id IS NOT NULL
				UNION SELECT content_id FROM media_item_libraries WHERE media_folder_id = $1)`, folder.ID)
		_, _ = h.pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = $1`, folder.ID)
	})
	return folder
}

func (h *ingestHarness) ingest(t *testing.T, folder *models.MediaFolder) {
	t.Helper()
	if _, err := h.executor.IngestFolder(t.Context(), folder); err != nil {
		t.Fatalf("ingest library %d: %v", folder.ID, err)
	}
}

// fileItem is the item a file belongs to.
type fileItem struct {
	contentID, status, tmdb, imdb, tvdb string
}

func (h *ingestHarness) itemOf(t *testing.T, path string) fileItem {
	t.Helper()
	var cid, status, tmdb, imdb, tvdb *string
	if err := h.pool.QueryRow(t.Context(), `
		SELECT mf.content_id, mi.status, mi.tmdb_id, mi.imdb_id, mi.tvdb_id
		FROM media_files mf LEFT JOIN media_items mi ON mi.content_id = mf.content_id
		WHERE mf.file_path = $1`, path).Scan(&cid, &status, &tmdb, &imdb, &tvdb); err != nil {
		t.Fatalf("load file %s: %v", path, err)
	}
	deref := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	return fileItem{deref(cid), deref(status), deref(tmdb), deref(imdb), deref(tvdb)}
}

// expectMatched fails unless the file belongs to the matched item of movie.
func (h *ingestHarness) expectMatched(t *testing.T, path string, movie catalogMovie) fileItem {
	t.Helper()
	got := h.itemOf(t, path)
	want := "movie-tmdb-" + movie.tmdb
	if got.contentID != want || got.status != "matched" || got.tmdb != movie.tmdb || got.imdb != movie.imdb {
		t.Errorf("%s is on %+v, want matched %s (tmdb %s, imdb %s)", filepath.Base(path), got, want, movie.tmdb, movie.imdb)
	}
	return got
}

func writeMovieFile(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("video "+name), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// The movies from issue #2263. Each pair has its own TMDB and IMDb IDs, but
// the provider data lists one TVDB ID for both movies of the pair: community
// cross-ID mappings get neighboring titles wrong. Which provider supplied
// the shared ID on the reporter's server is unknown; any provider can.
var (
	bataan       = catalogMovie{tmdb: "43506", imdb: "tt0035664", tvdb: "66484", title: "Bataan", year: 1943}
	batman       = catalogMovie{tmdb: "125249", imdb: "tt0035665", tvdb: "66484", title: "Batman", year: 1943}
	monk         = catalogMovie{tmdb: "595980", imdb: "tt1864420", tvdb: "357111", title: "Monk", year: 1968}
	monkInEurope = catalogMovie{tmdb: "595983", imdb: "tt1864421", tvdb: "357111", title: "Monk in Europe", year: 1968}
)

func taggedName(m catalogMovie) string {
	return fmt.Sprintf("%s (%d) [imdb-%s][tmdb-%s]", m.title, m.year, m.imdb, m.tmdb)
}

// TestScanKeepsTaggedMovieFoldersApartDB covers issue #2263 end to end: a
// movie folder tagged with its own TMDB and IMDb IDs becomes its own matched
// movie and is never merged into another movie whose IDs differ from its tags,
// whether that movie is in another library from an earlier scan or is new in
// the same scan. The TVDB ID both movies of a pair claim stays with the movie
// that held it first.
func TestScanKeepsTaggedMovieFoldersApartDB(t *testing.T) {
	tmdb := &stubTMDB{movies: []catalogMovie{bataan, batman, monk, monkInEurope}}
	h := newIngestHarness(t, tmdb)
	root := t.TempDir()

	notRated := h.movieLibrary(t, filepath.Join(root, "Movies-NotRated"))
	bataanFile := writeMovieFile(t, filepath.Join(notRated.Paths[0], taggedName(bataan)), taggedName(bataan)+".mkv")
	h.ingest(t, notRated)
	h.expectMatched(t, bataanFile, bataan)

	movies := h.movieLibrary(t, filepath.Join(root, "Archive"))
	batmanFile := writeMovieFile(t, filepath.Join(movies.Paths[0], taggedName(batman)),
		taggedName(batman)+"[DVD][AC3 2.0][x264].mkv")
	monkFile := writeMovieFile(t, filepath.Join(movies.Paths[0], taggedName(monk)), taggedName(monk)+".mkv")
	monkInEuropeFile := writeMovieFile(t, filepath.Join(movies.Paths[0], taggedName(monkInEurope)), taggedName(monkInEurope)+".mkv")
	h.ingest(t, movies)

	if got := h.expectMatched(t, bataanFile, bataan); got.tvdb != bataan.tvdb {
		t.Errorf("Bataan has TVDB %q, want %s", got.tvdb, bataan.tvdb)
	}
	if got := h.expectMatched(t, batmanFile, batman); got.tvdb != "" {
		t.Errorf("Batman has TVDB %q, which belongs to Bataan", got.tvdb)
	}
	monkItem := h.expectMatched(t, monkFile, monk)
	monkInEuropeItem := h.expectMatched(t, monkInEuropeFile, monkInEurope)
	if (monkItem.tvdb == monk.tvdb) == (monkInEuropeItem.tvdb == monk.tvdb) {
		t.Errorf("Monk has TVDB %q and Monk in Europe %q, want exactly one with %s",
			monkItem.tvdb, monkInEuropeItem.tvdb, monk.tvdb)
	}
	for _, path := range []string{bataanFile, batmanFile, monkFile, monkInEuropeFile} {
		var siblings int
		if err := h.pool.QueryRow(t.Context(), `
			SELECT COUNT(*) FROM media_files WHERE content_id = (SELECT content_id FROM media_files WHERE file_path = $1)`,
			path).Scan(&siblings); err != nil {
			t.Fatal(err)
		}
		if siblings != 1 {
			t.Errorf("%s shares its movie with %d other files, want none", filepath.Base(path), siblings-1)
		}
	}
}

// TestScanStillMergesCopiesOfOneMovieDB is the other side of #2263: copies of
// one movie in different libraries still become versions of one item, tagged
// or not, including after the provider changed the movie's TVDB mapping since
// the first copy matched.
func TestScanStillMergesCopiesOfOneMovieDB(t *testing.T) {
	heat := catalogMovie{tmdb: "949", imdb: "tt0113277", tvdb: "1001", title: "Heat", year: 1995}
	tmdb := &stubTMDB{movies: []catalogMovie{heat, {tmdb: "11", imdb: "tt0076759", title: "Heat Wave", year: 1995}}}
	h := newIngestHarness(t, tmdb)
	root := t.TempDir()

	first := h.movieLibrary(t, filepath.Join(root, "Movies"))
	taggedFile := writeMovieFile(t, filepath.Join(first.Paths[0], taggedName(heat)), taggedName(heat)+".mkv")
	h.ingest(t, first)
	h.expectMatched(t, taggedFile, heat)

	second := h.movieLibrary(t, filepath.Join(root, "Movies-4K"))
	untaggedFile := writeMovieFile(t, filepath.Join(second.Paths[0], "Heat (1995)"), "Heat (1995) 2160p.mkv")
	h.ingest(t, second)
	h.expectMatched(t, untaggedFile, heat)

	tmdb.mu.Lock()
	tmdb.movies[0].tvdb = "2002"
	tmdb.mu.Unlock()
	third := h.movieLibrary(t, filepath.Join(root, "Movies-Remux"))
	remappedFile := writeMovieFile(t, filepath.Join(third.Paths[0], "Heat (1995)"), "Heat (1995) Remux.mkv")
	h.ingest(t, third)
	h.expectMatched(t, remappedFile, heat)
}

// TestRescanAfterSplitKeepsTaggedMovieApartDB covers the reproduction in
// #2263: a tagged movie that an earlier build merged into another movie is
// split back out as unmatched, and the rescan the split runs matches it as its
// own movie instead of merging it again.
func TestRescanAfterSplitKeepsTaggedMovieApartDB(t *testing.T) {
	tmdb := &stubTMDB{movies: []catalogMovie{bataan, batman}}
	h := newIngestHarness(t, tmdb)
	ctx := t.Context()
	root := t.TempDir()

	notRated := h.movieLibrary(t, filepath.Join(root, "Movies-NotRated"))
	bataanFile := writeMovieFile(t, filepath.Join(notRated.Paths[0], taggedName(bataan)), taggedName(bataan)+".mkv")
	h.ingest(t, notRated)
	movies := h.movieLibrary(t, filepath.Join(root, "Archive"))
	batmanDir := filepath.Join(movies.Paths[0], taggedName(batman))
	batmanFile := writeMovieFile(t, batmanDir, taggedName(batman)+"[DVD][AC3 2.0][x264].mkv")
	h.ingest(t, movies)

	// The state an earlier build's merge left: Batman's file is a version of
	// Bataan, and Batman has no item.
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := h.pool.Exec(ctx, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec(`UPDATE media_files SET content_id = $1 WHERE file_path = $2`, "movie-tmdb-"+bataan.tmdb, batmanFile)
	exec(`DELETE FROM media_items WHERE content_id = $1`, "movie-tmdb-"+batman.tmdb)
	exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		"movie-tmdb-"+bataan.tmdb, movies.ID)

	// Split it out as unmatched, as POST /admin/items/{id}/split does with
	// target.unmatched and no override.
	var file filesplit.File
	if err := h.pool.QueryRow(ctx, `
		SELECT id, content_id, media_folder_id, file_path, COALESCE(canonical_root_path, ''), COALESCE(observed_root_path, ''),
		       group_key_version, COALESCE(content_group_key, ''), COALESCE(base_type, '')
		FROM media_files WHERE file_path = $1`, batmanFile).Scan(&file.ID, &file.ContentID, &file.MediaFolderID, &file.FilePath,
		&file.CanonicalRootPath, &file.ObservedRootPath, &file.GroupKeyVersion, &file.ContentGroupKey, &file.BaseType); err != nil {
		t.Fatalf("load Batman file: %v", err)
	}
	local := contentid.ForLocal(batmanFile)
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `INSERT INTO media_items (content_id, type, title, year, status) VALUES ($1, 'movie', 'Bataan', 1943, 'unmatched')`, local); err != nil {
		t.Fatalf("create split target: %v", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, local, movies.ID); err != nil {
		t.Fatalf("split target library: %v", err)
	}
	if _, err := filesplit.Move(ctx, tx, filesplit.Options{
		FromContentID: "movie-tmdb-" + bataan.tmdb, ToContentID: local, ItemType: "movie",
		Files: []filesplit.File{file}, HistoryMode: reattribute.HistoryModeKeep,
	}); err != nil {
		t.Fatalf("split: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := h.itemOf(t, batmanFile); got.contentID != local {
		t.Fatalf("split left Batman's file on %q, want %s", got.contentID, local)
	}

	if _, err := h.executor.IngestSubtree(ctx, movies, batmanDir); err != nil {
		t.Fatalf("rescan the split root: %v", err)
	}
	h.expectMatched(t, batmanFile, batman)
	h.expectMatched(t, bataanFile, bataan)
}

// TestScanKeepsTaggedMovieApartFromTitleWithItsTaggedIDDB covers the scan's
// tag lookup for #2263: the provider lists Batman's IMDb ID on Bataan, so
// Bataan's IMDb column holds the ID Batman's folder is tagged with. The
// folder's TMDB tag contradicts Bataan, so Batman still becomes its own movie
// instead of a version of Bataan.
func TestScanKeepsTaggedMovieApartFromTitleWithItsTaggedIDDB(t *testing.T) {
	wrongBataan := catalogMovie{tmdb: bataan.tmdb, imdb: batman.imdb, title: bataan.title, year: bataan.year}
	tmdb := &stubTMDB{movies: []catalogMovie{wrongBataan, batman}}
	h := newIngestHarness(t, tmdb)
	root := t.TempDir()

	notRated := h.movieLibrary(t, filepath.Join(root, "Movies-NotRated"))
	bataanName := fmt.Sprintf("Bataan (1943) [tmdb-%s]", bataan.tmdb)
	bataanFile := writeMovieFile(t, filepath.Join(notRated.Paths[0], bataanName), bataanName+".mkv")
	h.ingest(t, notRated)
	h.expectMatched(t, bataanFile, wrongBataan)

	movies := h.movieLibrary(t, filepath.Join(root, "Archive"))
	batmanFile := writeMovieFile(t, filepath.Join(movies.Paths[0], taggedName(batman)), taggedName(batman)+".mkv")
	h.ingest(t, movies)

	if got := h.itemOf(t, batmanFile); got.contentID != "movie-tmdb-"+batman.tmdb || got.status != "matched" {
		t.Errorf("Batman is on %+v, want matched movie-tmdb-%s", got, batman.tmdb)
	}
	h.expectMatched(t, bataanFile, wrongBataan)
}

// A sidecar can disappear between search and metadata retrieval.
type interruptedMovieNFO struct {
	*nfo.Provider
}

func (p interruptedMovieNFO) GetMetadata(ctx context.Context, req metadata.MetadataRequest) (*metadata.MetadataResult, error) {
	if req.ProviderIDs["tmdb"] == "9990201" {
		return nil, metadata.ErrLocalMetadataUnavailable
	}
	return p.Provider.GetMetadata(ctx, req)
}

// The queue fingerprint does not include the NFO. A rescan must still
// consult a newly added one while the original tie is backed off.
func TestRescanResolvesRejectedMovieFromNewNFODB(t *testing.T) {
	first := catalogMovie{tmdb: "9990101", imdb: "tt9000101", title: "Lake City", year: 2011}
	second := catalogMovie{tmdb: "9990102", imdb: "tt9000102", title: first.title, year: first.year}
	local := interruptedMovieNFO{nfo.NewProvider()}
	remote := &stubTMDB{movies: []catalogMovie{
		first, second,
		{tmdb: "9990201", imdb: "tt9000201", title: "Cedar Moon", year: 2013},
		{tmdb: "9990202", imdb: "tt9000202", title: "Cedar Moon", year: 2013},
	}}
	h := newIngestHarness(t, local, remote)
	folder := h.movieLibrary(t, t.TempDir())
	metadata.SetChainForTest(h.service, folder.ID, local, remote)
	file := writeMovieFile(t, filepath.Join(folder.Paths[0], "Lake City (2011)"), "Lake City (2011).mkv")
	other := writeMovieFile(t, filepath.Join(folder.Paths[0], "Cedar Moon (2013)"), "Cedar Moon (2013).mkv")
	h.ingest(t, folder)
	if got := h.itemOf(t, file); got.status != "unmatched" {
		t.Fatalf("expected an unresolved tie, got %+v", got)
	}
	searches := func() int {
		remote.mu.Lock()
		defer remote.mu.Unlock()
		return remote.searches
	}
	before := searches()
	tag, err := h.pool.Exec(t.Context(), `UPDATE movie_match_queue SET state = 'parked', parked_at = NOW()
		WHERE media_folder_id = $1 AND failure_kind = 'candidate_rejected'`, folder.ID)
	if err != nil || tag.RowsAffected() != 2 {
		t.Fatalf("parking rejected movie: rows=%d err=%v", tag.RowsAffected(), err)
	}
	h.ingest(t, folder)
	if n := searches() - before; n != 0 {
		t.Fatalf("unchanged parked movie made %d extra remote searches", n)
	}
	nfoFile := strings.TrimSuffix(file, ".mkv") + ".nfo"
	if err := os.WriteFile(nfoFile, []byte(`<movie><title>Lake City</title><year>2011</year><uniqueid type="tmdb" default="true">9990102</uniqueid></movie>`), 0o600); err != nil {
		t.Fatal(err)
	}
	otherNFO := strings.TrimSuffix(other, ".mkv") + ".nfo"
	if err := os.WriteFile(otherNFO, []byte(`<movie><title>Cedar Moon</title><year>2013</year><uniqueid type="tmdb" default="true">9990201</uniqueid></movie>`), 0o600); err != nil {
		t.Fatal(err)
	}
	before = searches()
	h.ingest(t, folder)
	h.expectMatched(t, file, second)
	if got := searches() - before; got != 2 {
		t.Fatalf("got %d searches for two changed movies, want one each", got)
	}
	if got := h.itemOf(t, other); got.status != "unmatched" {
		t.Fatalf("provider outage should leave the second movie unmatched, got %+v", got)
	}
}

func TestFirstScanAttachesTrailerAfterMovieMatchDB(t *testing.T) {
	h := newMovieIngestHarness(t, false, &stubTMDB{movies: []catalogMovie{batman}})
	folder := h.movieLibrary(t, t.TempDir())
	dir := filepath.Join(folder.Paths[0], taggedName(batman))
	movie := writeMovieFile(t, dir, taggedName(batman)+".mkv")
	writeMovieFile(t, filepath.Join(dir, "Trailers"), "First Look.mkv")
	extras := catalog.NewExtraRepository(h.pool)
	for _, step := range []string{"first scan", "rescan"} {
		h.ingest(t, folder)
		item := h.expectMatched(t, movie, batman)
		got, err := extras.ListWithFilesByParentID(t.Context(), item.contentID)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].Kind != models.ExtraKindTrailer {
			t.Fatalf("%s: got %+v, want one trailer", step, got)
		}
	}
}

// The matcher skips an episode filed inside a movie folder and leaves it
// unlinked for good, so it must not hold back the folder's extras.
func TestStrayEpisodeLeavesFolderExtraToMovieDB(t *testing.T) {
	h := newMovieIngestHarness(t, false, &stubTMDB{movies: []catalogMovie{batman}})
	folder := h.movieLibrary(t, t.TempDir())
	dir := filepath.Join(folder.Paths[0], "Batman (1943)")
	movie := writeMovieFile(t, dir, "Batman (1943).mkv")
	writeMovieFile(t, filepath.Join(dir, "Season 01"), "Batman S01E01.mkv")
	writeMovieFile(t, filepath.Join(dir, "Extras"), "Featurette.mkv")
	extras := catalog.NewExtraRepository(h.pool)
	for _, step := range []string{"first scan", "rescan"} {
		h.ingest(t, folder)
		item := h.expectMatched(t, movie, batman)
		got, err := extras.ListWithFilesByParentID(t.Context(), item.contentID)
		if err != nil || len(got) != 1 || got[0].Title != "Featurette" {
			t.Fatalf("%s: got %+v, %v; want the featurette", step, got, err)
		}
	}
}

// When the stray episodes' jobs run after the movie's, the movie's job leaves
// the folder extra to them. Skipping the first episode records its root,
// which retires the other episode's job too, so the first must hand the
// extra to the movie instead of dropping it until the next scan, even when a
// rerun was requested for it.
func TestSkippedEpisodeHandsFolderExtraToMovieDB(t *testing.T) {
	for _, rerun := range []bool{false, true} {
		t.Run(fmt.Sprintf("rerun requested %v", rerun), func(t *testing.T) { checkSkippedEpisodeHandOff(t, rerun) })
	}
}

func checkSkippedEpisodeHandOff(t *testing.T, rerun bool) {
	h := newIngestHarness(t, &stubTMDB{movies: []catalogMovie{batman}})
	folder := h.movieLibrary(t, t.TempDir())
	dir := filepath.Join(folder.Paths[0], "Batman (1943)")
	movie := writeMovieFile(t, dir, "Batman (1943).mkv")
	season := filepath.Join(dir, "Season 01")
	writeMovieFile(t, season, "Batman S01E01.mkv")
	writeMovieFile(t, season, "Batman S01E02.mkv")
	writeMovieFile(t, filepath.Join(dir, "Extras"), "Featurette.mkv")
	ctx := t.Context()
	result, err := h.scan.ScanFolder(ctx, folder)
	if err != nil {
		t.Fatal(err)
	}
	delay := func(interval string) {
		t.Helper()
		if _, err := h.pool.Exec(ctx, `UPDATE movie_match_queue SET available_at = NOW() + $2::interval, rerun_requested = $3
			WHERE media_file_id IN (SELECT id FROM media_files WHERE file_path LIKE $1 || '/%')`, season, interval, rerun); err != nil {
			t.Fatal(err)
		}
	}
	delay("1 hour")
	if err := h.scan.RetryDeferredExtras(ctx, folder, result); err != nil {
		t.Fatal(err)
	}
	files := scanner.NewFileRepository(h.pool)
	queue := metadata.NewMovieMatchQueueRepository(h.pool, files)
	worker := metadata.NewMatchWorker(h.service, files, 1, 1, time.Hour)
	worker.SetMovieFileClaimer(queue)
	queue.SetExtraAttacher(worker.MovieExtraAttacher(h.scan.AttachMovieExtras))
	var item fileItem
	for _, step := range []string{"movie", "episode"} {
		jobs, err := queue.ClaimByFolderAndPathPrefix(ctx, folder.ID, dir, 1, time.Time{})
		if err != nil || len(jobs) != 1 {
			t.Fatalf("%s: claim: %v, %v", step, jobs, err)
		}
		if !worker.ProcessMovieClaimForTest(ctx, jobs[0]) {
			t.Fatalf("%s: job was not processed", step)
		}
		item = h.expectMatched(t, movie, batman)
		delay("0")
	}
	got, err := catalog.NewExtraRepository(h.pool).ListWithFilesByParentID(ctx, item.contentID)
	if err != nil || len(got) != 1 || got[0].Title != "Featurette" {
		t.Fatalf("after the skipped episode: got %+v, %v; want the featurette", got, err)
	}
}

// Hold a real claim until ingest has exhausted its retries. Releasing it
// then models a slow pre-link lookup without depending on wall time.
type heldMovieClaim struct {
	*metadata.MovieMatchQueueRepository
	job models.MovieMatchJob
}

func (q *heldMovieClaim) Claim(context.Context, int) ([]models.MovieMatchJob, error) {
	return []models.MovieMatchJob{q.job}, nil
}

func checkLateMovieVersion(t *testing.T) {
	h := newIngestHarness(t, &stubTMDB{movies: []catalogMovie{batman}})
	folder := h.movieLibrary(t, t.TempDir())
	dir, movie := writeLeasedMovieFixture(t, folder.Paths[0], "")
	writeMovieFile(t, dir, taggedName(batman)+"-trailer.mkv")
	ctx := t.Context()
	result, err := h.scan.ScanFolder(ctx, folder)
	if err != nil {
		t.Fatal(err)
	}
	files := scanner.NewFileRepository(h.pool)
	queue := metadata.NewMovieMatchQueueRepository(h.pool, files)
	jobs, err := queue.ClaimByFolderAndPathPrefix(ctx, folder.ID, dir, 1, time.Time{})
	if err != nil || len(jobs) != 1 {
		t.Fatalf("claim: %v, %v", jobs, err)
	}
	if err := h.scan.RetryDeferredExtras(ctx, folder, result); err != nil {
		t.Fatal(err)
	}
	late, err := files.Upsert(ctx, models.MediaFile{MediaFolderID: folder.ID, FilePath: writeMovieFile(t, dir, "Version.mkv")})
	if err != nil {
		t.Fatal(err)
	}
	// The scanner queues each new movie file as it writes it. Delay this job
	// so the version stays unlinked while it holds the folder trailer back.
	if err := queue.EnqueueMovieFile(ctx, late.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(ctx, "UPDATE movie_match_queue SET available_at = NOW() + interval '1 hour' WHERE media_file_id = $1", late.ID); err != nil {
		t.Fatal(err)
	}
	worker := metadata.NewMatchWorker(h.service, files, 1, 1, time.Hour)
	attach := worker.MovieExtraAttacher(h.scan.AttachMovieExtras)
	var successor models.MovieMatchJob
	queue.SetExtraAttacher(func(ctx context.Context, batch models.MovieExtraBatch) error {
		// Transfer the lease after the old worker has begun attachment.
		if _, err := h.pool.Exec(ctx, "UPDATE movie_match_queue SET available_at=NOW() WHERE media_file_id=$1", batch.FileID); err != nil {
			t.Fatal(err)
		}
		claimed, err := queue.ClaimByFolderAndPathPrefix(ctx, folder.ID, dir, 1, time.Time{})
		if err != nil || len(claimed) != 1 || claimed[0].File.ID != batch.FileID {
			t.Fatalf("reclaim attachment: %v, %v", claimed, err)
		}
		successor = claimed[0]
		return attach(ctx, batch)
	})
	worker.SetMovieFileClaimer(queue)
	if !worker.ProcessMovieClaimForTest(ctx, jobs[0]) {
		t.Fatal("late version match was not processed")
	}
	item := h.expectMatched(t, movie, batman)
	if got, err := catalog.NewExtraRepository(h.pool).ListWithFilesByParentID(ctx, item.contentID); err != nil || len(got) != 0 {
		t.Fatalf("superseded worker attached trailer: %v, %v", got, err)
	}
	queue.SetExtraAttacher(attach)
	if err := queue.Delete(ctx, successor.File.ID, successor.LeaseToken); err != nil {
		t.Fatal(err)
	}
	h.expectSingleTrailer(t, item.contentID)
	checkAttachmentError(t, queue, folder.ID)
	if err := files.UpdateContentID(ctx, late.ID, late.FilePath, item.contentID); err != nil {
		t.Fatal(err)
	}
	job := h.reclaimMovie(t, queue, dir, jobs[0])
	if err := queue.Delete(ctx, job.File.ID, job.LeaseToken); err != nil {
		t.Fatal(err)
	}
	got, err := catalog.NewExtraRepository(h.pool).ListWithFilesByParentID(ctx, item.contentID)
	if err != nil || len(got) != 2 {
		t.Fatalf("after version resolved: %v, %v", got, err)
	}
}

func TestFirstScanAttachesTrailerWithIndependentMovieLeaseDB(t *testing.T) {
	for _, phase := range []string{"before linking", "after linking", "during enrichment"} {
		t.Run("converted "+phase, func(t *testing.T) { checkConvertedTrailerClaim(t, phase) })
	}
	t.Run("no candidates", checkUnmatchedTrailer)
	t.Run("late version", checkLateMovieVersion)
	t.Run("exact file", func(t *testing.T) { checkExactTrailer(t, "match") })
	t.Run("pending stem among confirmed siblings", func(t *testing.T) { checkExactTrailer(t, "siblings") })
	t.Run("parked unmatched owner", func(t *testing.T) { checkExactTrailer(t, "retry") })
	t.Run("parked identify merge", func(t *testing.T) { checkExactTrailer(t, "identify") })
	t.Run("parked identify in place", func(t *testing.T) { checkExactTrailer(t, "in place") })
	t.Run("owner links during registration", func(t *testing.T) { checkFlatMovieTrailer(t, true, true) })
	t.Run("dotted siblings", func(t *testing.T) { checkFlatMovieTrailer(t, false, true) })
	t.Run("flat siblings", func(t *testing.T) { checkFlatMovieTrailer(t, false, false) })
	t.Run("owner already matched", func(t *testing.T) { checkFlatMovieTrailer(t, true, false) })
	for _, scenario := range []string{
		"slow match", "misplaced series", "rerun requested", "pending skeleton", "unmatched skeleton", "worker lost after linking", "new exact owner", "provider backoff", "attachment interrupted",
		"extra stat failed", "owner unavailable", "trailer offline", "directory offline", "symlink offline", "root quality suffix", "parked match", "parked attachment",
	} {
		t.Run(scenario, func(t *testing.T) { checkIndependentMovieLease(t, scenario) })
	}
}

func writeLeasedMovieFixture(t *testing.T, root, scenario string) (dir, movie string) {
	t.Helper()
	dir = filepath.Join(root, taggedName(batman))
	movieDir := dir
	trailer := filepath.Join(dir, "Trailers", "First Look.mkv")
	if scenario == "misplaced series" {
		dir = filepath.Join(root, "Show", "Season 01")
		writeMovieFile(t, filepath.Join(dir, "Trailers"), "Preview.mkv")
		return dir, writeMovieFile(t, dir, "Show S01E01.mkv")
	}
	if scenario == "pending skeleton" {
		trailer = filepath.Join(dir, taggedName(batman)+"-trailer.mkv")
	}
	if scenario == "worker lost after linking" {
		trailer = filepath.Join(dir, taggedName(batman)+"-trailer.mkv")
		movieDir = filepath.Join(dir, "1080p")
	}
	name := taggedName(batman)
	if scenario == "unmatched skeleton" {
		trailer = filepath.Join(dir, name+".trailer.mkv")
		name += ".1080p"
	}
	if scenario == "root quality suffix" || scenario == "new exact owner" {
		dir = root
		movieDir = dir
		trailer = filepath.Join(dir, name+"-trailer.mkv")
		name += ".1080p"
	}
	movie = writeMovieFile(t, movieDir, name+".mkv")
	writeMovieFile(t, filepath.Dir(trailer), filepath.Base(trailer))
	return dir, movie
}

func (h *ingestHarness) linkPendingMovie(t *testing.T, file *models.MediaFile) {
	t.Helper()
	ctx := t.Context()
	file.ContentID = fmt.Sprintf("provisional-%d", file.ID)
	if _, err := h.pool.Exec(ctx, "INSERT INTO media_items (content_id,type,title,status) VALUES ($1,'movie','Batman','pending')", file.ContentID); err != nil {
		t.Fatal(err)
	}
	if err := scanner.NewFileRepository(h.pool).UpdateContentID(ctx, file.ID, file.FilePath, file.ContentID); err != nil {
		t.Fatal(err)
	}
}

func (h *ingestHarness) prepareLeasedMovie(t *testing.T, queue *metadata.MovieMatchQueueRepository, job models.MovieMatchJob, scenario string) {
	t.Helper()
	ctx := t.Context()
	if scenario == "pending skeleton" || scenario == "unmatched skeleton" {
		h.linkPendingMovie(t, job.File)
		if scenario == "unmatched skeleton" {
			if _, err := h.pool.Exec(ctx, "UPDATE media_items SET status='unmatched' WHERE content_id=$1", job.File.ContentID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if scenario == "provider backoff" || scenario == "unmatched skeleton" {
		if err := queue.UpdateError(ctx, job.File.ID, job.LeaseToken, "transient failure"); err != nil {
			t.Fatal(err)
		}
	}
}

func checkIndependentMovieLease(t *testing.T, scenario string) {
	t.Helper()
	lostWorker := scenario == "worker lost after linking" || scenario == "new exact owner"
	h := newIngestHarness(t, &stubTMDB{movies: []catalogMovie{batman}})
	folder := h.movieLibrary(t, t.TempDir())
	rebind := scenario == "pending skeleton" || scenario == "unmatched skeleton"
	if rebind {
		writeMovieFile(t, filepath.Join(folder.Paths[0], "Original"), taggedName(batman)+".mkv")
		h.ingest(t, folder)
	}
	dir, movie := writeLeasedMovieFixture(t, folder.Paths[0], scenario)
	ctx := t.Context()
	result, err := h.scan.ScanFolder(ctx, folder)
	if err != nil {
		t.Fatal(err)
	}
	files := scanner.NewFileRepository(h.pool)
	queue := metadata.NewMovieMatchQueueRepository(h.pool, files)
	jobs, err := queue.ClaimByFolderAndPathPrefix(ctx, folder.ID, dir, 1, time.Time{})
	if err != nil || len(jobs) != 1 {
		t.Fatalf("claim movie: %v, %v", jobs, err)
	}
	worker := metadata.NewMatchWorker(h.service, files, 1, 1, time.Hour)
	worker.SetMovieFileClaimer(queue)
	if n, err := worker.ProcessAllByFolderAndPathPrefix(ctx, folder.ID, dir, time.Time{}); err != nil || n != 0 {
		t.Fatalf("scoped drain processed %d: %v", n, err)
	}

	h.prepareLeasedMovie(t, queue, jobs[0], scenario)
	if err := h.scan.RetryDeferredExtras(ctx, folder, result); err != nil {
		t.Fatal(err)
	}
	if scenario == "parked match" || scenario == "parked attachment" {
		h.checkParkedMovie(t, worker, queue, jobs[0], movie, scenario == "parked attachment")
		return
	}
	if scenario == "unmatched skeleton" {
		h.expectSingleTrailer(t, jobs[0].File.ContentID)
	}
	if scenario == "provider backoff" || scenario == "unmatched skeleton" {
		if early, err := queue.ClaimByFolderAndPathPrefix(ctx, folder.ID, dir, 1, time.Time{}); err != nil || len(early) != 0 {
			t.Fatalf("claim during backoff: %v, %v", early, err)
		}
		jobs[0] = h.reclaimMovie(t, queue, dir, jobs[0])
	}
	if lostWorker {
		// The first worker linked the movie but stopped before acknowledging
		// the job. A queue sync must leave the pending attachment recoverable.
		worker.ProcessFile(ctx, jobs[0].File)
		h.expectMatched(t, movie, batman)
		jobs[0] = h.reclaimMovie(t, queue, dir, jobs[0])
	}
	independent := scanner.NewScanner(files, "", nil, 1, false, 0)
	switch scenario {
	case "provider backoff", "attachment interrupted", "extra stat failed", "owner unavailable", "trailer offline", "directory offline", "symlink offline":
		queue.SetExtraAttacher(failedExtraAttachment(t, worker.MovieExtraAttacher(independent.AttachMovieExtras), dir, scenario))
		worker.SetMovieFileClaimer(queue)
		if !worker.ProcessMovieClaimForTest(ctx, jobs[0]) {
			t.Fatal("movie match was not processed")
		}
		item := h.expectMatched(t, movie, batman)
		checkAttachmentError(t, queue, folder.ID)
		if scenario == "directory offline" {
			h.expectSingleTrailer(t, item.contentID)
		}
		jobs[0] = h.reclaimMovie(t, queue, dir, jobs[0])
	}
	if !rebind && jobs[0].File.ContentID != "" && !jobs[0].ExtrasOnly {
		t.Fatal("reclaimed a matched movie for enrichment instead of attachment")
	}
	queue.SetExtraAttacher(worker.MovieExtraAttacher(independent.AttachMovieExtras))
	worker.SetMovieFileClaimer(&heldMovieClaim{queue, jobs[0]})
	h.checkTrailerAfterClaim(t, worker, queue, jobs[0], folder, movie, dir, scenario)
}

func (h *ingestHarness) checkTrailerAfterClaim(t *testing.T, worker *metadata.MatchWorker, queue *metadata.MovieMatchQueueRepository, job models.MovieMatchJob, folder *models.MediaFolder, movie, dir, scenario string) {
	t.Helper()
	ctx := t.Context()
	if scenario == "rerun requested" {
		if n, err := queue.RetryNowByFolder(ctx, folder.ID); err != nil || n != 1 {
			t.Fatalf("request rerun: %d, %v", n, err)
		}
	}
	if scenario == "new exact owner" {
		h.checkNewOwner(t, worker, queue, job, folder, dir)
		return
	}
	if n, err := worker.ProcessBatch(ctx); err != nil || n != 1 {
		t.Fatalf("independent match processed %d: %v", n, err)
	}
	if scenario == "misplaced series" {
		if n := movieQueueCounts(t, queue, folder.ID); n != (metadata.MatchQueueStateCounts{}) {
			t.Fatalf("skipped series left %d pending and %d parked movies", n.Pending, n.Parked)
		}
		return
	}
	item := h.expectMatched(t, movie, batman)
	h.expectSingleTrailer(t, item.contentID)
	if scenario == "rerun requested" {
		next, err := queue.ClaimByFolderAndPathPrefix(ctx, folder.ID, dir, 1, time.Time{})
		if err != nil || len(next) != 1 || next[0].File.ID != job.File.ID || !next[0].RerunRequested || next[0].ExtrasOnly {
			t.Fatalf("expected immediate metadata rerun for file %d, got %+v, %v", job.File.ID, next, err)
		}
		return
	}
	if n := movieQueueCounts(t, queue, folder.ID); n.Pending != 0 {
		t.Fatalf("queue after match: %+v", n)
	}
}

func (h *ingestHarness) checkNewOwner(t *testing.T, worker *metadata.MatchWorker, queue *metadata.MovieMatchQueueRepository, job models.MovieMatchJob, folder *models.MediaFolder, dir string) {
	ctx := t.Context()
	id := fmt.Sprintf("exact-%d", folder.ID)
	if _, err := h.pool.Exec(ctx, "INSERT INTO media_items (content_id,type,title,status) VALUES ($1,'movie','Exact','matched')", id); err != nil {
		t.Fatal(err)
	}
	path := writeMovieFile(t, dir, taggedName(batman)+".mkv")
	if _, err := scanner.NewFileRepository(h.pool).Upsert(ctx, models.MediaFile{MediaFolderID: folder.ID, FilePath: path, ContentID: id}); err != nil {
		t.Fatal(err)
	}
	// A previous scan assigned the trailer to a third movie that still exists.
	former := fmt.Sprintf("former-%d", folder.ID)
	if _, err := h.pool.Exec(ctx, "INSERT INTO media_items (content_id,type,title,status) VALUES ($1,'movie','Former','matched')", former); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := h.pool.Exec(context.Background(), "DELETE FROM media_items WHERE content_id=$1", former); err != nil {
			t.Errorf("clean up former owner: %v", err)
		}
	})
	trailer := filepath.Join(dir, taggedName(batman)+"-trailer.mkv")
	if _, err := catalog.NewExtraRepository(h.pool).Upsert(ctx, models.MediaExtra{
		ContentID: contentid.ForLocal(trailer), ParentID: former, Kind: models.ExtraKindTrailer, Title: "Trailer",
	}); err != nil {
		t.Fatal(err)
	}
	// Stop after the move commits, before the worker publishes either owner.
	parents, err := h.scan.AttachMovieExtras(ctx, models.MovieExtraBatch{
		FileID: job.File.ID, FolderID: folder.ID, LeaseToken: job.LeaseToken, Paths: []string{trailer},
	})
	if _, ok := parents[former]; !ok || err != nil {
		t.Fatalf("move: %v, %v", parents, err)
	}
	h.expectSingleTrailer(t, id)
	worker.SetMovieFileClaimer(&heldMovieClaim{queue, h.reclaimMovie(t, queue, dir, job)})
	hub := notifications.NewHub("test", nil)
	worker.SetRealtimeHub(hub)
	events, stop := hub.Subscribe()
	n, err := worker.ProcessBatch(ctx)
	stop()
	if err != nil || n != 1 {
		t.Fatalf("attachment: %d, %v", n, err)
	}
	h.expectSingleTrailer(t, id)
	// The first worker stopped after linking Batman. Recovery must announce
	// that match as well as the new movie that received the trailer.
	changed := make(map[string]int)
	for event := range events {
		if event.Type == notifications.TypeCatalogItemChanged {
			changed[event.ContentID]++
		}
	}
	recovered := "movie-tmdb-" + batman.tmdb
	if len(changed) != 3 || changed[former] != 1 || changed[recovered] != 1 || changed[id] != 1 {
		t.Fatalf("changed %v, want %s, %s and %s once each", changed, recovered, id, former)
	}
}

func checkAttachmentError(t *testing.T, queue *metadata.MovieMatchQueueRepository, folderID int) {
	t.Helper()
	rows, _, err := queue.ListByFolder(t.Context(), folderID, 1, 0)
	if err != nil || len(rows) != 1 {
		t.Fatalf("attachment queue: %v, %v", rows, err)
	}
	row := rows[0]
	if row.LastError == "" || row.FailureKind != "" || strings.Contains(string(row.FailureDetail), "transient failure") {
		t.Fatalf("stale match failure: %s %s %s", row.LastError, row.FailureKind, row.FailureDetail)
	}
}

func (h *ingestHarness) expectSingleTrailer(t *testing.T, id string) {
	t.Helper()
	got, err := catalog.NewExtraRepository(h.pool).ListWithFilesByParentID(t.Context(), id)
	if err != nil || len(got) != 1 || got[0].Kind != models.ExtraKindTrailer {
		t.Fatalf("first scan with leased movie: got %+v, %v", got, err)
	}
}

func failedExtraAttachment(t *testing.T, attach func(context.Context, models.MovieExtraBatch) error, dir, scenario string) func(context.Context, models.MovieExtraBatch) error {
	t.Helper()
	return func(ctx context.Context, batch models.MovieExtraBatch) error {
		if scenario == "directory offline" {
			link := filepath.Join(dir, "Extras")
			if err := os.Symlink(link+".missing", link); err != nil {
				t.Fatal(err)
			}
			batch.Paths = []string{filepath.Join(link, "Other.mkv"), batch.Paths[0]}
			return attach(ctx, batch)
		}
		if scenario == "trailer offline" {
			link := filepath.Join(filepath.Dir(batch.Paths[0]), "Offline.mkv")
			if err := os.Symlink(link+".missing", link); err != nil {
				t.Fatal(err)
			}
			batch.Paths = []string{link}
			return attach(ctx, batch)
		}
		if scenario == "symlink offline" {
			offline := filepath.Join(dir, "offline")
			if err := os.Mkdir(offline, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(offline, "missing"), filepath.Join(offline, "Film.mkv")); err != nil {
				t.Fatal(err)
			}
			batch.Paths = []string{filepath.Join(offline, "Trailers", "First Look.mkv")}
			return attach(ctx, batch)
		}
		if scenario == "owner unavailable" {
			batch.Paths = []string{filepath.Join(dir, "offline", "Trailers", "First Look.mkv")}
			return attach(ctx, batch)
		}
		if scenario == "extra stat failed" {
			batch.Paths = []string{filepath.Join(filepath.Dir(batch.Paths[0]), strings.Repeat("x", 256)+".mkv")}
			return attach(ctx, batch)
		}
		return context.Canceled
	}
}

func (h *ingestHarness) checkParkedMovie(t *testing.T, worker *metadata.MatchWorker, queue *metadata.MovieMatchQueueRepository, job models.MovieMatchJob, movie string, attachment bool) {
	t.Helper()
	ctx := t.Context()
	id := job.File.MediaFolderID
	queue.SetExtraAttacher(func(context.Context, models.MovieExtraBatch) error { return context.Canceled })
	for attempt := range 3 {
		if attempt > 0 {
			job = h.reclaimMovie(t, queue, filepath.Dir(movie), job)
		}
		if attachment {
			worker.SetMovieFileClaimer(&heldMovieClaim{queue, job})
			if n, err := worker.ProcessBatch(ctx); err != nil || n != 1 {
				t.Fatalf("attachment attempt processed %d: %v", n, err)
			}
		} else if err := queue.UpdateFailure(ctx, job.File.ID, job.LeaseToken, metadata.MatchFailure{Kind: metadata.MatchOutcomeCandidateRejected}); err != nil {
			t.Fatal(err)
		}
	}
	if n := movieQueueCounts(t, queue, id); n.Parked != 1 {
		t.Fatalf("queue after three failures: %+v", n)
	}
	if !attachment {
		// Identify the movie outside the queue after matching has parked.
		worker.ProcessFile(ctx, job.File)
	}
	h.expectMatched(t, movie, batman)
	if err := queue.SyncForFolder(ctx, id); err != nil {
		t.Fatal(err)
	}
	want := metadata.MatchQueueStateCounts{Pending: 1}
	if attachment {
		want = metadata.MatchQueueStateCounts{Parked: 1}
	}
	if n := movieQueueCounts(t, queue, id); n != want {
		t.Fatalf("queue after sync: %+v, want %+v", n, want)
	}
	if _, err := queue.RetryNowByFolder(ctx, id); err != nil {
		t.Fatal(err)
	}
	jobs, err := queue.ClaimByFolderAndPathPrefix(ctx, id, filepath.Dir(movie), 1, time.Time{})
	if err != nil || len(jobs) != 1 || !jobs[0].ExtrasOnly {
		t.Fatalf("retry parked attachment: %v, %v", jobs, err)
	}
	// A renamed trailer must not keep an already matched movie parked.
	trailer := filepath.Join(filepath.Dir(movie), "Trailers", "First Look.mkv")
	if err := os.Rename(trailer, trailer+".old"); err != nil {
		t.Fatal(err)
	}
	queue.SetExtraAttacher(worker.MovieExtraAttacher(h.scan.AttachMovieExtras))
	if err := queue.Delete(ctx, job.File.ID, jobs[0].LeaseToken); err != nil {
		t.Fatal(err)
	}
	if n := movieQueueCounts(t, queue, id); n != (metadata.MatchQueueStateCounts{}) {
		t.Fatalf("queue after trailer rename: %+v", n)
	}
}

func (h *ingestHarness) reclaimMovie(t *testing.T, queue *metadata.MovieMatchQueueRepository, dir string, stale models.MovieMatchJob) models.MovieMatchJob {
	t.Helper()
	ctx := t.Context()
	if _, err := h.pool.Exec(ctx, "UPDATE movie_match_queue SET available_at = NOW() WHERE media_file_id = $1", stale.File.ID); err != nil {
		t.Fatal(err)
	}
	if err := queue.SyncForFolder(ctx, stale.File.MediaFolderID); err != nil {
		t.Fatal(err)
	}
	jobs, err := queue.ClaimByFolderAndPathPrefix(ctx, stale.File.MediaFolderID, dir, 1, time.Time{})
	if err != nil || len(jobs) != 1 {
		t.Fatalf("reclaim pending attachment: %v, %v", jobs, err)
	}
	if err := queue.Delete(ctx, stale.File.ID, stale.LeaseToken); err != nil {
		t.Fatal(err)
	}
	return jobs[0]
}

type matchDuringRegistration struct {
	*metadata.MovieMatchQueueRepository
	finish func()
}

func (q matchDuringRegistration) DeferMovieExtras(ctx context.Context, folderID int, assign func([]string) map[string][]string) (map[string]bool, error) {
	return q.MovieMatchQueueRepository.DeferMovieExtras(ctx, folderID, func(files []string) map[string][]string {
		paths := assign(files)
		q.finish()
		return paths
	})
}

func checkFlatMovieTrailer(t *testing.T, ownerReady, dotted bool) {
	h := newIngestHarness(t, &stubTMDB{movies: []catalogMovie{batman, monk}})
	folder := h.movieLibrary(t, t.TempDir())
	dir := filepath.Join(folder.Paths[0], "Collection")
	title, sibling := taggedName(batman), taggedName(monk)
	if dotted {
		title = "Batman"
		sibling = title + "." + sibling
	}
	owner := writeMovieFile(t, dir, title+".mkv")
	other := writeMovieFile(t, dir, sibling+".mkv")
	writeMovieFile(t, dir, title+"-trailer.mkv")
	writeMovieFile(t, filepath.Join(dir, "Trailers"), "Teaser.mkv")
	ctx := t.Context()
	result, err := h.scan.ScanFolder(ctx, folder)
	if err != nil {
		t.Fatal(err)
	}
	files := scanner.NewFileRepository(h.pool)
	queue := metadata.NewMovieMatchQueueRepository(h.pool, files)
	var jobs []models.MovieMatchJob
	for range 2 {
		claim, err := queue.ClaimByFolderAndPathPrefix(ctx, folder.ID, dir, 1, time.Time{})
		if err != nil || len(claim) != 1 {
			t.Fatalf("claim %v %v", claim, err)
		}
		jobs = append(jobs, claim[0])
	}
	if jobs[0].File.FilePath == owner {
		jobs[0], jobs[1] = jobs[1], jobs[0]
	}
	worker := metadata.NewMatchWorker(h.service, files, 1, 1, time.Hour)
	queue.SetExtraAttacher(worker.MovieExtraAttacher(h.scan.AttachMovieExtras))
	finishOwner := func() {
		worker.SetMovieFileClaimer(&heldMovieClaim{queue, jobs[1]})
		if n, err := worker.ProcessBatch(ctx); err != nil || n != 1 {
			t.Fatalf("match owner %d %v", n, err)
		}
	}
	if ownerReady && dotted {
		h.scan.SetMovieQueueSyncer(matchDuringRegistration{queue, finishOwner})
	} else if ownerReady {
		finishOwner()
	}
	if err := h.scan.RetryDeferredExtras(ctx, folder, result); err != nil {
		t.Fatal(err)
	}
	if ownerReady {
		item := h.itemOf(t, owner)
		got, err := catalog.NewExtraRepository(h.pool).ListWithFilesByParentID(ctx, item.contentID)
		if err != nil || len(got) != 1 || got[0].Title == "Teaser" {
			t.Fatalf("already matched owner: %v, %v", got, err)
		}
		return
	}
	for i, job := range jobs {
		worker.SetMovieFileClaimer(&heldMovieClaim{queue, job})
		if n, err := worker.ProcessBatch(ctx); err != nil || n != 1 {
			t.Fatalf("process %d %v", n, err)
		}
		item := h.itemOf(t, []string{other, owner}[i])
		got, err := catalog.NewExtraRepository(h.pool).ListWithFilesByParentID(ctx, item.contentID)
		if err != nil || len(got) != i || (i == 1 && got[0].Title == "Teaser") {
			t.Fatalf("movie %s got %d extras want %d: %v", item.contentID, len(got), i, err)
		}
	}
	// The first job waited for its sibling. Once both owners are known,
	// neither movie can claim the shared teaser.
	for range 2 {
		if _, err := h.pool.Exec(ctx, "UPDATE movie_match_queue SET available_at = NOW() WHERE media_folder_id = $1", folder.ID); err != nil {
			t.Fatal(err)
		}
		worker.SetMovieFileClaimer(queue)
		if _, err := worker.ProcessAllByFolderAndPathPrefix(ctx, folder.ID, dir, time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	if n := movieQueueCounts(t, queue, folder.ID); n != (metadata.MatchQueueStateCounts{}) {
		t.Fatalf("ambiguous teaser left %d pending and %d parked movies", n.Pending, n.Parked)
	}
}

func (h *ingestHarness) parkTrailerOwner(t *testing.T, queue *metadata.MovieMatchQueueRepository, job models.MovieMatchJob, root string) {
	t.Helper()
	ctx := t.Context()
	if _, err := h.pool.Exec(ctx, "UPDATE media_items SET status='unmatched' WHERE content_id=$1", job.File.ContentID); err != nil {
		t.Fatal(err)
	}
	for attempt := range 3 {
		if attempt > 0 {
			job = h.reclaimMovie(t, queue, root, job)
		}
		if err := queue.UpdateFailure(ctx, job.File.ID, job.LeaseToken, metadata.MatchFailure{Kind: metadata.MatchOutcomeCandidateRejected}); err != nil {
			t.Fatal(err)
		}
	}
	if n := movieQueueCounts(t, queue, job.File.MediaFolderID); n.Parked != 1 {
		t.Fatalf("movie queue: %+v", n)
	}
}

func checkExactTrailer(t *testing.T, action string) {
	parked := action == "retry" || action == "identify" || action == "in place"
	ctx := t.Context()
	h := newIngestHarness(t, &stubTMDB{movies: []catalogMovie{batman, monk, bataan}})
	root := t.TempDir()
	folder := h.movieLibrary(t, root)
	if parked && action != "in place" {
		// Retrying the provisional movie will merge it into this existing item.
		writeMovieFile(t, filepath.Join(root, "Original"), taggedName(batman)+".mkv")
		h.ingest(t, folder)
	}
	if action == "siblings" {
		root = filepath.Join(root, "Collection")
		writeMovieFile(t, root, taggedName(monk)+".mkv")
		writeMovieFile(t, root, taggedName(bataan)+".mkv")
		h.ingest(t, folder)
	}
	movie := writeMovieFile(t, root, taggedName(batman)+".mkv")
	if _, err := h.scan.ScanFolder(ctx, folder); err != nil {
		t.Fatal(err)
	}
	files := scanner.NewFileRepository(h.pool)
	queue := metadata.NewMovieMatchQueueRepository(h.pool, files)
	jobs, err := queue.ClaimByFolderAndPathPrefix(ctx, folder.ID, root, 1, time.Time{})
	if err != nil || len(jobs) != 1 {
		t.Fatalf("claim movie: %v, %v", jobs, err)
	}
	job := jobs[0]
	h.linkPendingMovie(t, job.File)
	if parked {
		h.parkTrailerOwner(t, queue, job, root)
	}
	trailer := writeMovieFile(t, root, taggedName(batman)+"-trailer.mkv")
	if err := h.scan.ScanFile(ctx, trailer, folder); err != nil {
		t.Fatal(err)
	}
	worker := metadata.NewMatchWorker(h.service, files, 1, 1, time.Hour)
	if parked {
		h.expectSingleTrailer(t, job.File.ContentID)
	}
	if action == "in place" {
		h.checkParkedTrailerInPlace(t, queue, job.File)
		return
	}
	if action == "identify" {
		h.identifyParkedMovie(t, queue, job.File, trailer)
	}
	if parked {
		if n, err := queue.RetryNowByFolder(ctx, folder.ID); err != nil || n < 1 {
			t.Fatalf("retry parked movie: %d, %v", n, err)
		}
		// The merge also made the clip a primary file until reattachment.
		// Claim both rows and check the movie independently of queue order.
		jobs, err = queue.ClaimByFolderAndPathPrefix(ctx, folder.ID, root, 2, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(jobs, func(claim models.MovieMatchJob) bool { return claim.File.ID == job.File.ID })
		if i < 0 || jobs[i].ExtrasOnly != (action == "identify") {
			t.Fatalf("claim after %s: %+v", action, jobs)
		}
		job = jobs[i]
	}
	queue.SetExtraAttacher(worker.MovieExtraAttacher(h.scan.AttachMovieExtras))
	worker.SetMovieFileClaimer(&heldMovieClaim{queue, job})
	if n, err := worker.ProcessBatch(ctx); err != nil || n != 1 {
		t.Fatalf("match movie: %d, %v", n, err)
	}
	if parked {
		item := h.expectMatched(t, movie, batman)
		h.expectSingleTrailer(t, item.contentID)
		if n := movieQueueCounts(t, queue, folder.ID); n != (metadata.MatchQueueStateCounts{}) {
			t.Fatalf("remaining jobs: %d pending %d parked", n.Pending, n.Parked)
		}
		return
	}
	if item := h.itemOf(t, movie); item.status != "matched" || item.contentID != job.File.ContentID {
		t.Fatalf("expected confirmed skeleton, got %+v", item)
	}
	h.expectSingleTrailer(t, job.File.ContentID)
}

func (h *ingestHarness) identifyParkedMovie(t *testing.T, queue *metadata.MovieMatchQueueRepository, file *models.MediaFile, trailer string) {
	t.Helper()
	ctx := t.Context()
	// Match outside the queue, then sync as the admin retry action does.
	if _, err := h.service.Process(ctx, metadata.ProcessRequest{
		ContentID: file.ContentID, Mode: metadata.ModeIdentify, Language: "en",
		ProviderIDs: map[string]string{"tmdb": batman.tmdb},
	}); err != nil {
		t.Fatal(err)
	}
	if item := h.expectMatched(t, file.FilePath, batman); item.contentID == file.ContentID {
		t.Fatal("expected a merge into the existing movie")
	}
	var removed bool
	if err := h.pool.QueryRow(ctx, `SELECT NOT EXISTS(SELECT FROM media_items WHERE content_id=$1)
			AND NOT EXISTS(SELECT FROM media_extras WHERE content_id=$2)
			AND EXISTS(SELECT FROM media_files WHERE file_path=$3 AND extra_id IS NULL)`, file.ContentID, contentid.ForLocal(trailer), trailer).Scan(&removed); err != nil || !removed {
		t.Fatalf("expected Identify to remove provisional movie, trailer and link: %v", err)
	}
	if err := queue.SyncForFolder(ctx, file.MediaFolderID); err != nil {
		t.Fatal(err)
	}
}

func (h *ingestHarness) checkParkedTrailerInPlace(t *testing.T, queue *metadata.MovieMatchQueueRepository, file *models.MediaFile) {
	t.Helper()
	ctx := t.Context()
	// Completing the match without changing owners needs no reattachment.
	if _, err := h.pool.Exec(ctx, "UPDATE media_items SET status='matched' WHERE content_id=$1", file.ContentID); err != nil {
		t.Fatal(err)
	}
	if err := queue.SyncForFolder(ctx, file.MediaFolderID); err != nil {
		t.Fatal(err)
	}
	if n := movieQueueCounts(t, queue, file.MediaFolderID); n != (metadata.MatchQueueStateCounts{}) {
		t.Fatalf("already attached trailer left jobs: %+v", n)
	}
}

type convertingProvider struct {
	*stubTMDB
	convert func()
}

func (p *convertingProvider) GetMetadata(ctx context.Context, req metadata.MetadataRequest) (*metadata.MetadataResult, error) {
	result, err := p.stubTMDB.GetMetadata(ctx, req)
	if p.convert != nil && result != nil && result.HasMetadata {
		convert := p.convert
		p.convert = nil
		convert()
	}
	return result, err
}

type convertingFiles struct {
	*scanner.FileRepository
	clipID  int
	convert func()
}

func (f *convertingFiles) UpdateContentID(ctx context.Context, id int, path, contentID string) error {
	err := f.FileRepository.UpdateContentID(ctx, id, path, contentID)
	if err == nil && id == f.clipID {
		f.convert()
	}
	return err
}

func checkConvertedTrailerClaim(t *testing.T, phase string) {
	ctx := t.Context()
	provider := &convertingProvider{stubTMDB: &stubTMDB{movies: []catalogMovie{batman, bataan}}}
	h := newMovieIngestHarness(t, false, provider)
	root := t.TempDir()
	folder := h.movieLibrary(t, root)
	dir := filepath.Join(root, taggedName(batman))
	path := writeMovieFile(t, filepath.Join(dir, "Trailers"), taggedName(bataan)+".mkv")
	files := scanner.NewFileRepository(h.pool)
	queue := metadata.NewMovieMatchQueueRepository(h.pool, files)
	// A scan indexed the clip as a primary before the movie arrived.
	clip, err := files.Upsert(ctx, models.MediaFile{MediaFolderID: folder.ID, FilePath: path, FileSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.EnqueueMovieFile(ctx, clip.ID); err != nil {
		t.Fatal(err)
	}
	jobs, err := queue.ClaimByFolderAndPathPrefix(ctx, folder.ID, dir, 1, time.Time{})
	if err != nil || len(jobs) != 1 {
		t.Fatalf("claim trailer: %v, %v", jobs, err)
	}
	var owner, former string
	convert := func() {
		if phase == "during enrichment" {
			former = h.itemOf(t, path).contentID
			if former == "" {
				t.Fatal("provider called before the skeleton was linked")
			}
		}
		movie := writeMovieFile(t, dir, taggedName(batman)+".mkv")
		h.ingest(t, folder)
		owner = h.expectMatched(t, movie, batman).contentID
		h.expectSingleTrailer(t, owner)
	}
	var otherFolder int
	switch phase {
	case "after linking":
		other := h.movieLibrary(t, t.TempDir())
		copyPath := writeMovieFile(t, other.Paths[0], taggedName(bataan)+".mkv")
		h.ingest(t, other)
		h.expectMatched(t, copyPath, bataan)
		otherFolder = other.ID
		metadata.SetFileContentUpdaterForTest(h.service, &convertingFiles{files, clip.ID, convert})
	case "during enrichment":
		provider.convert = convert
	default:
		convert()
	}
	worker := metadata.NewMatchWorker(h.service, files, 1, 1, time.Hour)
	worker.SetMovieFileClaimer(queue)
	worker.ProcessMovieClaimForTest(ctx, jobs[0])
	if owner == "" {
		t.Fatal("conversion never ran")
	}
	current, err := files.GetByPath(ctx, path)
	if err != nil || current.ExtraID == "" || current.ContentID != "" {
		t.Fatalf("former claim restored primary link: %+v, %v", current, err)
	}
	if former != "" {
		var exists bool
		if err := h.pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM media_items WHERE content_id=$1)", former).Scan(&exists); err != nil || exists {
			t.Fatalf("former claim recreated the standalone item: %v, %v", exists, err)
		}
	}
	if otherFolder != 0 {
		var present bool
		if err := h.pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM media_item_libraries WHERE content_id=$1 AND media_folder_id=$2)", "movie-tmdb-"+bataan.tmdb, otherFolder).Scan(&present); err != nil || !present {
			t.Fatalf("original library lost its movie: %v", err)
		}
	}
	var other int
	if err := h.pool.QueryRow(ctx, "SELECT count(*) FROM media_item_libraries WHERE media_folder_id=$1 AND content_id<>$2", folder.ID, owner).Scan(&other); err != nil || other != 0 {
		t.Fatalf("former claim restored %d standalone movies: %v", other, err)
	}
	h.expectSingleTrailer(t, owner)
}

func checkUnmatchedTrailer(t *testing.T) {
	ctx := t.Context()
	provider := &stubTMDB{movies: []catalogMovie{batman}}
	h := newIngestHarness(t, provider)
	folder := h.movieLibrary(t, t.TempDir())
	original := writeMovieFile(t, filepath.Join(folder.Paths[0], "Original"), taggedName(batman)+".mkv")
	h.ingest(t, folder)
	owner := h.expectMatched(t, original, batman)
	dir := filepath.Join(folder.Paths[0], "Batman (1943)")
	movie := writeMovieFile(t, dir, "Batman (1943).mkv")
	trailer := writeMovieFile(t, filepath.Join(dir, "Trailers"), "First Look.mkv")
	result, err := h.scan.ScanFolder(ctx, folder)
	if err != nil {
		t.Fatal(err)
	}
	files := scanner.NewFileRepository(h.pool)
	queue := metadata.NewMovieMatchQueueRepository(h.pool, files)
	jobs, err := queue.ClaimByFolderAndPathPrefix(ctx, folder.ID, dir, 1, time.Time{})
	if err != nil || len(jobs) != 1 {
		t.Fatalf("claim movie: %v, %v", jobs, err)
	}
	if err := h.scan.RetryDeferredExtras(ctx, folder, result); err != nil {
		t.Fatal(err)
	}
	worker := metadata.NewMatchWorker(h.service, files, 1, 1, time.Hour)
	attach := worker.MovieExtraAttacher(h.scan.AttachMovieExtras)
	type attachment struct {
		batch models.MovieExtraBatch
		err   error
	}
	var attempts []attachment
	queue.SetExtraAttacher(func(ctx context.Context, batch models.MovieExtraBatch) error {
		err := attach(ctx, batch)
		attempts = append(attempts, attachment{batch, err})
		return err
	})
	process := func(job models.MovieMatchJob) {
		worker.SetMovieFileClaimer(&heldMovieClaim{queue, job})
		if _, err := worker.ProcessBatch(ctx); err != nil {
			t.Fatal(err)
		}
	}
	provider.movies = nil
	process(jobs[0])
	item := h.itemOf(t, movie)
	if item.status != "unmatched" || item.contentID == owner.contentID {
		t.Fatalf("expected unmatched version, got %+v", item)
	}
	h.expectSingleTrailer(t, item.contentID)
	// Both failed attempts release their leases. The older attachment
	// must still be fenced out while the newer one is waiting for retry.
	job := h.reclaimMovie(t, queue, dir, jobs[0])
	process(job)
	if len(attempts) != 2 {
		t.Fatalf("got %d attachments for two failed matches", len(attempts))
	}
	for i, attempt := range attempts {
		b := attempt.batch
		if attempt.err != nil || b.FileID != job.File.ID || b.FolderID != folder.ID || b.LeaseToken != "" ||
			len(b.Paths) != 1 || b.Paths[0] != trailer {
			t.Fatalf("attachment %d: %+v, %v", i+1, b, attempt.err)
		}
	}
	previous := attempts[0].batch
	if !attempts[1].batch.UpdatedAt.After(previous.UpdatedAt) {
		t.Fatalf("attachment timestamp did not advance: %v to %v", previous.UpdatedAt, attempts[1].batch.UpdatedAt)
	}
	if _, err := h.scan.AttachMovieExtras(ctx, previous); err == nil {
		t.Fatal("attachment from the previous failure was still accepted")
	}
	provider.movies = []catalogMovie{batman}
	process(h.reclaimMovie(t, queue, dir, job))
	h.expectMatched(t, movie, batman)
	h.expectSingleTrailer(t, owner.contentID)
}

func movieQueueCounts(t *testing.T, queue *metadata.MovieMatchQueueRepository, folderID int) metadata.MatchQueueStateCounts {
	t.Helper()
	counts, err := queue.CountStatesByFolders(t.Context(), []int{folderID})
	if err != nil {
		t.Fatalf("count movie queue: %v", err)
	}
	return counts[folderID]
}

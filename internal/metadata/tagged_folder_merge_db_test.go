package metadata_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/catalog/filesplit"
	"github.com/Silo-Server/silo-server/internal/catalog/reattribute"
	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/libraryingest"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/metadata/nfo"
	"github.com/Silo-Server/silo-server/internal/models"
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

func (p *stubTMDB) Slug() string       { return "tmdb" }
func (p *stubTMDB) Name() string       { return "The Movie Database" }
func (p *stubTMDB) ForTypes() []string { return []string{"movie"} }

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
	pool     *pgxpool.Pool
	folders  *catalog.FolderRepository
	executor *libraryingest.Executor
	service  *metadata.MetadataService
}

func newIngestHarness(t *testing.T, providers ...metadata.Provider) *ingestHarness {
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
	// Leave Process intact for tests that exercise its identity guards.
	if len(providers) > 0 {
		metadata.MatchWithProvidersForTest(service, "en", providers...)
	}

	movieQueue := metadata.NewMovieMatchQueueRepository(pool, files)
	worker := metadata.NewMatchWorker(service, files, 2, 10, time.Hour)
	worker.SetMovieFileClaimer(movieQueue)

	scan := scanner.NewScanner(files, "", nil, 1, false, 0)
	scan.SetMetadataQueueProducer(metadata.NewMatchQueueCoordinator(movieQueue, metadata.NewSeriesRootMatchQueueRepository(pool)))
	scan.SetMovieQueueSyncer(movieQueue)

	return &ingestHarness{
		pool:     pool,
		service:  service,
		folders:  folders,
		executor: libraryingest.NewExecutor(scan, worker, folders, skipped, nil, nil),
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

func provisionalSplitMovie(t *testing.T) (*ingestHarness, *models.MediaFolder, *stubTMDB, string, fileItem) {
	t.Helper()
	h := newIngestHarness(t)
	folder := h.movieLibrary(t, t.TempDir())
	remote := &stubTMDB{movies: []catalogMovie{batman}}
	metadata.SetChainForTest(h.service, folder.ID, nfo.NewProvider(), remote)
	h.service.SetAutoCacheImages(true)
	h.service.SetImageCacheJobEnqueuer(metadata.NewImageCacheJobRepository(h.pool))
	h.service.SetLocalSidecarStore(metadata.NewLocalSidecarRepository(h.pool))
	dir := filepath.Join(folder.Paths[0], taggedName(batman))
	file := writeMovieFile(t, dir, taggedName(batman)+".mkv")
	if _, err := h.pool.Exec(t.Context(), `
 INSERT INTO media_identity_overrides (media_folder_id, scope, root_path, forced_type, forced_title)
 VALUES ($1, 'root', $2, 'movie', 'Batman')`, folder.ID, dir); err != nil {
		t.Fatal(err)
	}
	h.ingest(t, folder)
	initial := h.itemOf(t, file)
	if !contentid.IsLocal(initial.contentID) || initial.status == "matched" {
		t.Fatalf("expected a provisional split, got %+v", initial)
	}
	return h, folder, remote, file, initial
}

type changeDuringRead struct {
	*nfo.Provider
	change func()
}

func (p *changeDuringRead) GetMetadata(ctx context.Context, req metadata.MetadataRequest) (*metadata.MetadataResult, error) {
	result, err := p.Provider.GetMetadata(ctx, req)
	if change := p.change; change != nil {
		p.change = nil
		change()
	}
	return result, err
}

func TestSplitMovieRescanYieldsToIdentifyDB(t *testing.T) {
	h, folder, remote, file, initial := provisionalSplitMovie(t)
	writeFixtureFile(t, filepath.Join(filepath.Dir(file), "movie.nfo"), "<movie><title>Quiet Orbit</title></movie>")
	req := metadata.ProcessRequest{ContentID: initial.contentID, FolderID: strconv.Itoa(folder.ID), Mode: metadata.ModeScheduledRefresh}
	local := &changeDuringRead{Provider: nfo.NewProvider(), change: func() {
		choice := req
		choice.Mode = metadata.ModeIdentify
		choice.ProviderIDs = batman.ids()
		result, err := h.service.Process(t.Context(), choice)
		if err != nil || result.ContentID == initial.contentID {
			t.Fatalf("Identify did not move the split: %+v, %v", result, err)
		}
	}}
	metadata.SetChainForTest(h.service, folder.ID, local, remote)
	result, err := h.service.Process(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if got := h.itemOf(t, file); got.tmdb != batman.tmdb {
		t.Fatalf("Identify lost: %+v", got)
	}
	if _, err := catalog.NewItemRepository(h.pool).GetByID(t.Context(), initial.contentID); !errors.Is(err, catalog.ErrItemNotFound) || result.Updated {
		t.Fatalf("stale match recreated the split: %+v, lookup error %v", result, err)
	}
}

func TestRescanPinnedMovieUsesLocalMetadataDB(t *testing.T) {
	h, folder, remote, file, initial := provisionalSplitMovie(t)
	dir := filepath.Dir(file)
	poster := filepath.Join(dir, "poster.jpg")
	writeFixtureFile(t, poster, "poster")
	repo := catalog.NewItemRepository(h.pool)
	before, err := repo.GetByID(t.Context(), initial.contentID)
	if err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, filepath.Join(dir, "movie.nfo"), "<movie><plot>Independent production.</plot></movie>")
	h.ingest(t, folder)
	item, err := repo.GetByID(t.Context(), initial.contentID)
	if err != nil {
		t.Fatal(err)
	}
	if item.Status != "matched" || item.Title == "" || item.Title != before.Title || item.Year != before.Year || item.Overview != "Independent production." || fileOf(item.PosterSourcePath) != poster {
		t.Fatalf("split movie = %s %q (%d) plot %q poster %q", item.Status, item.Title, item.Year, item.Overview, item.PosterSourcePath)
	}

	writeNewerFile(t, filepath.Join(dir, "movie.nfo"), "<movie><title>Quiet Orbit</title></movie>")
	if _, err := h.service.CheckLocalSidecars(t.Context(), folder.ID, folder.Paths[0], scanner.ReadSidecarListing([]string{folder.Paths[0], dir})); err != nil {
		t.Fatal(err)
	}
	h.ingest(t, folder)

	locked := []int{int(metadata.FieldName)}
	if err := repo.UpdateMetadata(t.Context(), initial.contentID, &catalog.MetadataUpdate{LockedFields: &locked}); err != nil {
		t.Fatal(err)
	}
	writeNewerFile(t, filepath.Join(dir, "movie.nfo"), "<movie><title>Orbit Revised</title><plot>New plot.</plot></movie>")
	if err := h.service.RefreshItemForLibrary(t.Context(), initial.contentID, folder.ID); err != nil {
		t.Fatal(err)
	}
	item, err = repo.GetByID(t.Context(), initial.contentID)
	if err != nil {
		t.Fatal(err)
	}
	if item.Title != "Quiet Orbit" || item.Overview != "New plot." || len(item.LockedFields) == 0 {
		t.Fatalf("manual refresh: title %q plot %q locks %v", item.Title, item.Overview, item.LockedFields)
	}
	checkEmptySplitReset(t, h, folder, dir, item)
	writeNewerFile(t, filepath.Join(dir, "movie.nfo"), "<movie><title>Quiet Orbit Final</title></movie>")
	if err := h.service.ResetTargetForLibrary(t.Context(), metadata.RefreshTargetItem, initial.contentID, folder.ID); err != nil {
		t.Fatal(err)
	}
	item, err = repo.GetByID(t.Context(), initial.contentID)
	if err != nil {
		t.Fatal(err)
	}
	if item.Title != "Quiet Orbit Final" || item.Overview != "" || len(item.LockedFields) != 0 {
		t.Fatalf("reset: title %q plot %q locks %v", item.Title, item.Overview, item.LockedFields)
	}

	checkRejectedSplitIdentity(t, h, folder, remote, file, initial)
}

func checkRejectedSplitIdentity(t *testing.T, h *ingestHarness, folder *models.MediaFolder, remote *stubTMDB, file string, initial fileItem) {
	t.Helper()
	dir := filepath.Dir(file)
	repo := catalog.NewItemRepository(h.pool)
	// An edited NFO naming the source cannot undo the split, including on
	// a second edit with the same ID or a manual refresh.
	for _, title := range []string{"Batman", "Batman Special"} {
		writeNewerFile(t, filepath.Join(dir, "movie.nfo"), movieNFO(title, "Source", tmdbID(batman.tmdb)))
		if _, err := h.service.CheckLocalSidecars(t.Context(), folder.ID, folder.Paths[0], scanner.ReadSidecarListing([]string{folder.Paths[0], dir})); err != nil {
			t.Fatal(err)
		}
		h.ingest(t, folder)
	}
	if err := h.service.RefreshTargetForLibrary(t.Context(), metadata.RefreshTargetItem, initial.contentID, folder.ID); err != nil {
		t.Fatal(err)
	}
	item, err := repo.GetByID(t.Context(), initial.contentID)
	if err != nil {
		t.Fatal(err)
	}
	if item.Title != "Quiet Orbit Final" {
		t.Fatalf("refresh replaced the split title with %q", item.Title)
	}
	if err := h.service.ResetTargetForLibrary(t.Context(), metadata.RefreshTargetItem, initial.contentID, folder.ID); err == nil {
		t.Fatal("reset accepted the original movie's NFO")
	}
	item, err = repo.GetByID(t.Context(), initial.contentID)
	if err != nil {
		t.Fatal(err)
	}
	if got := h.itemOf(t, file); got.contentID != initial.contentID || got.tmdb != "" || item.Title != "Quiet Orbit Final" || remote.searches != 0 {
		t.Fatalf("split rematched: %+v title %q searches %d", got, item.Title, remote.searches)
	}
}

func TestMixedSplitMovieKeepsLocalIdentityDB(t *testing.T) {
	t.Run("version added", func(t *testing.T) { checkSharedSplitMovie(t, false) })
	t.Run("version moved out", func(t *testing.T) { checkSharedSplitMovie(t, true) })
}

func checkSharedSplitMovie(t *testing.T, movedOut bool) {
	t.Helper()
	h, folder, remote, file, initial := provisionalSplitMovie(t)
	dir := filepath.Dir(file)
	path := filepath.Join(dir, "movie.nfo")
	writeFixtureFile(t, path, "<movie><title>Quiet Orbit</title></movie>")
	h.ingest(t, folder)
	if got := h.itemOf(t, file); got.status != "matched" {
		t.Fatalf("local match: %+v", got)
	}

	// A partial split can add a version from a shared folder or leave
	// a sibling in a folder the original root override still covers.
	shared, owner := filepath.Join(folder.Paths[0], "Other"), initial.contentID
	if movedOut {
		shared = dir
		owner = contentid.ForLocal(filepath.Join(dir, "Version.mkv"))
		if _, err := h.pool.Exec(t.Context(), `
 INSERT INTO media_items (content_id, type, title, status)
 VALUES ($1, 'movie', 'Other', 'unmatched')`, owner); err != nil {
			t.Fatal(err)
		}
	}
	extra := writeMovieFile(t, shared, "Version.mkv")
	if _, err := h.pool.Exec(t.Context(), `
 INSERT INTO media_files (content_id, media_folder_id, file_path, observed_root_path, file_size)
 VALUES ($1, $2, $3, $4, 1)`, owner, folder.ID, extra, shared); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(t.Context(), `
 INSERT INTO media_identity_overrides (media_folder_id, scope, file_path, forced_type, forced_title)
 VALUES ($1, 'file', $2, 'movie', 'Quiet Orbit')`, folder.ID, extra); err != nil {
		t.Fatal(err)
	}
	writeNewerFile(t, path, "<movie><title>Wrong Movie</title></movie>")
	if _, err := h.service.CheckLocalSidecars(t.Context(), folder.ID, folder.Paths[0], scanner.ReadSidecarListing([]string{folder.Paths[0], dir, shared})); err != nil {
		t.Fatal(err)
	}
	if err := h.service.RefreshItemForLibrary(t.Context(), initial.contentID, folder.ID); err != nil {
		t.Fatal(err)
	}
	item, err := catalog.NewItemRepository(h.pool).GetByID(t.Context(), initial.contentID)
	if err != nil || item.Title != "Quiet Orbit" || remote.searches != 0 {
		t.Fatalf("mixed split refreshed: %+v, %v, searches %d", item, err, remote.searches)
	}
}

// The artwork read follows selection and the metadata read. Earlier
// fingerprint checks can read the same NFO before selection finishes.
type changeAfterSplitMetadata struct {
	*nfo.Provider
	change func()
}

func (p *changeAfterSplitMetadata) GetImages(ctx context.Context, req metadata.ImageRequest) ([]metadata.RemoteImage, error) {
	images, err := p.Provider.GetImages(ctx, req)
	if change := p.change; change != nil && err == nil {
		p.change = nil
		change()
	}
	return images, err
}

func (h *ingestHarness) checkSplitMembership(t *testing.T, folderID int, root string) {
	t.Helper()
	ctx := t.Context()
	for _, name := range []string{"missing.mkv", "new.mkv", "unrelated.mkv"} {
		t.Run(name, func(t *testing.T) {
			tx, err := h.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx) //nolint:errcheck // Discard the scanner probe.
			if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '300ms'"); err != nil {
				t.Fatal(err)
			}
			dir := root
			if name == "unrelated.mkv" {
				dir = filepath.Join(filepath.Dir(root), "Unrelated")
			}
			_, err = scanner.NewFileRepository(h.pool).UpsertTx(ctx, tx, models.MediaFile{
				MediaFolderID: folderID, FilePath: filepath.Join(dir, name), ObservedRootPath: dir, FileSize: 1,
			})
			if name == "unrelated.mkv" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != "55P03" {
				t.Fatalf("scanner can change split membership before commit: %v", err)
			}
		})
	}
}

func TestSplitMovieRescanLosesRootDB(t *testing.T) {
	t.Run("yield to split versions", func(t *testing.T) {
		h, folder, _, file, initial := provisionalSplitMovie(t)
		writeFixtureFile(t, filepath.Join(filepath.Dir(file), "movie.nfo"), "<movie><title>Quiet Orbit</title></movie>")
		req := metadata.ProcessRequest{ContentID: initial.contentID, FolderID: strconv.Itoa(folder.ID), Mode: metadata.ModeScheduledRefresh}

		// Split Versions takes the file lock before it asks for the movie.
		tx, err := h.pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(t.Context()) //nolint:errcheck // Release the probe lock even after a failed assertion.
		if _, err := tx.Exec(t.Context(), "SELECT id FROM media_files WHERE file_path=$1 FOR UPDATE", file); err != nil {
			t.Fatal(err)
		}
		items := catalog.NewItemRepository(h.pool)
		before, err := items.GetByID(t.Context(), initial.contentID)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		result, err := h.service.Process(ctx, req)
		if err != nil || !result.Pinned || result.Updated {
			t.Fatalf("scan did not yield to Split Versions: %+v, %v", result, err)
		}
		if item, err := items.GetByID(t.Context(), initial.contentID); err != nil || item.Status != initial.status || item.Title != before.Title {
			t.Fatalf("scan changed the locked movie: %+v, %v", item, err)
		}
		if err := tx.Rollback(t.Context()); err != nil {
			t.Fatal(err)
		}
		result, err = h.service.Process(t.Context(), req)
		if err != nil || !result.Updated {
			t.Fatalf("retry after file release: %+v, %v", result, err)
		}
		if item, err := items.GetByID(t.Context(), initial.contentID); err != nil || item.Status != "matched" || item.Title != "Quiet Orbit" {
			t.Fatalf("retry did not apply local metadata: %+v, %v", item, err)
		}
	})

	h, folder, remote, file, initial := provisionalSplitMovie(t)
	writeFixtureFile(t, filepath.Join(filepath.Dir(file), "movie.nfo"), "<movie><title>Moved Movie</title></movie>")
	other := filepath.Join(folder.Paths[0], "Other")
	extra := writeMovieFile(t, other, "Other.mkv")
	if _, err := h.pool.Exec(t.Context(), `
 INSERT INTO media_files (content_id, media_folder_id, file_path, observed_root_path, file_size)
 VALUES ($1, $2, $3, $4, 1)`, initial.contentID, folder.ID, extra, other); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(t.Context(), `
 INSERT INTO media_identity_overrides (media_folder_id, scope, root_path, forced_type, forced_title)
 VALUES ($1, 'root', $2, 'movie', 'Batman')`, folder.ID, other); err != nil {
		t.Fatal(err)
	}
	t.Run("hold ownership through commit", func(t *testing.T) {
		ctx := t.Context()
		root := filepath.Dir(file)
		if _, err := h.pool.Exec(ctx, `INSERT INTO media_files (media_folder_id, file_path, observed_root_path, file_size, missing_since)
 VALUES ($1, $2, $3, 1, now())`, folder.ID, filepath.Join(root, "missing.mkv"), root); err != nil {
			t.Fatal(err)
		}
		tx, err := h.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck // Release the probe locks even after a failed assertion.
		if err := metadata.GuardSplitMovieForTest(ctx, tx, initial.contentID, initial.status, file, folder.ID); err != nil {
			t.Fatal(err)
		}
		var available bool
		if err := h.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_files WHERE file_path=$1 FOR NO KEY UPDATE SKIP LOCKED)`, file).Scan(&available); err != nil {
			t.Fatal(err)
		}
		if available {
			t.Fatal("scanner can mark the source missing before the split commits")
		}
		h.checkSplitMembership(t, folder.ID, root)
	})
	local := &changeAfterSplitMetadata{Provider: nfo.NewProvider(), change: func() {
		// The remaining root still qualifies for local matching.
		if _, err := h.pool.Exec(t.Context(), "UPDATE media_files SET missing_since = now() WHERE file_path = $1", file); err != nil {
			t.Fatal(err)
		}
	}}
	metadata.SetChainForTest(h.service, folder.ID, local, remote)
	result, err := h.service.Process(t.Context(), metadata.ProcessRequest{
		ContentID: initial.contentID, FolderID: strconv.Itoa(folder.ID), Mode: metadata.ModeScheduledRefresh,
	})
	if err != nil {
		t.Fatal(err)
	}
	if local.change != nil {
		t.Fatal("the provider never read the NFO-bearing version")
	}
	if got := h.itemOf(t, extra); result.Updated || got.status != initial.status {
		t.Fatalf("matched a remaining version with the missing root's NFO: %+v", got)
	}
}

func TestSplitMovieKeepsIdentityWhileFilesMissingDB(t *testing.T) {
	h, folder, remote, file, initial := provisionalSplitMovie(t)
	writeFixtureFile(t, filepath.Join(filepath.Dir(file), "movie.nfo"), "<movie><plot>Independent production.</plot></movie>")
	h.ingest(t, folder)
	if got := h.itemOf(t, file); got.status != "matched" {
		t.Fatalf("local match: %+v", got)
	}
	// An offline mount marks every version missing. The background refresh
	// must not search by the split's title and merge it back.
	if _, err := h.pool.Exec(t.Context(), "UPDATE media_files SET missing_since = now() WHERE content_id = $1", initial.contentID); err != nil {
		t.Fatal(err)
	}
	if err := h.service.RefreshScheduledItem(t.Context(), initial.contentID); err != nil {
		t.Fatal(err)
	}
	item, err := catalog.NewItemRepository(h.pool).GetByID(t.Context(), initial.contentID)
	if err != nil || item.TmdbID != "" || remote.searches != 0 {
		t.Fatalf("refresh re-identified the split: %+v, %v, searches %d", item, err, remote.searches)
	}
}

func checkEmptySplitReset(t *testing.T, h *ingestHarness, folder *models.MediaFolder, dir string, item *models.MediaItem) {
	t.Helper()
	repo := catalog.NewItemRepository(h.pool)
	for _, doc := range []string{"<movie/>", "<movie><thumb>poster.jpg</thumb></movie>"} {
		writeNewerFile(t, filepath.Join(dir, "movie.nfo"), doc)
		if err := h.service.ResetTargetForLibrary(t.Context(), metadata.RefreshTargetItem, item.ContentID, folder.ID); err == nil {
			t.Fatalf("reset accepted %s", doc)
		}
		kept, err := repo.GetByID(t.Context(), item.ContentID)
		if err != nil || kept.Title != item.Title || kept.Overview != item.Overview || len(kept.LockedFields) == 0 {
			t.Fatalf("reset lost existing metadata for %s: %+v, %v", doc, kept, err)
		}
	}
}

type movieSpecialist struct{ *stubSpecialist }

func (*movieSpecialist) ForTypes() []string { return []string{"movie"} }

func TestSplitMovieSpecialistIdentifyDB(t *testing.T) {
	h, folder, _, file, initial := provisionalSplitMovie(t)
	writeFixtureFile(t, filepath.Join(filepath.Dir(file), "movie.nfo"), "<movie><title>Quiet Orbit</title></movie>")
	h.ingest(t, folder)
	specialist := &movieSpecialist{&stubSpecialist{sportarr: "race-6304"}}
	req := metadata.ProcessRequest{ContentID: initial.contentID, FolderID: strconv.Itoa(folder.ID), Mode: metadata.ModeManualRefresh}
	local := &changeDuringRead{Provider: nfo.NewProvider(), change: func() {
		choice := req
		choice.Mode = metadata.ModeIdentify
		choice.ProviderIDs = map[string]string{"sportarr": specialist.sportarr}
		metadata.SetChainForTest(h.service, folder.ID, specialist)
		result, err := h.service.Process(t.Context(), choice)
		if err != nil || result.ContentID != initial.contentID || !result.Updated {
			t.Fatalf("Identify: %+v, %v", result, err)
		}
	}}
	metadata.SetChainForTest(h.service, folder.ID, local, specialist)
	result, err := h.service.Process(t.Context(), req)
	if err != nil || result.Updated {
		t.Errorf("stale refresh after Identify: %+v, %v", result, err)
	}
	req.Mode = metadata.ModeScheduledRefresh
	result, err = h.service.Process(t.Context(), req)
	if err != nil || result.Pinned {
		t.Fatalf("scheduled refresh after Identify: %+v, %v", result, err)
	}
	item, err := catalog.NewItemRepository(h.pool).GetByID(t.Context(), initial.contentID)
	if err != nil || item.Title != "Race Series" {
		t.Fatalf("identified movie: %+v, %v", item, err)
	}
}

func (h *ingestHarness) addSplitVersion(t *testing.T, folder *models.MediaFolder, id, name string) string {
	t.Helper()
	dir := filepath.Join(folder.Paths[0], name)
	extra := writeMovieFile(t, dir, name+".mkv")
	ctx := t.Context()
	if _, err := h.pool.Exec(ctx, `
 INSERT INTO media_files (content_id, media_folder_id, file_path, observed_root_path, file_size)
 VALUES ($1, $2, $3, $4, 1)`, id, folder.ID, extra, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(ctx, `
 INSERT INTO media_identity_overrides (media_folder_id, scope, root_path, forced_type, forced_title)
 VALUES ($1, 'root', $2, 'movie', 'Quiet Orbit')`, folder.ID, dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func checkSplitSelectedDocument(t *testing.T) {
	t.Helper()
	h, folder, _, file, initial := provisionalSplitMovie(t)
	writeFixtureFile(t, strings.TrimSuffix(file, ".mkv")+".nfo", movieNFO("Wrong", "Source", tmdbID(batman.tmdb)))
	ctx := t.Context()
	dir := h.addSplitVersion(t, folder, initial.contentID, "Other")
	path := filepath.Join(dir, "Other.nfo")
	writeFixtureFile(t, path, "<movie><title>Quiet Orbit</title></movie>")
	req := metadata.ProcessRequest{ContentID: initial.contentID, FolderID: strconv.Itoa(folder.ID), Mode: metadata.ModeScheduledRefresh}
	if _, err := h.service.Process(ctx, req); err != nil {
		t.Fatal(err)
	}
	for _, title := range []string{"Quiet Orbit", "Quiet Orbit Revised"} {
		writeFixtureFile(t, path, "<movie><title>"+title+"</title></movie>")
		if _, err := h.service.CheckLocalSidecars(ctx, folder.ID, folder.Paths[0], scanner.ReadSidecarListing([]string{folder.Paths[0], filepath.Dir(file), dir})); err != nil {
			t.Fatal(err)
		}
		item, err := catalog.NewItemRepository(h.pool).GetByID(ctx, initial.contentID)
		if err != nil {
			t.Fatal(err)
		}
		if item.Title != title {
			t.Fatalf("got %q want %q", item.Title, title)
		}
	}
}

func TestSplitMovieArtworkConflictDB(t *testing.T) {
	t.Run("edit eligible document", checkSplitSelectedDocument)
	t.Run("mixed documents in second library", func(t *testing.T) { checkSplitArtwork(t, true) })
	t.Run("one document in second library", func(t *testing.T) { checkSplitArtwork(t, false) })
}

func checkSplitArtwork(t *testing.T, mixed bool) {
	t.Helper()
	h, folder, _, file, initial := provisionalSplitMovie(t)
	primary := strings.TrimSuffix(file, ".mkv") + ".nfo"
	writeFixtureFile(t, primary, "<movie><title>Quiet Orbit</title></movie>")
	h.ingest(t, folder)
	other := h.movieLibrary(t, t.TempDir())
	metadata.SetChainForTest(h.service, other.ID, nfo.NewProvider())
	ctx := t.Context()
	dir := h.addSplitVersion(t, other, initial.contentID, "Other")
	if _, err := h.pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, initial.contentID, other.ID); err != nil {
		t.Fatal(err)
	}
	repo := catalog.NewItemRepository(h.pool)
	dirs := []string{other.Paths[0], dir}
	checkSidecars := func(want string) {
		t.Helper()
		if _, err := h.service.CheckLocalSidecars(ctx, other.ID, other.Paths[0], scanner.ReadSidecarListing(dirs)); err != nil {
			t.Fatal(err)
		}
		item, err := repo.GetByID(ctx, initial.contentID)
		if err != nil {
			t.Fatal(err)
		}
		if fileOf(item.PosterSourcePath) != want {
			t.Fatalf("sidecars: poster %q, want %q", item.PosterSourcePath, want)
		}
	}
	if mixed {
		writeFixtureFile(t, filepath.Join(dir, "Other.nfo"), movieNFO("Wrong", "Source", tmdbID(batman.tmdb)))
		next := h.addSplitVersion(t, other, initial.contentID, "Correct")
		dirs = append(dirs, next)
		writeFixtureFile(t, filepath.Join(next, "Correct.nfo"), "<movie><title>Quiet Orbit</title></movie>")
		poster := filepath.Join(next, "Correct-poster.jpg")
		writeFixtureFile(t, poster, "poster")
		checkSidecars(poster)
		if err := h.service.RefreshTargetForLibrary(ctx, metadata.RefreshTargetItem, initial.contentID, folder.ID); err != nil {
			t.Fatal(err)
		}
		checkSidecars(poster)
		return
	}
	// An item-wide refresh can find the title in one library and the
	// standalone poster in another, before any sidecar observations exist.
	standalone := filepath.Join(dir, "Other-poster.jpg")
	writeFixtureFile(t, standalone, "poster")
	generic := filepath.Join(dir, "movie.nfo")
	writeFixtureFile(t, generic, movieNFO("Wrong", "Source", tmdbID(batman.tmdb)))
	if err := h.service.RefreshItem(ctx, initial.contentID); err != nil {
		t.Fatal(err)
	}
	item, err := repo.GetByID(ctx, initial.contentID)
	if err != nil {
		t.Fatal(err)
	}
	if item.Title != "Quiet Orbit" || item.PosterSourcePath != "" {
		t.Errorf("refresh: title %q poster %q", item.Title, item.PosterSourcePath)
	}
	checkSidecars("")
	writeNewerFile(t, standalone, "changed poster")
	checkSidecars("")
	// Once the scanner confirms a single-content folder, its NFO is
	// readable. Reset must reject its old provider ID too.
	if _, err := h.pool.Exec(ctx, `INSERT INTO observed_media_locations
		(media_folder_id, observed_root_path, content_group_count, observed_file_count)
		VALUES ($1, $2, 1, 1)`, other.ID, dir); err != nil {
		t.Fatal(err)
	}
	checkReset := func(wantPoster string) {
		t.Helper()
		if err := h.service.ResetTargetForLibrary(ctx, metadata.RefreshTargetItem, initial.contentID, 0); err != nil {
			t.Fatal(err)
		}
		item, err := repo.GetByID(ctx, initial.contentID)
		if err != nil {
			t.Fatal(err)
		}
		if item.Title != "Quiet Orbit" || fileOf(item.PosterSourcePath) != wantPoster {
			t.Fatalf("reset: title %q poster %q, want %q", item.Title, item.PosterSourcePath, wantPoster)
		}
	}
	checkReset("")
	if err := os.Remove(generic); err != nil {
		t.Fatal(err)
	}
	metadata.SetChainForTest(h.service, other.ID)
	checkReset("")
	metadata.SetChainForTest(h.service, other.ID, nfo.NewProvider())
	if err := os.Remove(standalone); err != nil {
		t.Fatal(err)
	}
	poster := filepath.Join(dir, "nfo-art.jpg")
	writeFixtureFile(t, poster, "poster")
	path := filepath.Join(dir, "Other.nfo")
	const thumb = `<thumb aspect="poster">nfo-art.jpg</thumb>`
	writeNewerFile(t, path, movieNFO("Quiet Orbit", "Plot", tmdbID(batman.tmdb)+thumb))
	checkSidecars("")
	writeNewerFile(t, path, movieNFO("Quiet Orbit", "Plot", thumb))
	checkSidecars(poster)
	// Reverse the order: the first version now names the original movie.
	// An eligible later version must still supply both its fields and art.
	writeNewerFile(t, primary, movieNFO("Wrong", "Source", tmdbID(batman.tmdb)))
	writeFixtureFile(t, standalone, "poster")
	checkReset(standalone)
}

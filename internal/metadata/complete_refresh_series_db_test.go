package metadata_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/libraryingest"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/scanqueue"
)

// stubTVDB knows one show with one season of two episodes.
type stubTVDB struct {
	tvdb, title string
	year        int
	overview    string
}

func (p *stubTVDB) Slug() string { return "tvdb" }
func (p *stubTVDB) Name() string { return "TheTVDB" }
func (p *stubTVDB) Search(_ context.Context, _ metadata.SearchQuery) ([]metadata.SearchResult, error) {
	return []metadata.SearchResult{{Name: p.title, Year: p.year, ProviderIDs: map[string]string{"tvdb": p.tvdb}, Provider: "tvdb"}}, nil
}

func (p *stubTVDB) GetMetadata(_ context.Context, req metadata.MetadataRequest) (*metadata.MetadataResult, error) {
	if req.ProviderIDs["tvdb"] != p.tvdb {
		return &metadata.MetadataResult{}, nil
	}
	return &metadata.MetadataResult{HasMetadata: true, Title: p.title, Year: p.year, Overview: p.overview,
		ReleaseDate: fmt.Sprintf("%d-01-01", p.year), ProviderIDs: map[string]string{"tvdb": p.tvdb}}, nil
}

func (p *stubTVDB) episodes() []metadata.EpisodeResult {
	var out []metadata.EpisodeResult
	for n := 1; n <= 2; n++ {
		out = append(out, metadata.EpisodeResult{SeasonNumber: 1, EpisodeNumber: n, Title: fmt.Sprintf("Episode %d", n),
			ProviderIDs: map[string]string{"tvdb": fmt.Sprintf("%s%02d", p.tvdb, n)}})
	}
	return out
}

func (p *stubTVDB) GetSeasons(_ context.Context, req metadata.SeasonsRequest) ([]metadata.SeasonResult, error) {
	if req.ProviderIDs["tvdb"] != p.tvdb {
		return nil, nil
	}
	return []metadata.SeasonResult{{SeasonNumber: 1, Title: "Season 1", Episodes: p.episodes()}}, nil
}

func (p *stubTVDB) GetEpisodes(_ context.Context, req metadata.EpisodesRequest) ([]metadata.EpisodeResult, error) {
	if req.ProviderIDs["tvdb"] != p.tvdb || req.SeasonNumber != 1 {
		return nil, nil
	}
	return p.episodes(), nil
}

// recordedRefresh is the metadata refresh step of an item refresh. That step
// runs only after the scope is rebuilt and resolved, which is what most of
// these tests cover; with live set it also runs on the metadata service.
type recordedRefresh struct {
	targetType, contentID string
	live                  *metadata.MetadataService
}

func (r *recordedRefresh) RefreshItem(context.Context, string) error { return nil }
func (r *recordedRefresh) RefreshItemForLibrary(context.Context, string, int) error {
	return nil
}
func (r *recordedRefresh) RefreshTargetForLibrary(ctx context.Context, targetType, contentID string, folderID int) error {
	r.targetType, r.contentID = targetType, contentID
	if r.live != nil {
		return r.live.RefreshTargetForLibrary(ctx, targetType, contentID, folderID)
	}
	return nil
}
func (r *recordedRefresh) ResetTargetForLibrary(context.Context, string, string, int) error {
	return nil
}
func (r *recordedRefresh) RebuildItemForLibrary(ctx context.Context, contentID string, folderID int) error {
	r.targetType, r.contentID = "item", contentID
	if r.live != nil {
		return r.live.RebuildItemForLibrary(ctx, contentID, folderID)
	}
	return nil
}

// seriesRefreshHarness runs the production scan, series root queue, match
// worker and item refresh against Postgres.
type seriesRefreshHarness struct {
	pool      *pgxpool.Pool
	service   *metadata.MetadataService
	items     *catalog.ItemRepository
	folders   *catalog.FolderRepository
	scan      *scanner.Scanner
	worker    *metadata.MatchWorker
	resolver  *adminjob.ItemRefreshResolver
	refresh   *adminjob.ItemRefreshExecutor
	refreshed *recordedRefresh
}

func newSeriesRefreshHarness(t *testing.T, dsn string, providers ...metadata.Provider) *seriesRefreshHarness {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	files := scanner.NewFileRepository(pool)
	folders := catalog.NewFolderRepository(pool)
	items := catalog.NewItemRepository(pool)
	episodes := catalog.NewEpisodeRepository(pool)
	seasons := catalog.NewSeasonRepository(pool)
	rootClaims := catalog.NewRootClaimRepository(pool)
	skipped := metadata.NewSkippedRootRepository(pool)
	service := metadata.NewMetadataService(nil, nil, nil,
		items, catalog.NewProviderIDRepository(pool), episodes, seasons,
		catalog.NewLibraryItemRepository(pool), folders,
		nil, files, skipped, nil, rootClaims)
	service.SetLibraryRootResolver(folders)
	metadata.MatchWithProvidersForTest(service, "en", providers...)

	movieQueue := metadata.NewMovieMatchQueueRepository(pool, files)
	seriesQueue := metadata.NewSeriesRootMatchQueueRepository(pool)
	worker := metadata.NewMatchWorker(service, files, 2, 10, time.Hour)
	worker.SetMovieFileClaimer(movieQueue)
	worker.SetSeriesRootClaimer(seriesQueue, true)

	scan := scanner.NewScanner(files, "", nil, 1, false, 0)
	scan.SetMetadataQueueProducer(metadata.NewMatchQueueCoordinator(movieQueue, seriesQueue))
	scan.SetMovieQueueSyncer(movieQueue)
	scan.SetSeriesQueueSyncer(seriesQueue)
	ingest := libraryingest.NewExecutor(scan, worker, folders, skipped, nil, nil)

	refreshed := &recordedRefresh{}
	refresh := adminjob.NewItemRefreshExecutor(folders, files, rootClaims, catalog.NewGroupClaimRepository(pool), skipped,
		seasons, episodes, ingest, scanqueue.NewRepository(pool), refreshed, nil, nil)
	refresh.SetItemStatusReader(items)
	refresh.SetSeriesRootWaker(seriesQueue)
	return &seriesRefreshHarness{
		pool: pool, service: service, items: items, folders: folders, scan: scan, worker: worker,
		resolver:  adminjob.NewItemRefreshResolver(items, seasons, episodes, folders, files),
		refresh:   refresh,
		refreshed: refreshed,
	}
}

// links lists each file of the library with its content and episode links.
func (h *seriesRefreshHarness) links(t *testing.T, folderID int) map[string][2]string {
	t.Helper()
	rows, err := h.pool.Query(t.Context(), `
		SELECT file_path, COALESCE(content_id, ''), COALESCE(episode_id, '')
		FROM media_files WHERE media_folder_id = $1 ORDER BY file_path`, folderID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string][2]string{}
	for rows.Next() {
		var path, content, episode string
		if err := rows.Scan(&path, &content, &episode); err != nil {
			t.Fatal(err)
		}
		out[filepath.Base(path)] = [2]string{content, episode}
	}
	return out
}

// TestCompleteRefreshRebuildsSeriesDB covers #934 through the production scan,
// series root queue, matcher and item refresh: a Complete Refresh of a matched
// series, one of its seasons, or one episode unlinks the scope's files, and
// must link them again before it resolves the rebuilt item. The files are
// unchanged on disk, so without waiting out the TV queue's quiet window the
// refresh ended with "no rebuilt content found in refresh scope" and left them
// unlinked.
func TestCompleteRefreshRebuildsSeriesDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	nonce := time.Now().UnixNano() % 100_000_000
	for i, target := range []struct{ name, idPattern string }{
		{"series", "series-tvdb-%s"},
		{"season", "season-tvdb-%s-1"},
		{"episode", "episode-tvdb-%s-1-2"},
	} {
		t.Run(target.name, func(t *testing.T) {
			// The fixtures are independent, so the real queue waits can overlap.
			t.Parallel()
			testCompleteRefreshSeriesTarget(t, dsn, nonce+int64(i), target.idPattern)
		})
	}
}

func testCompleteRefreshSeriesTarget(t *testing.T, dsn string, nonce int64, idPattern string) {
	t.Helper()
	show := &stubTVDB{tvdb: strconv.FormatInt(700_000_000+nonce, 10), title: "Refresh Show", year: 2020}
	h := newSeriesRefreshHarness(t, dsn, show)
	ctx := t.Context()

	root := filepath.Join(t.TempDir(), "tv")
	seasonDir := filepath.Join(root, "Refresh Show (2020)", "Season 01")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= 2; n++ {
		path := filepath.Join(seasonDir, fmt.Sprintf("Refresh Show (2020) - S01E%02d.mkv", n))
		if err := os.WriteFile(path, []byte(fmt.Sprintf("video %d-%d", nonce, n)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	folder, err := h.folders.Create(ctx, catalog.CreateFolderInput{Name: fmt.Sprintf("Complete refresh %d", nonce), Type: "series", Paths: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	seriesID := "series-tvdb-" + show.tvdb
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = h.pool.Exec(cleanup, `
			DELETE FROM media_items WHERE content_id IN (
				SELECT content_id FROM media_files WHERE media_folder_id = $1 AND content_id IS NOT NULL
				UNION SELECT content_id FROM media_item_libraries WHERE media_folder_id = $1)`, folder.ID)
		_, _ = h.pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = $1`, seriesID)
		_, _ = h.pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = $1`, folder.ID)
	})

	wantLinked := func(when string) {
		t.Helper()
		got := h.links(t, folder.ID)
		for n := 1; n <= 2; n++ {
			name := fmt.Sprintf("Refresh Show (2020) - S01E%02d.mkv", n)
			want := [2]string{seriesID, fmt.Sprintf("episode-tvdb-%s-1-%d", show.tvdb, n)}
			if got[name] != want {
				t.Fatalf("%s: %s linked to %v, want %v", when, name, got[name], want)
			}
		}
	}
	if _, err := h.scan.ScanFolder(ctx, folder); err != nil {
		t.Fatalf("scan fixture: %v", err)
	}
	// Make the initial scan's jobs claimable. The refresh itself queues new
	// work and must still wait for it to become claimable.
	if _, err := h.pool.Exec(ctx, `
		UPDATE series_root_match_queue SET available_at = NOW()
		WHERE media_folder_id = $1 AND observed_root_path = $2`, folder.ID, filepath.Dir(seasonDir)); err != nil {
		t.Fatalf("make fixture match jobs claimable: %v", err)
	}
	if _, err := h.worker.ProcessAllByFolderAndPathPrefix(ctx, folder.ID, root, time.Time{}); err != nil {
		t.Fatalf("match fixture: %v", err)
	}
	wantLinked("before complete refresh")

	targetID := fmt.Sprintf(idPattern, show.tvdb)
	req, err := h.resolver.ResolveScope(ctx, targetID, 0, adminjob.ItemRefreshModeComplete)
	if err != nil {
		t.Fatalf("resolve for complete refresh: %v", err)
	}
	// A Match Item correction can transfer this root between queueing and
	// execution. An old job must not unlink the new owner's files or rescan.
	req.JobID = "current-job"
	stale := *req
	stale.JobID = "old-job"
	if stale.RequestedType == "series" {
		stale.RequestedContentID = "previous-series"
		stale.RefreshContentID = "previous-series"
	} else {
		stale.RequestedSeriesID = "previous-series"
	}
	if _, err := h.refresh.Execute(ctx, stale, nil); err == nil || h.refreshed.contentID != "" {
		t.Fatalf("stale refresh reached the new owner: %q, %v", h.refreshed.contentID, err)
	}
	wantLinked("after stale refresh")
	switch req.RequestedType {
	case "series":
		// Simulate an interrupted job after the unlink committed, before
		// the scan started. Requeueing the same payload must finish it.
		files := scanner.NewFileRepository(h.pool)
		if err := files.ClearSeriesForRefresh(ctx, folder.ID, req.ScanPath, req.CanonicalRootPath, seriesID, req.JobID); err != nil {
			t.Fatal(err)
		}
		h.rejectStaleRefreshAfterClear(t, stale, seriesID)
	case "season":
		h.interruptSeasonRefresh(t, *req)
	}
	result, err := h.refresh.Execute(ctx, *req, nil)
	if err != nil {
		t.Fatalf("complete refresh: %v", err)
	}
	if result.DetailContentID != targetID || h.refreshed.contentID != targetID {
		t.Errorf("complete refresh rebuilt %q and refreshed %q, want %q", result.DetailContentID, h.refreshed.contentID, targetID)
	}
	wantLinked("after complete refresh")
}

// showAndFilmTMDB knows one show and one film.
type showAndFilmTMDB struct {
	stubTVDB
	film     string
	filmYear int
	filmIDs  map[string]string
}

func (p *showAndFilmTMDB) Search(ctx context.Context, query metadata.SearchQuery) ([]metadata.SearchResult, error) {
	if query.ContentType != "movie" {
		return p.stubTVDB.Search(ctx, query)
	}
	if query.Title != p.film {
		return nil, nil
	}
	return []metadata.SearchResult{{Name: p.film, Year: p.filmYear, ProviderIDs: p.filmIDs, Provider: "tvdb"}}, nil
}

func (p *showAndFilmTMDB) GetMetadata(ctx context.Context, req metadata.MetadataRequest) (*metadata.MetadataResult, error) {
	if req.ContentType != "movie" {
		return p.stubTVDB.GetMetadata(ctx, req)
	}
	if req.ProviderIDs["tmdb"] != p.filmIDs["tmdb"] {
		return &metadata.MetadataResult{}, nil
	}
	return &metadata.MetadataResult{HasMetadata: true, Title: p.film, Year: p.filmYear, ReleaseDate: fmt.Sprintf("%d-01-01", p.filmYear), ProviderIDs: p.filmIDs}, nil
}

// addAndMatch writes files into the library at root, scans it and matches what
// the scan queued.
func (h *seriesRefreshHarness) addAndMatch(t *testing.T, folder *models.MediaFolder, root string, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("video "+path), 0o644); err != nil {
			t.Fatal(err)
		}
		// A scan recognizes a renamed file only from this size on.
		if err := os.Truncate(path, 1<<17); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.scan.ScanFolder(t.Context(), folder); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(t.Context(), `UPDATE series_root_match_queue SET available_at = NOW() WHERE media_folder_id = $1`, folder.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.worker.ProcessAllByFolderAndPathPrefix(t.Context(), folder.ID, root, time.Time{}); err != nil {
		t.Fatal(err)
	}
}

// A mixed library can hold a film in a show's folder, and both share that
// folder as their root. Whichever is matched first, the show keeps all its
// episodes and the film its own item, also through a Complete Refresh.
func TestFilmInShowFolderKeepsBothTitlesDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	const film, first, second = "Another Film (2001) {tmdb-ID}.mkv", "Season 01/Shared Show - S01E01.mkv", "Season 01/Shared Show - S01E02.mkv"
	nonce := time.Now().UnixNano() % 100_000_000
	for i, tc := range []struct {
		name  string
		scans [][]string // the files each scan finds first
	}{
		{"found together", [][]string{{film, first, second}}},
		{"film first", [][]string{{film}, {first, second}}},
		{"show first", [][]string{{first, second}, {film}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			id := strconv.FormatInt(710_000_000+nonce+int64(i), 10)
			h := newSeriesRefreshHarness(t, dsn, &showAndFilmTMDB{
				stubTVDB: stubTVDB{tvdb: id, title: "Shared Show", year: 2020}, film: "Another Film", filmYear: 2001, filmIDs: map[string]string{"tmdb": id}})
			ctx := t.Context()
			root := filepath.Join(t.TempDir(), "mixed")
			if err := os.MkdirAll(root, 0o755); err != nil {
				t.Fatal(err)
			}
			folder, err := h.folders.Create(ctx, catalog.CreateFolderInput{Name: "Film in show " + id, Type: "mixed", Paths: []string{root}})
			if err != nil {
				t.Fatal(err)
			}
			seriesID, movieID := "series-tvdb-"+id, "movie-tmdb-"+id
			t.Cleanup(func() {
				cleanup := context.Background()
				_, _ = h.pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id IN (
					SELECT content_id FROM media_item_libraries WHERE media_folder_id = $1)`, folder.ID)
				_, _ = h.pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = $1`, folder.ID)
			})
			check := func(when string) {
				t.Helper()
				want := map[string][2]string{
					strings.Replace(film, "ID", id, 1): {movieID, ""},
					filepath.Base(first):               {seriesID, "episode-tvdb-" + id + "-1-1"},
					filepath.Base(second):              {seriesID, "episode-tvdb-" + id + "-1-2"},
				}
				if got := h.links(t, folder.ID); !maps.Equal(got, want) {
					t.Fatalf("%s: files are linked to %v, want %v", when, got, want)
				}
			}
			for _, found := range tc.scans {
				var paths []string
				for _, name := range found {
					paths = append(paths, filepath.Join(root, "Shared Show (2020)", strings.Replace(name, "ID", id, 1)))
				}
				h.addAndMatch(t, folder, root, paths...)
			}
			check("after the scans")

			// A film's refresh queued while the film was alone covers the folder.
			stale := adminjob.ItemRefreshRequest{RequestedContentID: movieID, RequestedType: "movie", RefreshTargetType: "item", RefreshContentID: movieID,
				Mode: adminjob.ItemRefreshModeComplete, ScanFolderID: folder.ID, ScanPath: filepath.Join(root, "Shared Show (2020)"), JobID: "stale-" + id}
			if _, err := h.refresh.Execute(ctx, stale, nil); err == nil {
				t.Fatal("a film's refresh over the show's folder ran")
			}
			check("after a stale refresh of the film")
			for _, target := range []string{seriesID, movieID} {
				req, err := h.resolver.ResolveScope(ctx, target, 0, adminjob.ItemRefreshModeComplete)
				if err != nil {
					t.Fatal(err)
				}
				req.JobID = "refresh-" + target
				if _, err := h.refresh.Execute(ctx, *req, nil); err != nil {
					t.Fatalf("complete refresh of %s: %v", target, err)
				}
				check("after a complete refresh of " + target)
			}
		})
	}
}

// A film that shares a show's folder can hold that folder's claim. Its Complete
// Refresh must still move it to a corrected match, and keep to its own file even
// while the show's files are missing.
func TestFilmBesideShowMovesToCorrectedMatchDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	id := strconv.FormatInt(740_000_000+time.Now().UnixNano()%50_000_000, 10)
	corrected := "9" + id
	provider := &showAndFilmTMDB{stubTVDB: stubTVDB{tvdb: id, title: "Shared Show", year: 2020},
		film: "Shared Show", filmYear: 2020, filmIDs: map[string]string{"tmdb": id}}
	h := newSeriesRefreshHarness(t, dsn, provider)
	ctx := t.Context()
	root := filepath.Join(t.TempDir(), "mixed")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	folder, err := h.folders.Create(ctx, catalog.CreateFolderInput{Name: "Film beside show " + id, Type: "mixed", Paths: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = h.pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id IN (
			SELECT content_id FROM media_item_libraries WHERE media_folder_id = $1)`, folder.ID)
		_, _ = h.pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = $1`, folder.ID)
	})
	dir := filepath.Join(root, "Shared Show (2020)")
	filmPath := filepath.Join(dir, "Shared Show (2020).mkv")
	h.addAndMatch(t, folder, root, filmPath)
	for _, claim := range []string{
		`INSERT INTO media_item_roots (media_folder_id, canonical_root_path, content_id) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
		`INSERT INTO media_item_groups (media_folder_id, group_key_version, content_group_key, content_id)
			SELECT media_folder_id, group_key_version, content_group_key, $3 FROM media_files
			WHERE media_folder_id = $1 AND observed_root_path = $2 ON CONFLICT DO NOTHING`,
	} {
		if _, err := h.pool.Exec(ctx, claim, folder.ID, dir, "movie-tmdb-"+id); err != nil {
			t.Fatal(err)
		}
	}
	h.addAndMatch(t, folder, root, filepath.Join(dir, "Season 01", "Shared Show - S01E01.mkv"), filepath.Join(dir, "Shared Show (2020) - S01E02 [2160p].mkv"))

	provider.filmIDs = map[string]string{"tmdb": corrected}
	req, err := h.resolver.ResolveScope(ctx, "movie-tmdb-"+id, 0, adminjob.ItemRefreshModeComplete)
	if err != nil {
		t.Fatal(err)
	}
	req.JobID = "refresh-" + id
	if _, err := h.refresh.Execute(ctx, *req, nil); err != nil {
		t.Fatalf("complete refresh: %v", err)
	}
	want := map[string][2]string{
		"Shared Show (2020).mkv":                  {"movie-tmdb-" + corrected, ""},
		"Shared Show - S01E01.mkv":                {"series-tvdb-" + id, "episode-tvdb-" + id + "-1-1"},
		"Shared Show (2020) - S01E02 [2160p].mkv": {"series-tvdb-" + id, "episode-tvdb-" + id + "-1-2"},
	}
	if got := h.links(t, folder.ID); !maps.Equal(got, want) {
		t.Fatalf("files are linked to %v, want %v", got, want)
	}

	// The film's refresh must stay with its own file when the show's episodes are
	// missing, and when all it has left is one that the scanner types as a film.
	for _, change := range []string{
		`UPDATE media_files SET missing_since = NOW() WHERE media_folder_id = $1 AND base_type = 'series'`,
		`DELETE FROM media_files WHERE media_folder_id = $1 AND base_type = 'series'`,
	} {
		if _, err := h.pool.Exec(ctx, change, folder.ID); err != nil {
			t.Fatal(err)
		}
		if req, err = h.resolver.ResolveScope(ctx, "movie-tmdb-"+corrected, 0, adminjob.ItemRefreshModeComplete); err != nil || req.ScanPath != filmPath {
			t.Fatalf("after %s the refresh covers %+v (%v), want only %s", change, req, err, filmPath)
		}
	}
}

// An operator can make a file that reads as a film part of a show, by forcing
// its group to be a series. The show's jobs must then keep treating it as one
// of its files.
func TestFileForcedIntoShowStaysWithItDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	id := strconv.FormatInt(730_000_000+time.Now().UnixNano()%100_000_000, 10)
	h := newSeriesRefreshHarness(t, dsn, &stubTVDB{tvdb: id, title: "Shared Show", year: 2020})
	ctx := t.Context()
	root := filepath.Join(t.TempDir(), "mixed")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	folder, err := h.folders.Create(ctx, catalog.CreateFolderInput{Name: "Forced into show " + id, Type: "mixed", Paths: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	seriesID := "series-tvdb-" + id
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = h.pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id IN (
			SELECT content_id FROM media_item_libraries WHERE media_folder_id = $1)`, folder.ID)
		_, _ = h.pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = $1`, folder.ID)
	})
	if _, err := h.pool.Exec(ctx, `INSERT INTO media_group_overrides (media_folder_id, group_key_version, content_group_key, forced_type, forced_tvdb_id)
		VALUES ($1, 1, 'v1|movie|shared show|2020', 'series', $2)`, folder.ID, id); err != nil {
		t.Fatal(err)
	}
	h.addAndMatch(t, folder, root, filepath.Join(root, "Shared Show (2020)", "Shared Show (2020).mkv"))
	check := func(when string) {
		t.Helper()
		if got := h.links(t, folder.ID)["Shared Show (2020).mkv"][0]; got != seriesID {
			t.Fatalf("%s: the file is linked to %q, want %q", when, got, seriesID)
		}
	}
	check("after the scan")
	req, err := h.resolver.ResolveScope(ctx, seriesID, 0, adminjob.ItemRefreshModeComplete)
	if err != nil {
		t.Fatal(err)
	}
	req.JobID = "refresh-" + id
	if _, err := h.refresh.Execute(ctx, *req, nil); err != nil {
		t.Fatalf("complete refresh: %v", err)
	}
	check("after a complete refresh")
}

// A video in a show's folder can look like a film without being one: an episode
// that also carries film-like words, a sample, a number. Whichever the scans
// find first, it stays with the show, and so do the folder's extras, even with a
// real film in there. That film keeps its item and its own trailer.
func TestStrayVideosAndExtrasStayWithShowDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	const (
		show    = "Shared Show (2020)"
		first   = "Season 01/Shared Show - S01E01.mkv"
		numbers = show + " - S01E02 - Title [2160p].mkv"
		skipped = show + ".skip.mkv"
		sample  = "Sample/sample.mkv"
		film    = "Another Film (2001) {tmdb-ID}.mkv"

		showTrailer = show + "-trailer.mkv"
		featurette  = "Featurettes/Making Of.mkv"
		filmTrailer = "Another Film (2001) {tmdb-ID}-trailer.mkv"
	)
	others := []string{numbers, skipped, "003.mkv", film, showTrailer, featurette, filmTrailer}
	nonce := time.Now().UnixNano() % 100_000_000
	for i, tc := range []struct {
		name, tag string
		scans     [][]string // the files each scan finds first
	}{
		{"found together", " {tvdb-ID}", [][]string{slices.Concat([]string{first, sample}, others)}},
		{"strays first", " {tvdb-ID}", [][]string{slices.Concat([]string{sample}, others), {first}}},
		{"show first", " {tvdb-ID}", [][]string{{first}, slices.Concat([]string{sample}, others)}},
		{"untagged, found together", "", [][]string{slices.Concat([]string{first, sample}, others)}},
		{"untagged, strays first", "", [][]string{slices.Concat([]string{sample}, others), {first}}},
		// Then no scan queues the show again.
		{"untagged, one by one", "", [][]string{{first}, {numbers}, {skipped}, {"003.mkv"}, {film}, {showTrailer, featurette, filmTrailer}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			id := strconv.FormatInt(750_000_000+nonce+int64(i), 10)
			h := newSeriesRefreshHarness(t, dsn, &showAndFilmTMDB{
				stubTVDB: stubTVDB{tvdb: id, title: "Shared Show", year: 2020}, film: "Another Film", filmYear: 2001, filmIDs: map[string]string{"tmdb": id}})
			ctx := t.Context()
			withID := func(name string) string { return strings.Replace(name, "ID", id, 1) }
			root := filepath.Join(t.TempDir(), "mixed")
			dir := filepath.Join(root, withID(show+tc.tag))
			if err := os.MkdirAll(root, 0o755); err != nil {
				t.Fatal(err)
			}
			folder, err := h.folders.Create(ctx, catalog.CreateFolderInput{Name: "Strays in show " + id, Type: "mixed", Paths: []string{root}})
			if err != nil {
				t.Fatal(err)
			}
			seriesID, movieID := "series-tvdb-"+id, "movie-tmdb-"+id
			t.Cleanup(func() {
				cleanup := context.Background()
				_, _ = h.pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id IN (
					SELECT content_id FROM media_item_libraries WHERE media_folder_id = $1)`, folder.ID)
				_, _ = h.pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = $1`, folder.ID)
			})
			for _, found := range tc.scans {
				var paths []string
				for _, name := range found {
					paths = append(paths, filepath.Join(dir, withID(name)))
				}
				h.addAndMatch(t, folder, root, paths...)
			}
			// The next scan gives waiting extras their owner.
			h.addAndMatch(t, folder, root)

			got := map[string]string{}
			if err := h.pool.QueryRow(ctx, `
				SELECT json_object_agg(regexp_replace(mf.file_path, '^.*/', ''), COALESCE(extra.parent_id, mf.content_id, ''))
				FROM media_files mf LEFT JOIN media_extras extra ON extra.content_id = mf.extra_id
				WHERE mf.media_folder_id = $1`, folder.ID).Scan(&got); err != nil {
				t.Fatal(err)
			}
			want := map[string]string{}
			for _, name := range slices.Concat(tc.scans...) {
				want[filepath.Base(withID(name))] = seriesID
			}
			want[withID(film)], want[withID(filmTrailer)] = movieID, movieID
			if tc.tag == "" { // then a sample's own folder is no part of the show
				delete(got, filepath.Base(sample))
				delete(want, filepath.Base(sample))
			}
			if !maps.Equal(got, want) {
				t.Errorf("files belong to %v, want %v", got, want)
			}

			// A show matched before the file was found doesn't link it to its episode.
			episode := "episode-tvdb-" + id + "-1-2"
			if got := h.links(t, folder.ID)[numbers][1]; len(tc.scans[0]) > 1 && got != episode {
				t.Errorf("the numbered episode is linked to %q, want %q", got, episode)
			}
		})
	}
}

// Content IDs are global and derived from a path or its tags, and older servers
// turned a film's item into the show whose folder it shares, ID and group claim
// included. Matching the film must leave a show that holds either alone.
func TestFilmLeavesShowOnItsIDAloneDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	nonce := time.Now().UnixNano() % 100_000_000
	for i, tc := range []struct {
		name, library, path string // ID in path stands for the provider ID
		provider            string // the film's ID at the provider
		showID              string // empty: the film's local ID
		claimsGroup         bool
	}{
		// TVDB can list a film under the number of the show whose tag it got.
		{name: "folder tag", library: "mixed", path: "Some Folder {tvdb-ID}/Another Film (2001).mkv", provider: "tvdb", showID: "movie-tvdb-ID"},
		{name: "local ID", library: "mixed", path: "Another Film (2001)/Another Film (2001).mkv", provider: "tmdb"},
		{name: "movie library", library: "movies", path: "Another Film (2001) {tmdb-ID}/Another Film (2001).mkv", provider: "tmdb", showID: "movie-tmdb-ID"},
		{name: "group claim", library: "mixed", path: "Another Film (2001)/Another Film (2001).mkv", provider: "tmdb", showID: "series-tvdb-ID", claimsGroup: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			id := strconv.FormatInt(720_000_000+nonce+int64(i), 10)
			h := newSeriesRefreshHarness(t, dsn, &showAndFilmTMDB{
				stubTVDB: stubTVDB{tvdb: id, title: "Shared Show", year: 2020}, film: "Another Film", filmYear: 2001, filmIDs: map[string]string{tc.provider: id}})
			ctx := t.Context()
			root := filepath.Join(t.TempDir(), tc.library)
			if err := os.MkdirAll(root, 0o755); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, strings.ReplaceAll(tc.path, "ID", id))
			showID := strings.ReplaceAll(tc.showID, "ID", id)
			if showID == "" {
				showID = contentid.ForLocal(path)
			}
			folder, err := h.folders.Create(ctx, catalog.CreateFolderInput{Name: "Show on a film's ID " + id, Type: tc.library, Paths: []string{root}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				cleanup := context.Background()
				_, _ = h.pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = $2 OR content_id IN (
					SELECT content_id FROM media_item_libraries WHERE media_folder_id = $1)`, folder.ID, showID)
				_, _ = h.pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = $1`, folder.ID)
			})
			// A file elsewhere keeps the show in the catalog.
			if _, err := h.pool.Exec(ctx, `
				WITH show AS (INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'series', 'Shared Show', 'matched', '{}') RETURNING content_id),
				     shows AS (INSERT INTO media_folders (name, type) VALUES ('Shows ' || $1, 'series') RETURNING id)
				INSERT INTO media_files (media_folder_id, file_path, observed_root_path, base_type, content_id, file_size)
				SELECT shows.id, '/shows/' || $1 || '/S01E01.mkv', '/shows/' || $1, 'series', show.content_id, 1 FROM show, shows`, showID); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = h.pool.Exec(context.Background(), `DELETE FROM media_folders WHERE name = 'Shows ' || $1`, showID)
			})
			if tc.claimsGroup {
				if _, err := h.pool.Exec(ctx, `INSERT INTO media_item_groups (media_folder_id, group_key_version, content_group_key, content_id)
					VALUES ($1, 1, 'v1|movie|another film|2001', $2)`, folder.ID, showID); err != nil {
					t.Fatal(err)
				}
			}
			h.addAndMatch(t, folder, root, path)

			film := h.links(t, folder.ID)[filepath.Base(path)][0]
			if film == "" || film == showID {
				t.Fatalf("the film is linked to %q, want an item of its own", film)
			}
			for contentID, want := range map[string]string{showID: "series Shared Show matched", film: "movie Another Film matched"} {
				item, err := h.items.GetByID(ctx, contentID)
				if err != nil {
					t.Fatal(err)
				}
				if got := item.Type + " " + item.Title + " " + item.Status; got != want {
					t.Errorf("%s is %q, want %q", contentID, got, want)
				}
			}
		})
	}
}

// Fail after the scanner saves the new file, before the queue can match it.
type interruptedSeriesQueue struct {
	scanner.SeriesQueueSyncer
	err error
}

func (q interruptedSeriesQueue) SyncInScope(context.Context, int, string) error {
	return q.err
}

func (h *seriesRefreshHarness) interruptSeasonRefresh(t *testing.T, req adminjob.ItemRefreshRequest) {
	t.Helper()
	ctx := t.Context()
	// The second episode is on disk but the refresh must discover it.
	if _, err := h.pool.Exec(ctx, `DELETE FROM media_files WHERE media_folder_id=$1 AND file_path LIKE '%S01E02.mkv'`, req.ScanFolderID); err != nil {
		t.Fatal(err)
	}
	queue := metadata.NewSeriesRootMatchQueueRepository(h.pool)
	stop := errors.New("interrupted before series matching")
	h.scan.SetSeriesQueueSyncer(interruptedSeriesQueue{queue, stop})
	_, err := h.refresh.Execute(ctx, req, nil)
	h.scan.SetSeriesQueueSyncer(queue)
	if !errors.Is(err, stop) {
		t.Fatalf("expected interruption after discovery, got %v", err)
	}
	if got := h.links(t, req.ScanFolderID); len(got) != 2 {
		t.Fatalf("expected both files after discovery, got %v", got)
	}
	// One file has rejoined the series. A competing job for the same
	// series must still leave the interrupted job's files alone.
	tag, err := h.pool.Exec(ctx, `
		UPDATE media_files SET content_id=$2
		WHERE media_folder_id=$1 AND file_path LIKE '%S01E01.mkv' AND content_id IS NULL`,
		req.ScanFolderID, req.RequestedSeriesID)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("relinking the first episode: %v, %v", tag, err)
	}
	files := scanner.NewFileRepository(h.pool)
	if err := files.ClearSeriesForRefresh(ctx, req.ScanFolderID, req.ScanPath, req.CanonicalRootPath, req.RequestedSeriesID, "other-job"); err == nil {
		t.Fatal("another job cleared the partially relinked season")
	}
}

func (h *seriesRefreshHarness) rejectStaleRefreshAfterClear(t *testing.T, stale adminjob.ItemRefreshRequest, seriesID string) {
	t.Helper()
	ctx := t.Context()
	// The previous owner still has other content in the same library.
	// It cannot use this job's interrupted clear to rescan the scope.
	previous := "previous-" + seriesID
	stale.RequestedContentID, stale.RefreshContentID = previous, previous
	t.Cleanup(func() {
		_, _ = h.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id=$1`, previous)
	})
	if _, err := h.pool.Exec(ctx, `INSERT INTO media_items (content_id,type,title,status) VALUES ($1,'series','Previous','matched')`, previous); err != nil {
		t.Fatal(err)
	}
	if err := catalog.NewLibraryItemRepository(h.pool).Upsert(ctx, previous, stale.ScanFolderID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := h.refresh.Execute(ctx, stale, nil); err == nil || h.refreshed.contentID != "" {
		t.Fatal("obsolete job resumed a different series' cleared scope")
	}
}

// unlistedTVDB knows its show by ID, but its search never finds it.
type unlistedTVDB struct{ stubTVDB }

func (p *unlistedTVDB) Search(context.Context, metadata.SearchQuery) ([]metadata.SearchResult, error) {
	return nil, nil
}

// TestCompleteRefreshKeepsHandMatchedFolderVisibleDB covers #5337: an admin
// matches a folder no provider finds, whose failed first match is still backed
// off. A Complete Refresh clears the match and must return the folder to
// Unmatched Items instead of leaving its files unlinked until the back-off
// ends, also when a worker holds the root meanwhile.
func TestCompleteRefreshKeepsHandMatchedFolderVisibleDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	show := &unlistedTVDB{stubTVDB{tvdb: strconv.FormatInt(800_000_000+time.Now().UnixNano()%100_000_000, 10), title: "Real Title", year: 2020}}
	h := newSeriesRefreshHarness(t, dsn, show)
	root := t.TempDir()
	const file = "Odd Folder - S01E01.mkv"
	writeMovieFile(t, filepath.Join(root, "Odd Folder", "Season 01"), file)
	folder, err := h.folders.Create(ctx, catalog.CreateFolderInput{Name: "Unlisted " + show.tvdb, Type: "series", Paths: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	seriesID := "series-tvdb-" + show.tvdb
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = h.pool.Exec(cleanup, `
			DELETE FROM media_items WHERE content_id = $2
				OR content_id IN (SELECT content_id FROM media_item_libraries WHERE media_folder_id = $1)`, folder.ID, seriesID)
		_, _ = h.pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = $1`, folder.ID)
	})
	wantUnmatched := func(when string) (contentID string) {
		t.Helper()
		contentID = h.links(t, folder.ID)[file][0]
		statuses, err := h.items.GetStatusByIDs(ctx, []string{contentID})
		if err != nil {
			t.Fatal(err)
		}
		if statuses[contentID] != "unmatched" {
			t.Fatalf("%s: file linked to %q with status %q, want an unmatched series", when, contentID, statuses[contentID])
		}
		return contentID
	}

	if _, err := h.scan.ScanFolder(ctx, folder); err != nil {
		t.Fatal(err)
	}
	if err := h.worker.FlushTVQuietWindow(ctx, folder.ID, root); err != nil {
		t.Fatal(err)
	}
	if _, err := h.worker.ProcessAllByFolderAndPathPrefix(ctx, folder.ID, root, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.service.Process(ctx, metadata.ProcessRequest{
		ContentID: wantUnmatched("after the first match"), FolderID: strconv.Itoa(folder.ID),
		ProviderIDs: map[string]string{"tvdb": show.tvdb}, Mode: metadata.ModeIdentify,
	}); err != nil {
		t.Fatalf("match by hand: %v", err)
	}
	if got := h.links(t, folder.ID)[file][0]; got != seriesID {
		t.Fatalf("file linked to %q after the hand match, want %q", got, seriesID)
	}

	req, err := h.resolver.ResolveScope(ctx, seriesID, folder.ID, adminjob.ItemRefreshModeComplete)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.refresh.Execute(ctx, *req, nil); err != nil {
		t.Fatalf("complete refresh: %v", err)
	}
	wantUnmatched("after the complete refresh")

	// The refresh's matcher can claim the woken root before its scan queues it
	// again, which starts a quiet window. If the scan comes first, ending that
	// window must still make the root due.
	queue := metadata.NewSeriesRootMatchQueueRepository(h.pool)
	claim := func() []models.SeriesRootMatchJob {
		t.Helper()
		jobs, err := queue.ClaimByFolderAndPathPrefix(ctx, folder.ID, req.ScanPath, 1, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		return jobs
	}
	wake := func() {
		t.Helper()
		if err := queue.WakeInScope(ctx, folder.ID, req.ScanPath); err != nil {
			t.Fatal(err)
		}
	}
	scanned := func() {
		t.Helper()
		if err := queue.SyncInScope(ctx, folder.ID, req.ScanPath); err != nil {
			t.Fatal(err)
		}
		if _, err := queue.FlushQuietWindow(ctx, folder.ID, req.ScanPath); err != nil {
			t.Fatal(err)
		}
	}
	wake()
	scanned()
	held := claim()
	if len(held) != 1 {
		t.Fatalf("claimed %d woken roots after the scan queued them again, want 1", len(held))
	}

	// A worker that holds the root while a refresh wakes and scans it must not
	// put it back into back-off.
	wake()
	scanned()
	if err := queue.UpdateFailure(ctx, folder.ID, held[0].ObservedRootPath, held[0].LeaseToken, metadata.MatchFailure{Kind: metadata.MatchOutcomeNoCandidates}); err != nil {
		t.Fatal(err)
	}
	if len(claim()) != 1 {
		t.Fatal("the worker's failure backed the woken root off again")
	}
}

// TestFailedSaveAfterMoveKeepsFileVisibleDB covers #6051: a first match moves
// the scanned series to its provider ID, then the save fails. The file must
// still get an episode on the series it moved to. A new series becomes
// unmatched. One that was already matched stays matched and keeps its own
// episodes. A scoped retry of an unmatched series can join a matched one the
// same way.
func TestFailedSaveAfterMoveKeepsFileVisibleDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	nonce := time.Now().UnixNano() % 100_000_000
	for i, tc := range []struct {
		name, wantStatus string
		alreadyMatched   bool
		scopedRetry      bool
	}{
		{name: "new series", wantStatus: "unmatched"},
		{name: "joins a matched series", wantStatus: "matched", alreadyMatched: true},
		{name: "scoped retry joins a matched series", wantStatus: "matched", alreadyMatched: true, scopedRetry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			show := &stubTVDB{tvdb: strconv.FormatInt(900_000_000+nonce+int64(i), 10), title: "Moved Show", year: 2020}
			seriesID := "series-tvdb-" + show.tvdb
			h := newSeriesRefreshHarness(t, dsn, show)
			t.Cleanup(func() {
				_, _ = h.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, seriesID)
			})
			// match scans a new library holding one episode and runs its match.
			match := func(episode int) (folderID int, root, file string) {
				t.Helper()
				root = t.TempDir()
				file = fmt.Sprintf("Moved Show (2020) - S01E%02d.mkv", episode)
				writeMovieFile(t, filepath.Join(root, "Moved Show (2020)", "Season 01"), file)
				folder, err := h.folders.Create(ctx, catalog.CreateFolderInput{
					Name: fmt.Sprintf("Moved %s %d", show.tvdb, episode), Type: "series", Paths: []string{root}})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					_, _ = h.pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folder.ID)
				})
				if _, err := h.scan.ScanFolder(ctx, folder); err != nil {
					t.Fatal(err)
				}
				if _, err := h.pool.Exec(ctx, `UPDATE series_root_match_queue SET available_at = NOW() WHERE media_folder_id = $1`, folder.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := h.worker.ProcessAllByFolderAndPathPrefix(ctx, folder.ID, root, time.Time{}); err != nil {
					t.Fatal(err)
				}
				return folder.ID, root, file
			}

			if tc.alreadyMatched {
				match(1)
			}
			// Postgres refuses a NUL, so the item write fails after the move.
			const unsavable = "\x00"
			if tc.scopedRetry {
				show.title = "Unrelated"
			} else {
				show.overview = unsavable
			}
			folderID, root, file := match(7)
			if tc.scopedRetry {
				if got := h.links(t, folderID)[file]; got[0] == seriesID || got[1] == "" {
					t.Fatalf("file linked to %v before the retry, want an unmatched series with an episode", got)
				}
				show.title, show.overview = "Moved Show", unsavable
				// The pass leaves out titles that wait in the queue.
				if _, err := h.pool.Exec(ctx, `DELETE FROM series_root_match_queue WHERE media_folder_id = $1`, folderID); err != nil {
					t.Fatal(err)
				}
				retried, unmatched, err := h.worker.RetryUnmatchedItemsByFolderAndPathPrefix(ctx, folderID, root)
				if err != nil || retried != 1 || unmatched != 1 {
					t.Fatalf("scoped retry = %d retried, %d unmatched, %v; want 1, 1", retried, unmatched, err)
				}
			}

			want := [2]string{seriesID, fmt.Sprintf("episode-tvdb-%s-1-7", show.tvdb)}
			if got := h.links(t, folderID)[file]; got != want {
				t.Errorf("file linked to %v, want %v", got, want)
			}
			var status string
			var providerEpisodes int
			if err := h.pool.QueryRow(ctx, `
				SELECT status, (SELECT COUNT(*) FROM episodes WHERE series_id = $1 AND title IN ('Episode 1', 'Episode 2') AND metadata_source <> 'scanner_fallback')
				FROM media_items WHERE content_id = $1`, seriesID).Scan(&status, &providerEpisodes); err != nil {
				t.Fatal(err)
			}
			if status != tc.wantStatus {
				t.Errorf("series status = %q, want %q", status, tc.wantStatus)
			}
			if tc.alreadyMatched && providerEpisodes != 2 {
				t.Errorf("series kept %d of its 2 episodes", providerEpisodes)
			}
		})
	}
}

// A film and a show can share title, year and folder. When only its match says
// that a file is the film, the show's arrival and the film's own Complete
// Refresh must both leave it there: a film without files is deleted, edits and all.
func TestMatchedFilmOutlivesShowInItsFolderDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	nonce := time.Now().UnixNano() % 50_000_000
	for i, tc := range []struct {
		name, episode string
		films         []string
		oldRow        bool // the film's row is from before base_type was recorded
	}{
		{name: "two versions", films: []string{"Shared Show (2020) [1080p].mkv", "Shared Show (2020) [2160p].mkv"}, episode: "Shared Show - S01E01.mkv"},
		{name: "season folder", films: []string{"Shared Show (2020) [1080p].mkv", "Shared Show (2020) [2160p].mkv"}, episode: "Season 01/Shared Show - S01E01.mkv"},
		{name: "edition", films: []string{"Shared Show (2020) - Extended.mkv"}, episode: "Season 01/Shared Show - S01E01.mkv"},
		{name: "title and year", films: []string{"Shared Show (2020).mkv"}, episode: "Season 01/Shared Show - S01E01.mkv"},
		{name: "old row", films: []string{"Shared Show (2020).mkv"}, episode: "Season 01/Shared Show - S01E01.mkv", oldRow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			id := strconv.FormatInt(760_000_000+nonce+int64(i), 10)
			h := newSeriesRefreshHarness(t, dsn, &showAndFilmTMDB{
				stubTVDB: stubTVDB{tvdb: id, title: "Shared Show", year: 2020}, film: "Shared Show", filmYear: 2020, filmIDs: map[string]string{"tmdb": id}})
			ctx := t.Context()
			root := t.TempDir()
			dir := filepath.Join(root, "Shared Show (2020)")
			folder, err := h.folders.Create(ctx, catalog.CreateFolderInput{Name: "Film before show " + id, Type: "mixed", Paths: []string{root}})
			if err != nil {
				t.Fatal(err)
			}
			seriesID, movieID := "series-tvdb-"+id, "movie-tmdb-"+id
			t.Cleanup(func() {
				cleanup := context.Background()
				_, _ = h.pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{seriesID, movieID})
				_, _ = h.pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = $1`, folder.ID)
			})
			want := map[string][2]string{}
			var paths []string
			for _, name := range tc.films {
				want[name] = [2]string{movieID, ""}
				paths = append(paths, filepath.Join(dir, name))
			}
			check := func(when string) {
				t.Helper()
				if got := h.links(t, folder.ID); !maps.Equal(got, want) {
					t.Errorf("%s: files are linked to %v, want %v", when, got, want)
				}
				if film, err := h.items.GetByID(ctx, movieID); err != nil || film.Title != "Edited" {
					t.Errorf("%s: the film is %+v, %v; want its edited title", when, film, err)
				}
			}
			h.addAndMatch(t, folder, root, paths...)
			if _, err := h.pool.Exec(ctx, `UPDATE media_items SET title = 'Edited', locked_fields = ARRAY[$2::int] WHERE content_id = $1`, movieID, int(metadata.FieldName)); err != nil {
				t.Fatal(err)
			}
			h.addAndMatch(t, folder, root, filepath.Join(dir, tc.episode))
			want[filepath.Base(tc.episode)] = [2]string{seriesID, "episode-tvdb-" + id + "-1-1"}
			check("after the show arrived")
			h.addAndMatch(t, folder, root)
			check("after another scan")
			if tc.oldRow {
				if _, err := h.pool.Exec(ctx, `UPDATE media_files SET base_type = '' WHERE content_id = $1`, movieID); err != nil {
					t.Fatal(err)
				}
			}
			for _, target := range []string{movieID, seriesID} {
				req, err := h.resolver.ResolveScope(ctx, target, 0, adminjob.ItemRefreshModeComplete)
				if err != nil {
					t.Fatal(err)
				}
				req.JobID = "refresh-" + target
				if _, err := h.refresh.Execute(ctx, *req, nil); err != nil {
					t.Errorf("complete refresh of %s: %v", target, err)
				}
				check("after a complete refresh of " + target)
			}
		})
	}
}

// An older server could put a show's episodes on the film in their folder. Then
// there is no show to refresh, so a Complete Refresh of the film sends them to
// their show, except a file that an admin gave to the film.
func TestFilmRefreshReturnsEpisodesToShowDB(t *testing.T) {
	const first, second, given = "Shared Show - S01E01.mkv", "Shared Show - S01E02.mkv", "Shared Show - S01E03.mkv"
	for _, tc := range []struct {
		name, dir     string
		episodesFirst bool // the film's oldest file is then an episode
	}{
		{"film first", "Shared Show (2020)", false},
		{"episodes first", "Shared Show (2020)", true},
		{"folder without a year", "Shared Show", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, folder, root, id := sharedTitle(t, "Another Film", 2001)
			dir, film := filepath.Join(root, tc.dir), "Another Film (2001) {tmdb-"+id+"}.mkv"
			movieID, seriesID := "movie-tmdb-"+id, "series-tvdb-"+id
			filmPath := filepath.Join(dir, film)
			episodes := []string{filepath.Join(dir, "Season 01", first), filepath.Join(dir, "Season 01", second), filepath.Join(dir, "Season 01", given)}
			if tc.episodesFirst {
				h.addAndMatch(t, folder, root, episodes...)
				h.addAndMatch(t, folder, root, filmPath)
			} else {
				h.addAndMatch(t, folder, root, filmPath)
				h.addAndMatch(t, folder, root, episodes...)
			}
			for _, statement := range []string{
				`UPDATE media_files SET content_id = '` + movieID + `', episode_id = NULL, season_number = NULL, episode_number = NULL WHERE media_folder_id = $1`,
				`DELETE FROM media_items WHERE content_id = '` + seriesID + `' AND $1 > 0`,
				`INSERT INTO media_identity_overrides (media_folder_id, scope, file_path, forced_type) SELECT $1, 'file', file_path, 'movie' FROM media_files WHERE media_folder_id = $1 AND file_path LIKE '%S01E03%'`,
			} {
				if _, err := h.pool.Exec(t.Context(), statement, folder.ID); err != nil {
					t.Fatal(err)
				}
			}
			h.completeRefresh(t, movieID)
			h.expectOwners(t, folder.ID, "after the film's refresh", map[string]string{film: movieID, first: "", second: "", given: movieID})
			if _, err := h.pool.Exec(t.Context(), `UPDATE series_root_match_queue SET available_at = NOW() WHERE media_folder_id = $1`, folder.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := h.worker.ProcessAllByFolderAndPathPrefix(t.Context(), folder.ID, root, time.Time{}); err != nil {
				t.Fatal(err)
			}
			h.expectKinds(t, folder.ID, "after matching", map[string]string{film: "movie", first: "series", second: "series", given: "movie"})
		})
	}
}

// Matching follows the show's claim for a stray video, which moved-file
// recognition does not ask, so a renamed one loses its link in the scan. The
// matching that belongs to the same scan must give it back.
func TestRenamedStrayVideoStaysWithShowDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	id := strconv.FormatInt(770_000_000+time.Now().UnixNano()%50_000_000, 10)
	h := newSeriesRefreshHarness(t, dsn, &stubTVDB{tvdb: id, title: "Shared Show", year: 2020})
	root := t.TempDir()
	dir := filepath.Join(root, "Shared Show (2020)")
	folder, err := h.folders.Create(t.Context(), catalog.CreateFolderInput{Name: "Renamed stray " + id, Type: "mixed", Paths: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	seriesID := "series-tvdb-" + id
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = h.pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = $1`, seriesID)
		_, _ = h.pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = $1`, folder.ID)
	})
	h.addAndMatch(t, folder, root, filepath.Join(dir, "Season 01", "Shared Show - S01E01.mkv"), filepath.Join(dir, "sample.mkv"))
	if got := h.links(t, folder.ID)["sample.mkv"][0]; got != seriesID {
		t.Fatalf("the sample is on %q, want %q", got, seriesID)
	}
	if err := os.Rename(filepath.Join(dir, "sample.mkv"), filepath.Join(dir, "003.mkv")); err != nil {
		t.Fatal(err)
	}
	h.addAndMatch(t, folder, root)
	if got := h.links(t, folder.ID); got["003.mkv"][0] != seriesID || got["Shared Show - S01E01.mkv"][0] != seriesID {
		t.Errorf("after the rename the files are on %v, want %s", got, seriesID)
	}
}

// sharedTitle is a mixed library whose provider knows a show and a film.
func sharedTitle(t *testing.T, film string, year int) (h *seriesRefreshHarness, folder *models.MediaFolder, root, id string) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	id = strconv.FormatInt(780_000_000+time.Now().UnixNano()%19_000_000, 10)
	h = newSeriesRefreshHarness(t, dsn, &showAndFilmTMDB{
		stubTVDB: stubTVDB{tvdb: id, title: "Shared Show", year: 2020}, film: film, filmYear: year, filmIDs: map[string]string{"tmdb": id}})
	root = t.TempDir()
	folder, err := h.folders.Create(t.Context(), catalog.CreateFolderInput{Name: "Shared title " + id, Type: "mixed", Paths: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = h.pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id IN (
			SELECT content_id FROM media_item_libraries WHERE media_folder_id = $1)`, folder.ID)
		_, _ = h.pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = $1`, folder.ID)
	})
	return h, folder, root, id
}

func (h *seriesRefreshHarness) expectOwners(t *testing.T, folderID int, when string, want map[string]string) {
	t.Helper()
	for name, link := range h.links(t, folderID) {
		if link[0] != want[name] {
			t.Errorf("%s: %s is on %q, want %q", when, name, link[0], want[name])
		}
	}
}

// expectKinds checks the type of the item each file is on.
func (h *seriesRefreshHarness) expectKinds(t *testing.T, folderID int, when string, want map[string]string) {
	t.Helper()
	for name, link := range h.links(t, folderID) {
		item, err := h.items.GetByID(t.Context(), link[0])
		if err != nil || item.Type != want[name] {
			t.Errorf("%s: %s is on %q (%v), want a %s", when, name, link[0], err, want[name])
		}
	}
}

func (h *seriesRefreshHarness) completeRefresh(t *testing.T, contentID string) {
	t.Helper()
	req, err := h.resolver.ResolveScope(t.Context(), contentID, 0, adminjob.ItemRefreshModeComplete)
	if err != nil {
		t.Fatal(err)
	}
	req.JobID = "refresh-" + contentID
	if _, err := h.refresh.Execute(t.Context(), *req, nil); err != nil {
		t.Errorf("complete refresh of %s: %v", contentID, err)
	}
}

// The film queue runs at once, while a show waits until its folder is quiet. A
// film with the show's title must not get the show's samples and oddly named
// episodes meanwhile, nor later because it was there first.
func TestStrayVideoNeverBecomesTheFilmOfItsNameDB(t *testing.T) {
	const episode, numbered, sample = "Shared Show - S01E01.mkv", "Shared Show (2020) - S01E02 - Title [2160p].mkv", "sample.mkv"
	versions := []string{"Shared Show (2020) [1080p].mkv", "Shared Show (2020) [2160p].mkv"}
	for _, filmFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("film first %t", filmFirst), func(t *testing.T) {
			h, folder, root, id := sharedTitle(t, "Shared Show", 2020)
			dir := filepath.Join(root, "Shared Show (2020)")
			show, film := "series-tvdb-"+id, "movie-tmdb-"+id
			want := map[string]string{episode: show, numbered: show, sample: show}
			if filmFirst {
				h.addAndMatch(t, folder, root, filepath.Join(dir, versions[0]))
				h.addAndMatch(t, folder, root, filepath.Join(dir, versions[1]))
				h.addAndMatch(t, folder, root, filepath.Join(dir, "Season 01", episode))
				want[versions[0]], want[versions[1]] = film, film
				h.addAndMatch(t, folder, root, filepath.Join(dir, numbered), filepath.Join(dir, sample))
			} else {
				for _, path := range []string{filepath.Join("Season 01", episode), numbered, sample} {
					writeMovieFile(t, filepath.Dir(filepath.Join(dir, path)), filepath.Base(path))
				}
				if _, err := h.scan.ScanFolder(t.Context(), folder); err != nil {
					t.Fatal(err)
				}
				// Only the films are due.
				if _, err := h.worker.ProcessAllByFolderAndPathPrefix(t.Context(), folder.ID, root, time.Time{}); err != nil {
					t.Fatal(err)
				}
			}
			if !filmFirst {
				// Still queued, so they are not lost if the show never matches.
				var waiting int
				if err := h.pool.QueryRow(t.Context(), `SELECT COUNT(*) FROM movie_match_queue WHERE media_folder_id = $1`, folder.ID).Scan(&waiting); err != nil || waiting != 2 {
					t.Errorf("%d files wait for the show, %v; want 2", waiting, err)
				}
			}
			h.addAndMatch(t, folder, root)
			h.expectOwners(t, folder.ID, "after the scans", want)
			h.completeRefresh(t, show)
			h.expectOwners(t, folder.ID, "after a complete refresh of the show", want)
		})
	}
}

// An Identify can leave a film on the content ID of another one. When that
// other film arrives, it gets an item of its own.
func TestNewFilmLeavesMatchedFilmOnItsIDAloneDB(t *testing.T) {
	h, folder, root, id := sharedTitle(t, "Another Film", 2001)
	holder := "movie-tmdb-" + id
	if _, err := h.pool.Exec(t.Context(), `INSERT INTO media_items (content_id, type, title, status, tmdb_id, genres) VALUES ($1, 'movie', 'Edited', 'matched', '9' || $2, '{}')`, holder, id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = h.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, holder)
	})
	name := "Another Film (2001) {tmdb-" + id + "}.mkv"
	h.addAndMatch(t, folder, root, filepath.Join(root, "Another Film (2001)", name))
	item, err := h.items.GetByID(t.Context(), holder)
	if err != nil || item.Title != "Edited" || item.TmdbID != "9"+id || item.Status != "matched" {
		t.Errorf("the item on the film's ID is now %+v, %v", item, err)
	}
	if got := h.links(t, folder.ID)[name][0]; got == "" || got == holder {
		t.Errorf("the film is on %q, want an item of its own", got)
	}
}

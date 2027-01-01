package metadata_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/libraryingest"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/metadata/nfo"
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

// A channel keeps its series identity across providers, but each provider
// numbers its uploads differently.
type channelProvider struct {
	slug, id string
	episodes []metadata.EpisodeResult
}

func (p channelProvider) Slug() string { return p.slug }
func (p channelProvider) Name() string { return p.slug }
func (p channelProvider) ids() map[string]string {
	return map[string]string{p.slug: p.id, "imdb": "tt" + p.id}
}
func (p channelProvider) Search(context.Context, metadata.SearchQuery) ([]metadata.SearchResult, error) {
	return []metadata.SearchResult{{Name: "Sample Channel", ProviderIDs: p.ids(), Provider: p.slug}}, nil
}
func (p channelProvider) GetMetadata(context.Context, metadata.MetadataRequest) (*metadata.MetadataResult, error) {
	return &metadata.MetadataResult{HasMetadata: true, Title: "Sample Channel", ProviderIDs: p.ids()}, nil
}
func (p channelProvider) GetSeasons(context.Context, metadata.SeasonsRequest) ([]metadata.SeasonResult, error) {
	return []metadata.SeasonResult{{SeasonNumber: p.episodes[0].SeasonNumber, Episodes: p.episodes}}, nil
}
func (p channelProvider) GetEpisodes(_ context.Context, req metadata.EpisodesRequest) ([]metadata.EpisodeResult, error) {
	if req.SeasonNumber == p.episodes[0].SeasonNumber {
		return p.episodes, nil
	}
	return nil, nil
}

// A Complete Refresh after a provider switch must take each viewer's state to
// the episode the file is on now, and never to another one. The scan links a
// file by date to the new episode itself, or back to the old one when the
// folder names the old provider's ID, so the two cases reach different code.
func TestCompleteRefreshDatedEpisodeDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	const (
		question = "2020-01-02 - Why does this work [a1BcD2Ef0Gh].mkv"
		evening  = "2020-01-02 - Evening build [b1BcD2Ef0Gh].mkv"
		stream   = "2020-01-03 - Livestream [c1BcD2Ef0Gh].mkv"
	)
	upload := func(season, episode int, date, title string) metadata.EpisodeResult {
		return metadata.EpisodeResult{SeasonNumber: season, EpisodeNumber: episode, AirDate: date, Title: title}
	}
	for i, tc := range []struct {
		name   string
		tagged bool
		// Another file, without an episode now, was played as the old episode.
		otherPlay bool
		old, new  []metadata.EpisodeResult
		// Each file's numbers after the refresh, 0 when its state has to stay
		// on the old episode.
		want map[string]int
	}{
		{
			name: "scan moved the files",
			old: []metadata.EpisodeResult{
				upload(2020, 1, "2020-01-02", "Why does this work?"),
				upload(2020, 2, "2020-01-02", "Evening build"),
				upload(2020, 3, "2020-01-03", "Livestream"),
			},
			new: []metadata.EpisodeResult{
				upload(1, 2020010201, "2020-01-02", "Evening build"),
				upload(1, 2020010202, "2020-01-02", "Why does this work?"),
				// Which of these the file is can't be told.
				upload(1, 2020010301, "2020-01-03", "Livestream"),
				upload(1, 2020010302, "2020-01-03", "Livestream"),
			},
			want: map[string]int{question: 2020010202, evening: 2020010201, stream: 0},
		},
		{
			name: "scan kept the old episode", tagged: true,
			old:  []metadata.EpisodeResult{upload(2020, 1, "2020-01-02", "Why does this work?")},
			new:  []metadata.EpisodeResult{upload(1, 2020010201, "2020-01-02", "Why does this work?")},
			want: map[string]int{question: 2020010201},
		},
		{
			name: "old episode was another file's too", tagged: true, otherPlay: true,
			old:  []metadata.EpisodeResult{upload(2020, 1, "2020-01-02", "Why does this work?")},
			new:  []metadata.EpisodeResult{upload(1, 2020010201, "2020-01-02", "Why does this work?")},
			want: map[string]int{question: 0},
		},
		{
			name: "old episode has another title", tagged: true,
			old:  []metadata.EpisodeResult{upload(2020, 1, "2020-01-02", "Morning build")},
			new:  []metadata.EpisodeResult{upload(1, 2020010201, "2020-01-02", "Why does this work?")},
			want: map[string]int{question: 0},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			id := strconv.FormatInt(600_000_000+time.Now().UnixNano()%100_000_000/10*10+int64(i), 10)
			for n := range tc.old {
				tc.old[n].ProviderIDs = map[string]string{"tvdb": fmt.Sprintf("%s%d", id, n)}
			}
			h := newSeriesRefreshHarness(t, dsn, channelProvider{"tvdb", id, tc.old})
			h.refreshed.live = h.service
			root := t.TempDir()
			dir := filepath.Join(root, "Sample Channel")
			if tc.tagged {
				dir += " {tvdb-" + id + "}"
			}
			for file := range tc.want {
				writeFixtureFile(t, filepath.Join(dir, file), file+id)
			}
			// A channel downloader's NFO, numbered like neither provider.
			writeFixtureFile(t, filepath.Join(dir, strings.TrimSuffix(question, ".mkv")+".nfo"),
				"<episodedetails><title>Why does this work?</title><season>2020</season><episode>9</episode><aired>2020-01-02</aired></episodedetails>")
			folder, err := h.folders.Create(ctx, catalog.CreateFolderInput{Name: "Channel " + id, Type: "series", Paths: []string{root}})
			if err != nil {
				t.Fatal(err)
			}
			seriesID := "series-tvdb-" + id
			var userID, installation int
			t.Cleanup(func() {
				bg := context.Background()
				_, _ = h.pool.Exec(bg, "DELETE FROM users WHERE id=$1", userID)
				_, _ = h.pool.Exec(bg, "DELETE FROM media_items WHERE content_id=$2 OR content_id IN (SELECT content_id FROM media_item_libraries WHERE media_folder_id=$1)", folder.ID, seriesID)
				_, _ = h.pool.Exec(bg, "DELETE FROM media_folders WHERE id=$1", folder.ID)
				_, _ = h.pool.Exec(bg, "DELETE FROM plugin_installations WHERE id=$1", installation)
			})
			if _, err := h.scan.ScanFolder(ctx, folder); err != nil {
				t.Fatal(err)
			}
			if err := h.worker.FlushTVQuietWindow(ctx, folder.ID, root); err != nil {
				t.Fatal(err)
			}
			if _, err := h.worker.ProcessAllByFolderAndPathPrefix(ctx, folder.ID, root, time.Time{}); err != nil {
				t.Fatal(err)
			}
			if err := h.pool.QueryRow(ctx, "INSERT INTO users(username,role) VALUES($1,'user') RETURNING id", "channel-"+id).Scan(&userID); err != nil {
				t.Fatal(err)
			}
			before := h.links(t, folder.ID)
			for file := range tc.want {
				if before[file][0] != seriesID || before[file][1] == "" {
					t.Fatalf("initial link of %s: %v", file, before[file])
				}
				// Two profiles at different positions, named after the file.
				if _, err := h.pool.Exec(ctx, `
					WITH p AS (
						INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds)
						SELECT $1, $3 || profile, $2, 40 + profile, 120 FROM generate_series(1, 2) AS profile
						RETURNING user_id, profile_id, media_item_id
					), r AS (
						INSERT INTO user_ratings (user_id, profile_id, media_item_id, rating)
						SELECT user_id, profile_id, media_item_id, 8 FROM p
					), f AS (
						INSERT INTO user_favorites (user_id, profile_id, media_item_id)
						SELECT user_id, profile_id, media_item_id FROM p
					)
					INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, completed)
					SELECT gen_random_uuid()::text, user_id, profile_id, media_item_id, true FROM p`, userID, before[file][1], file); err != nil {
					t.Fatal(err)
				}
			}
			if tc.otherPlay {
				if _, err := h.pool.Exec(ctx, `
					WITH f AS (INSERT INTO media_files (media_folder_id, file_path, file_size) VALUES ($1, '/other/' || $2, 1) RETURNING id)
					INSERT INTO admin_playback_history (session_id, user_id, profile_id, media_item_id, media_file_id, play_method, started_at, ended_at)
					SELECT 'channel-' || $2, $3, 'other', $4, id, 'direct', now(), now() FROM f`, folder.ID, id, userID, before[question][1]); err != nil {
					t.Fatal(err)
				}
			}
			if err := h.pool.QueryRow(ctx, `INSERT INTO plugin_installations (plugin_id,version,install_path)
				VALUES ($1,'1','fixture') RETURNING id`, "channel-"+id).Scan(&installation); err != nil {
				t.Fatal(err)
			}
			if err := metadata.NewChainRepository(h.pool).SetChain(ctx, folder.ID, []metadata.ChainEntry{
				{PluginInstallationID: installation, ContentLevel: "episode", CapabilityID: "uploads", Enabled: true},
				{PluginInstallationID: installation, ContentLevel: "episode", CapabilityID: "tvdb", Priority: 1},
			}); err != nil {
				t.Fatal(err)
			}
			h.service.SetStaticProviders("en", nfo.NewProvider(), channelProvider{"uploads", id, tc.new})
			refresh := func(job string) {
				t.Helper()
				req, err := h.resolver.ResolveScope(ctx, seriesID, folder.ID, adminjob.ItemRefreshModeComplete)
				if err != nil {
					t.Fatal(err)
				}
				req.JobID = job + id
				if _, err := h.refresh.Execute(ctx, *req, nil); err != nil {
					t.Fatal(err)
				}
				links := h.links(t, folder.ID)
				for file, number := range tc.want {
					want := before[file][1]
					if number != 0 {
						ep, err := catalog.NewEpisodeRepository(h.pool).GetBySeriesAndNumber(ctx, seriesID, 1, number)
						if err != nil {
							t.Fatal(err)
						}
						want = ep.ContentID
						if links[file][1] != want {
							t.Errorf("%s is on %q, want %s", file, links[file][1], want)
						}
					}
					var kept int
					if err := h.pool.QueryRow(ctx, `
						SELECT count(*) FROM user_watch_progress p
						JOIN user_watch_history h USING (user_id, profile_id, media_item_id)
						JOIN user_ratings r USING (user_id, profile_id, media_item_id)
						JOIN user_favorites f USING (user_id, profile_id, media_item_id)
						WHERE p.user_id = $1 AND p.media_item_id = $2 AND p.profile_id = $3 || (p.position_seconds - 40)::int`,
						userID, want, file).Scan(&kept); err != nil {
						t.Fatal(err)
					}
					if kept != 2 {
						t.Errorf("%s: %d of 2 profiles have their state on %s", file, kept, want)
					}
				}
			}
			refresh("first-")
			// An earlier Complete Refresh, or one that stopped halfway, left
			// state on the old episode. The next one, a new job, brings it back.
			for _, table := range []string{"user_watch_progress", "user_watch_history", "user_ratings", "user_favorites"} {
				if _, err := h.pool.Exec(ctx, "UPDATE "+table+" SET media_item_id = $1 WHERE user_id = $2 AND profile_id LIKE $3 || '%'",
					before[question][1], userID, question); err != nil {
					t.Fatal(err)
				}
			}
			refresh("second-")
		})
	}
}

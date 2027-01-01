package metadata_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/libraryingest"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/metadata/nfo"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/notifications"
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
	ingest    *libraryingest.Executor
	resolver  *adminjob.ItemRefreshResolver
	refresh   *adminjob.ItemRefreshExecutor
	refreshed *recordedRefresh
	events    *recordedEvents
	changes   <-chan notifications.Envelope
}

// recordedEvents is the event bus of the item refreshes.
type recordedEvents struct {
	published []cache.Event
	// failNext fails the next publish, as a lost Redis connection does.
	failNext bool
}

func (b *recordedEvents) Publish(_ context.Context, _ string, event cache.Event) error {
	if b.failNext {
		b.failNext = false
		return errors.New("event bus unavailable")
	}
	b.published = append(b.published, event)
	return nil
}
func (*recordedEvents) Subscribe(context.Context, string, cache.EventHandler) error { return nil }
func (*recordedEvents) Close() error                                                { return nil }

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
	refreshed, events := &recordedRefresh{}, &recordedEvents{}
	ingest := libraryingest.NewExecutor(scan, worker, folders, skipped, events, nil)

	hub := notifications.NewHub("test", nil)
	changes, unsubscribe := hub.Subscribe()
	t.Cleanup(unsubscribe)
	refresh := adminjob.NewItemRefreshExecutor(folders, files, rootClaims, catalog.NewGroupClaimRepository(pool), skipped,
		seasons, episodes, ingest, scanqueue.NewRepository(pool), refreshed, events, hub)
	refresh.SetItemStatusReader(items)
	refresh.SetSeriesRootWaker(seriesQueue)
	return &seriesRefreshHarness{
		pool: pool, service: service, items: items, folders: folders, scan: scan, worker: worker, ingest: ingest,
		resolver:  adminjob.NewItemRefreshResolver(items, seasons, episodes, folders, files),
		refresh:   refresh,
		refreshed: refreshed,
		events:    events,
		changes:   changes,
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

// wantAnnounced checks the titles whose cached Home rows the item refresh
// dropped on every server, and that open apps were told about the same ones.
func (h *seriesRefreshHarness) wantAnnounced(t *testing.T, want ...string) {
	t.Helper()
	var announced []string
	for _, event := range h.events.published {
		if event.Type == cache.EventCatalogItemChanged {
			announced = append(announced, event.Payload)
		}
	}
	if !slices.Equal(announced, want) {
		t.Errorf("announced %v, want %v", announced, want)
	}
	var told []string
	for len(told) < len(want) {
		select {
		case change := <-h.changes:
			if change.Type == notifications.TypeCatalogItemChanged {
				told = append(told, change.ContentID)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("open apps were told about %v, want %v", told, want)
		}
	}
	if !slices.Equal(told, want) {
		t.Errorf("open apps were told about %v, want %v", told, want)
	}
}

// matchEpisode scans a new library holding one episode of Moved Show and runs
// its match.
func (h *seriesRefreshHarness) matchEpisode(t *testing.T, tvdb string, episode int) (folderID int, root, file string) {
	t.Helper()
	ctx := t.Context()
	root = t.TempDir()
	file = fmt.Sprintf("Moved Show (2020) - S01E%02d.mkv", episode)
	writeMovieFile(t, filepath.Join(root, "Moved Show (2020)", "Season 01"), file)
	folder, err := h.folders.Create(ctx, catalog.CreateFolderInput{
		Name: fmt.Sprintf("Moved %s %d", tvdb, episode), Type: "series", Paths: []string{root}})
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

// TestItemRefreshAnnouncesMergeDestinationDB covers #6052: refreshing an
// unmatched series that turns out to be one the catalog has merges it into
// that series, before the save that may still fail. Home rows can list only
// the series that is left, so the refresh must announce it as well.
func TestItemRefreshAnnouncesMergeDestinationDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	nonce := time.Now().UnixNano() % 100_000_000
	for i, tc := range []struct {
		name, overview string
		wantErr        bool
	}{
		{name: "refresh succeeds"},
		// Postgres refuses a NUL, so the item write fails after the merge.
		{name: "refresh fails after the merge", overview: "\x00", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			show := &stubTVDB{tvdb: strconv.FormatInt(700_000_000+nonce+int64(i), 10), title: "Moved Show", year: 2020}
			destination := "series-tvdb-" + show.tvdb
			h := newSeriesRefreshHarness(t, dsn, show)
			h.refreshed.live = h.service
			t.Cleanup(func() {
				_, _ = h.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, destination)
			})
			h.matchEpisode(t, show.tvdb, 1)
			show.title = "Unrelated"
			folderID, _, file := h.matchEpisode(t, show.tvdb, 7)
			source := h.links(t, folderID)[file][0]
			if source == "" || source == destination {
				t.Fatalf("file linked to %q before the refresh, want an unmatched series", source)
			}

			show.title, show.overview = "Moved Show", tc.overview
			req, err := h.resolver.ResolveForLibrary(ctx, source, folderID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := h.refresh.Execute(ctx, *req, nil); (err != nil) != tc.wantErr {
				t.Fatalf("refresh error = %v, want error %v", err, tc.wantErr)
			}
			if got := h.links(t, folderID)[file][0]; got != destination {
				t.Fatalf("file linked to %q after the refresh, want %q", got, destination)
			}
			h.wantAnnounced(t, source, destination)
		})
	}
}

// TestItemRefreshAnnouncesMergeDuringScanDB is the case of #6052 where the
// scan that starts the refresh merges a movie into one of another library.
func TestItemRefreshAnnouncesMergeDuringScanDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	for _, tc := range []struct {
		name string
		// repair leaves the merge to the scan's duplicate repair. Otherwise an
		// admin corrects the movie's NFO to the ID of the other one.
		repair bool
		// scanFails fails the scan step after it merged the movie.
		scanFails bool
	}{
		{name: "corrected NFO"},
		{name: "corrected NFO, then the scan fails", scanFails: true},
		{name: "duplicate repair", repair: true},
	} {
		t.Run(tc.name, func(t *testing.T) { testMergeDuringScan(t, dsn, tc.repair, tc.scanFails) })
	}
}

func testMergeDuringScan(t *testing.T, dsn string, repair, scanFails bool) {
	ctx := t.Context()
	h := newSeriesRefreshHarness(t, dsn)
	metadata.ResolveProvidersForTest(h.service, nfo.NewProvider())
	h.service.SetLocalSidecarStore(metadata.NewLocalSidecarRepository(h.pool))
	h.ingest.SetLocalSidecarChecker(h.service)
	h.refreshed.live = h.service
	nonce := time.Now().UnixNano() % 100_000_000
	source, destination := fmt.Sprintf("movie-tmdb-%d", 500_000_000+nonce), fmt.Sprintf("movie-tmdb-%d", 600_000_000+nonce)
	t.Cleanup(func() {
		_, _ = h.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id IN ($1, $2)`, source, destination)
	})
	const file = "Harbor Lights (2020).mkv"
	writeNFO := func(root, contentID string) {
		t.Helper()
		body := `<movie><title>Harbor Lights</title><year>2020</year><uniqueid type="tmdb" default="true">` +
			strings.TrimPrefix(contentID, "movie-tmdb-") + `</uniqueid></movie>`
		if err := os.WriteFile(filepath.Join(root, "Harbor Lights (2020)", "movie.nfo"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	addLibrary := func(contentID string) (folderID int, root string) {
		t.Helper()
		root = t.TempDir()
		writeMovieFile(t, filepath.Join(root, "Harbor Lights (2020)"), file)
		writeNFO(root, contentID)
		folder, err := h.folders.Create(ctx, catalog.CreateFolderInput{Name: "Merged " + contentID, Type: "movies", Paths: []string{root}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = h.pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folder.ID)
		})
		if _, err := h.scan.ScanFolder(ctx, folder); err != nil {
			t.Fatal(err)
		}
		if _, err := h.worker.ProcessAllByFolderAndPathPrefix(ctx, folder.ID, root, time.Time{}); err != nil {
			t.Fatal(err)
		}
		if got := h.links(t, folder.ID)[file][0]; got != contentID {
			t.Fatalf("file linked to %q after its first match, want %q", got, contentID)
		}
		return folder.ID, root
	}
	addLibrary(destination)
	folderID, root := addLibrary(source)

	if repair {
		// A movie from before provider IDs had a table of their own.
		if _, err := h.pool.Exec(ctx, `UPDATE media_items SET tmdb_id = $2 WHERE content_id = $1`,
			source, strings.TrimPrefix(destination, "movie-tmdb-")); err != nil {
			t.Fatal(err)
		}
		if _, err := h.pool.Exec(ctx, `DELETE FROM media_item_provider_ids WHERE content_id = $1`, source); err != nil {
			t.Fatal(err)
		}
	} else {
		writeNFO(root, destination)
	}
	req, err := h.resolver.ResolveForLibrary(ctx, source, folderID)
	if err != nil {
		t.Fatal(err)
	}
	h.events.failNext = scanFails
	// The metadata step finds the source gone, so the job may report a failure.
	_, err = h.refresh.Execute(ctx, *req, nil)
	if scanFails && (err == nil || !strings.HasPrefix(err.Error(), "scan scope: ")) {
		t.Fatalf("refresh error = %v, want the scan's", err)
	}
	if got := h.links(t, folderID)[file][0]; got != destination {
		t.Fatalf("file linked to %q after the refresh (error %v), want %q", got, err, destination)
	}
	h.wantAnnounced(t, source, destination)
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
			if tc.alreadyMatched {
				h.matchEpisode(t, show.tvdb, 1)
			}
			// Postgres refuses a NUL, so the item write fails after the move.
			const unsavable = "\x00"
			if tc.scopedRetry {
				show.title = "Unrelated"
			} else {
				show.overview = unsavable
			}
			folderID, root, file := h.matchEpisode(t, show.tvdb, 7)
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

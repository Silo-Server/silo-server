package adminjob

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/libraryingest"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/notifications"
	"github.com/Silo-Server/silo-server/internal/scanbatch"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/scanqueue"
)

type itemRefreshTestFolderRepo struct {
	folder *models.MediaFolder
	err    error
}

func (r *itemRefreshTestFolderRepo) GetByID(_ context.Context, id int) (*models.MediaFolder, error) {
	if r.err != nil {
		return nil, r.err
	}
	if r.folder == nil || r.folder.ID != id {
		return nil, errors.New("folder not found")
	}
	return r.folder, nil
}

type itemRefreshTestIngester struct {
	scanPath string
	runID    string
	result   *libraryingest.Result
	err      error
	// unlinked is set when the subtree was ingested as unlinked.
	unlinked bool
	// scans counts the subtree ingests; failScan, when set, fails that one.
	scans    int
	failScan int
}

func (s *itemRefreshTestIngester) IngestUnlinkedSubtree(ctx context.Context, folder *models.MediaFolder, subtreePath string) (*libraryingest.Result, error) {
	s.unlinked = true
	return s.IngestSubtree(ctx, folder, subtreePath)
}

func (s *itemRefreshTestIngester) IngestSubtree(ctx context.Context, _ *models.MediaFolder, subtreePath string) (*libraryingest.Result, error) {
	s.scans++
	if s.failScan != 0 && s.scans == s.failScan {
		return nil, errors.New("scan failed")
	}
	s.scanPath = subtreePath
	s.runID = scanbatch.RunID(ctx)
	if s.err != nil {
		return nil, s.err
	}
	if s.result != nil {
		return s.result, nil
	}
	return &libraryingest.Result{
		ScanResult:   &scanner.ScanResult{},
		MatchedFiles: 2,
	}, nil
}

type itemRefreshTestScanRuns struct {
	createdInput scanqueue.CreateInput
	// existing, when set, makes Create report the scope as already claimed.
	existing     *models.ScanRun
	startedID    string
	completedID  string
	failedID     string
	cancelledID  string
	failure      string
	startErr     error
	cancelErr    error
	cancelCtxErr error
	heartbeats   atomic.Int64
	// heartbeatErr, when set, is what every heartbeat reports.
	heartbeatErr error
}

func (r *itemRefreshTestScanRuns) TouchHeartbeat(_ context.Context, _ string, _ *time.Time) error {
	r.heartbeats.Add(1)
	return r.heartbeatErr
}

func (r *itemRefreshTestScanRuns) Create(_ context.Context, input scanqueue.CreateInput) (*models.ScanRun, bool, error) {
	r.createdInput = input
	if r.existing != nil {
		return r.existing, false, nil
	}
	return &models.ScanRun{ID: "admin-refresh-run", MediaFolderID: input.LibraryID, Mode: input.Mode, Path: input.Path}, true, nil
}

func (r *itemRefreshTestScanRuns) Start(_ context.Context, id string) (*models.ScanRun, error) {
	r.startedID = id
	if r.startErr != nil {
		return nil, r.startErr
	}
	return &models.ScanRun{ID: id, Status: scanqueue.StatusRunning}, nil
}

func (r *itemRefreshTestScanRuns) Complete(_ context.Context, id string, _ *time.Time, _ *events.ScanRunResult) (*models.ScanRun, error) {
	r.completedID = id
	return &models.ScanRun{ID: id, Status: scanqueue.StatusCompleted}, nil
}

func (r *itemRefreshTestScanRuns) Fail(_ context.Context, id string, _ *time.Time, message string) (*models.ScanRun, error) {
	r.failedID = id
	r.failure = message
	return &models.ScanRun{ID: id, Status: scanqueue.StatusFailed}, nil
}

func (r *itemRefreshTestScanRuns) MarkCancelled(ctx context.Context, id string) (*models.ScanRun, bool, error) {
	r.cancelledID = id
	r.cancelCtxErr = ctx.Err()
	if r.cancelErr != nil {
		return nil, false, r.cancelErr
	}
	return &models.ScanRun{ID: id, Status: scanqueue.StatusCancelled}, true, nil
}

type itemRefreshTestRefresher struct {
	targetType string
	contentID  string
	folderID   int
	reset      bool
	rebuilt    bool
	err        error
	// authorize, when set, stands in for a merge onto these libraries.
	authorize []int
}

func (r *itemRefreshTestRefresher) RefreshItem(_ context.Context, contentID string) error {
	r.contentID = contentID
	return nil
}

func (r *itemRefreshTestRefresher) RefreshItemForLibrary(_ context.Context, contentID string, folderID int) error {
	return r.RefreshTargetForLibrary(context.Background(), "item", contentID, folderID)
}

func (r *itemRefreshTestRefresher) RefreshTargetForLibrary(ctx context.Context, targetType, contentID string, folderID int) error {
	r.targetType = targetType
	r.contentID = contentID
	r.folderID = folderID
	if r.authorize != nil {
		if err := access.AuthorizeMetadataCurationLibraries(ctx, r.authorize); err != nil {
			return err
		}
	}
	return r.err
}

// A delegated curator's refresh job runs later, possibly on another node, so
// its scope must survive the job row and hold the refresh's merges to the
// curator's libraries. Admin and automatic jobs carry no scope.
func TestItemRefreshHoldsCuratorJobsToTheirLibraries(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		mode    ItemRefreshMode
		scope   *access.MetadataCurationScope
		merge   []int
		refused bool
	}{
		{"curator merge outside scope", "", &access.MetadataCurationScope{LibraryIDs: []int{3}}, []int{3, 4}, true},
		{"curator reset merge outside scope", ItemRefreshModeReset, &access.MetadataCurationScope{LibraryIDs: []int{3}}, []int{3, 4}, true},
		{"curator merge onto item in no library", "", &access.MetadataCurationScope{LibraryIDs: []int{3}}, []int{}, true},
		{"curator merge inside scope", "", &access.MetadataCurationScope{LibraryIDs: []int{3}}, []int{3}, false},
		{"unrestricted curator", "", &access.MetadataCurationScope{}, []int{3, 4}, false},
		{"admin or automatic job", "", nil, []int{4}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := json.Marshal(ItemRefreshRequest{
				RequestedContentID: "movie-1",
				RefreshContentID:   "movie-1",
				ScanFolderID:       3,
				ScanPath:           "/media/movie",
				Mode:               tc.mode,
				CurationScope:      tc.scope,
			})
			if err != nil {
				t.Fatal(err)
			}
			var req ItemRefreshRequest
			if err := json.Unmarshal(payload, &req); err != nil {
				t.Fatal(err)
			}
			refresher := &itemRefreshTestRefresher{authorize: tc.merge}
			executor := newItemRefreshTestExecutor(&itemRefreshTestIngester{}, &itemRefreshTestScanRuns{}, refresher, nil)
			_, err = executor.Execute(context.Background(), req, nil)
			if refused := errors.Is(err, access.ErrMetadataCurationScope); refused != tc.refused || (!tc.refused && err != nil) {
				t.Fatalf("Execute() error = %v, want refused=%v", err, tc.refused)
			}
		})
	}
}

// A refresh can save the item, or move it to another content ID, and then fail
// on a later write, such as a season. The cached rails and the open apps must
// still drop what they show for it.
func TestItemRefreshClearsCachedRailsWhenMetadataFails(t *testing.T) {
	t.Parallel()

	failed := errors.New("persist seasons and episodes")
	bus := &libraryRefreshTestEventBus{}
	executor := newItemRefreshTestExecutor(&itemRefreshTestIngester{}, &itemRefreshTestScanRuns{}, &itemRefreshTestRefresher{err: failed}, bus)
	executor.realtimeHub = notifications.NewHub("node-a", nil)
	changes, unsubscribe := executor.realtimeHub.Subscribe()
	defer unsubscribe()
	var evicted []string
	executor.evictRails = func(ids ...string) { evicted = append(evicted, ids...) }

	_, err := executor.Execute(t.Context(), ItemRefreshRequest{
		RequestedContentID: "episode-1",
		RefreshContentID:   "series-1",
		ScanFolderID:       3,
		ScanPath:           "/media/show",
	}, nil)
	if !errors.Is(err, failed) {
		t.Fatalf("Execute() error = %v, want the refresh's error", err)
	}
	want := []string{"series-1", "episode-1"}
	if !slices.Equal(evicted, want) {
		t.Errorf("evicted on this node = %v, want %v", evicted, want)
	}
	var published []string
	rotated := false
	for _, event := range bus.events {
		switch event.Type {
		case cache.EventCatalogItemChanged:
			published = append(published, event.Payload)
		case cache.EventScanComplete:
			rotated = event.Payload == "3"
		}
	}
	// Evicting by content ID misses some Recently Added cards, such as the
	// episodes that show a refreshed season's poster.
	if !rotated {
		t.Error("Recently Added was not refreshed")
	}
	if !slices.Equal(published, want) {
		t.Errorf("evicted on other nodes = %v, want %v", published, want)
	}
	for told := false; !told; {
		select {
		case change := <-changes:
			told = change.Type == notifications.TypeCatalogItemChanged && change.ContentID == "series-1"
		case <-time.After(5 * time.Second):
			t.Fatal("open apps were not told that series-1 changed")
		}
	}
}

func (r *itemRefreshTestRefresher) ResetTargetForLibrary(ctx context.Context, targetType, contentID string, folderID int) error {
	r.reset = true
	return r.RefreshTargetForLibrary(ctx, targetType, contentID, folderID)
}

func (r *itemRefreshTestRefresher) RebuildItemForLibrary(ctx context.Context, contentID string, folderID int) error {
	r.rebuilt = true
	return r.RefreshTargetForLibrary(ctx, "item", contentID, folderID)
}

// newItemRefreshTestExecutor builds an executor over enabled folder 3 with
// empty claim, file and skipped-root fakes.
func newItemRefreshTestExecutor(ingester *itemRefreshTestIngester, scanRuns *itemRefreshTestScanRuns, refresher *itemRefreshTestRefresher, eventBus cache.EventBus) *ItemRefreshExecutor {
	executor := NewItemRefreshExecutor(
		&itemRefreshTestFolderRepo{folder: &models.MediaFolder{ID: 3, Enabled: true}},
		&itemRefreshTestFileRepo{},
		&itemRefreshTestRootClaimRepo{},
		&itemRefreshTestGroupClaimRepo{},
		newItemRefreshTestSkippedRootRepo(),
		nil,
		nil,
		ingester,
		scanRuns,
		refresher,
		eventBus,
		nil,
	)
	// The fake ingester runs no scanner, so the marked book counts as read.
	executor.audiobookTagRereadDone = func(context.Context) bool { return true }
	return executor
}

type itemRefreshTestFileRepo struct {
	filesByPath []*models.MediaFile
	clearedPath string
	clearedRoot string
	// onlyLinkMakesFilm is what OnlyLinkMakesFilm answers.
	onlyLinkMakesFilm bool
	// unlinkedReads is how many scope reads after the clear find no linked
	// file, as while another worker's match is still running.
	unlinkedReads int
	// partlyLinkedReads is how many reads after those still find one more
	// file of the scope unlinked; -1 means it never links.
	partlyLinkedReads int
	reads             int
}

func (r *itemRefreshTestFileRepo) GetByContentID(_ context.Context, _ string) ([]*models.MediaFile, error) {
	return nil, nil
}

func (r *itemRefreshTestFileRepo) GetByEpisodeID(_ context.Context, _ string) ([]*models.MediaFile, error) {
	return nil, nil
}

func (r *itemRefreshTestFileRepo) ListSeriesFilesByPathPrefix(ctx context.Context, folderID int, pathPrefix string) ([]*models.MediaFile, error) {
	return r.GetByFolderAndPathPrefix(ctx, folderID, pathPrefix)
}

func (r *itemRefreshTestFileRepo) GetByFolderAndPathPrefix(_ context.Context, _ int, _ string) ([]*models.MediaFile, error) {
	r.reads++
	if r.clearedPath != "" && r.reads <= r.unlinkedReads {
		return nil, nil
	}
	if r.clearedPath != "" && (r.partlyLinkedReads < 0 || r.reads <= r.unlinkedReads+r.partlyLinkedReads) {
		return append(slices.Clone(r.filesByPath), &models.MediaFile{FilePath: "/media/mixed/Title/still-unlinked.mkv"}), nil
	}
	return r.filesByPath, nil
}

func (r *itemRefreshTestFileRepo) ClearContentLinksByPathPrefix(_ context.Context, _ int, pathPrefix string) (int, error) {
	r.clearedPath = pathPrefix
	return 1, nil
}

func (r *itemRefreshTestFileRepo) ClearSeriesForRefresh(_ context.Context, _ int, path, root, _, _ string) error {
	r.clearedPath, r.clearedRoot = path, root
	return nil
}

type itemRefreshTestRootClaimRepo struct {
	deletedRoot string
}

func (r *itemRefreshTestRootClaimRepo) DeleteByFolderAndContentID(context.Context, int, string) error {
	return nil
}

func (r *itemRefreshTestRootClaimRepo) DeleteByFolderAndRoot(_ context.Context, _ int, rootPath string) error {
	r.deletedRoot = rootPath
	return nil
}

type itemRefreshTestGroupClaimRepo struct {
	deletedPath string
}

func (r *itemRefreshTestGroupClaimRepo) DeleteByFolderAndContentID(context.Context, int, string) error {
	return nil
}

func (r *itemRefreshTestGroupClaimRepo) DeleteByFolderAndObservedPathPrefix(_ context.Context, _ int, pathPrefix string) error {
	r.deletedPath = pathPrefix
	return nil
}

type itemRefreshTestSkippedRootRepo struct {
	skipped map[string]models.SkippedMediaRoot
}

func newItemRefreshTestSkippedRootRepo() *itemRefreshTestSkippedRootRepo {
	return &itemRefreshTestSkippedRootRepo{skipped: make(map[string]models.SkippedMediaRoot)}
}

func (r *itemRefreshTestSkippedRootRepo) Upsert(_ context.Context, root models.SkippedMediaRoot) error {
	r.skipped[fmt.Sprintf("%d:%s", root.MediaFolderID, root.RootPath)] = root
	return nil
}

func (r *itemRefreshTestSkippedRootRepo) Delete(_ context.Context, folderID int, rootPath string) error {
	delete(r.skipped, fmt.Sprintf("%d:%s", folderID, rootPath))
	return nil
}

func (r *itemRefreshTestSkippedRootRepo) DeleteMissingInScope(_ context.Context, folderID int, scopePath string, seenRoots []string) error {
	scopePath = filepath.Clean(scopePath)
	prefix := scopePath + string(filepath.Separator)
	seen := make(map[string]struct{}, len(seenRoots))
	for _, root := range seenRoots {
		seen[root] = struct{}{}
	}
	for key, root := range r.skipped {
		if root.MediaFolderID != folderID {
			continue
		}
		if root.RootPath != scopePath && !strings.HasPrefix(root.RootPath, prefix) {
			continue
		}
		if _, ok := seen[root.RootPath]; ok {
			continue
		}
		delete(r.skipped, key)
	}
	return nil
}

type itemRefreshTestEpisodeRepo struct {
	episode *models.Episode
	// missingReads is how many lookups find no episode yet.
	missingReads int
	reads        int
}

func (r *itemRefreshTestEpisodeRepo) GetByID(_ context.Context, _ string) (*models.Episode, error) {
	return nil, errors.New("not implemented")
}

func (r *itemRefreshTestEpisodeRepo) GetBySeriesAndNumber(_ context.Context, seriesID string, seasonNum int, episodeNum int) (*models.Episode, error) {
	r.reads++
	if r.reads <= r.missingReads {
		return nil, catalog.ErrEpisodeNotFound
	}
	if r.episode != nil && r.episode.SeriesID == seriesID && r.episode.SeasonNumber == seasonNum && r.episode.EpisodeNumber == episodeNum {
		return r.episode, nil
	}
	return nil, catalog.ErrEpisodeNotFound
}

func (r *itemRefreshTestEpisodeRepo) ListBySeries(_ context.Context, _ string) ([]*models.Episode, error) {
	return nil, errors.New("not implemented")
}

func (r *itemRefreshTestEpisodeRepo) ListBySeason(_ context.Context, _ string, _ int) ([]*models.Episode, error) {
	return nil, errors.New("not implemented")
}

func (r *itemRefreshTestEpisodeRepo) ListBySeasonID(_ context.Context, _ string) ([]*models.Episode, error) {
	return nil, errors.New("not implemented")
}

// newItemRefreshDBExecutor builds an item refresh executor over the test
// database whose scans run on scan and whose metadata step is refresher.
func newItemRefreshDBExecutor(pool *pgxpool.Pool, scan *scanner.Scanner, fileRepo *scanner.FileRepository, refresher *itemRefreshTestRefresher) *ItemRefreshExecutor {
	folders := catalog.NewFolderRepository(pool)
	skippedRoots := metadata.NewSkippedRootRepository(pool)
	executor := NewItemRefreshExecutor(
		folders,
		fileRepo,
		catalog.NewRootClaimRepository(pool),
		catalog.NewGroupClaimRepository(pool),
		skippedRoots,
		catalog.NewSeasonRepository(pool),
		catalog.NewEpisodeRepository(pool),
		libraryingest.NewExecutor(scan, podcastRefreshNoMatcher{}, folders, skippedRoots, nil, nil),
		&itemRefreshTestScanRuns{},
		refresher,
		nil,
		nil,
	)
	executor.evictRails = nil
	return executor
}

// podcastRefreshNoMatcher stands in for the metadata matcher: the podcast and
// ebook scanners link their own files, so their ingest has nothing to match.
type podcastRefreshNoMatcher struct{}

func (podcastRefreshNoMatcher) ProcessBatchByFolderAndPathPrefix(context.Context, int, string, time.Time) (int, error) {
	return 0, nil
}

func (podcastRefreshNoMatcher) ProcessAllByFolderAndPathPrefix(context.Context, int, string, time.Time) (int, error) {
	return 0, nil
}

func (podcastRefreshNoMatcher) RetryUnmatchedItemsByFolderAndPathPrefix(context.Context, int, string) (int, int, error) {
	return 0, 0, nil
}

// A complete refresh of an ebook keeps the book's content ID, so its ISBN,
// reader progress and other per-user rows stay on it.
func TestCompleteItemRefreshKeepsEbookIDDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	const isbn = "9780441172719"
	f := newEbookRefreshFixture(t, pool, isbn)
	resolver := NewItemRefreshResolver(
		catalog.NewItemRepository(pool),
		catalog.NewSeasonRepository(pool),
		catalog.NewEpisodeRepository(pool),
		catalog.NewFolderRepository(pool),
		f.fileRepo,
	)
	req, err := resolver.ResolveScope(ctx, f.contentID, 0, ItemRefreshModeComplete)
	if err != nil {
		t.Fatalf("ResolveScope: %v", err)
	}
	result, err := f.executor.Execute(ctx, *req, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	var gotContentID string
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(content_id, '') FROM media_files WHERE id = $1`, f.fileID,
	).Scan(&gotContentID); err != nil {
		t.Fatalf("load refreshed file: %v", err)
	}
	if gotContentID != f.contentID || result.RefreshContentID != f.contentID || result.DetailContentID != f.contentID {
		t.Fatalf("after complete refresh: file content_id=%q refresh=%q detail=%q, want %q",
			gotContentID, result.RefreshContentID, result.DetailContentID, f.contentID)
	}
	if !f.refresher.reset || f.refresher.contentID != f.contentID {
		t.Fatalf("metadata step: reset=%v content_id=%q, want a reset of %q", f.refresher.reset, f.refresher.contentID, f.contentID)
	}
	if got := ebookISBNOwner(t, pool, isbn); got != f.contentID {
		t.Fatalf("isbn owner after refresh = %q, want %q", got, f.contentID)
	}
	var progressRows, ebookItems int
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT COUNT(*) FROM ebook_reader_progress WHERE user_id = $1 AND content_id = $2),
			(SELECT COUNT(*) FROM media_items mi
			   JOIN media_item_libraries mil ON mil.content_id = mi.content_id
			  WHERE mil.media_folder_id = $3 AND mi.type = 'ebook')`,
		f.userID, f.contentID, f.folderID,
	).Scan(&progressRows, &ebookItems); err != nil {
		t.Fatalf("load refreshed state: %v", err)
	}
	if progressRows != 1 || ebookItems != 1 {
		t.Fatalf("after complete refresh: reader progress rows=%d ebook items=%d, want 1 and 1", progressRows, ebookItems)
	}
}

// A scan skips a podcast show whose files did not change. An admin's refresh
// still reads its tags again, and keeps the show and episode IDs.
func TestItemRefreshRereadsUnchangedPodcastDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	base := t.TempDir()
	root := filepath.Join(base, "podcasts")
	if err := os.MkdirAll(filepath.Join(root, "Show"), 0o755); err != nil {
		t.Fatal(err)
	}
	ffprobe := filepath.Join(base, "ffprobe")
	if err := os.WriteFile(ffprobe, []byte(`#!/bin/sh
echo '{"format":{"format_name":"mp3","duration":"61","tags":{"album":"Tagged","title":"One","track":"1"}},"streams":[{"index":0,"codec_type":"audio","codec_name":"mp3","channels":2}]}'
`), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "Show", "01.mp3"), []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	folder := &models.MediaFolder{Type: "podcasts", Name: "Podcast refresh test", Enabled: true, Paths: []string{root}}
	if err := pool.QueryRow(ctx,
		`INSERT INTO media_folders (type, name, enabled) VALUES ($1, $2, true) RETURNING id`, folder.Type, folder.Name,
	).Scan(&folder.ID); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id IN (SELECT content_id FROM media_item_libraries WHERE media_folder_id = $1)`, folder.ID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, folder.ID)
	})
	if _, err := pool.Exec(ctx, `INSERT INTO media_folder_paths (media_folder_id, path) VALUES ($1, $2)`, folder.ID, root); err != nil {
		t.Fatalf("seed folder path: %v", err)
	}
	fileRepo := scanner.NewFileRepository(pool)
	scan := scanner.NewScanner(fileRepo, ffprobe, nil, 1, false, 0)
	if _, err := scan.ScanFolder(ctx, folder); err != nil {
		t.Fatalf("ScanFolder: %v", err)
	}
	load := func() (showID, episodeID, title, episode string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT mi.content_id, e.content_id, mi.title, e.title FROM media_files mf
			JOIN media_items mi ON mi.content_id = mf.content_id JOIN episodes e ON e.content_id = mf.episode_id
			WHERE mf.media_folder_id = $1`, folder.ID).Scan(&showID, &episodeID, &title, &episode); err != nil {
			t.Fatal(err)
		}
		return showID, episodeID, title, episode
	}
	showID, episodeID, _, _ := load()

	resolver := NewItemRefreshResolver(catalog.NewItemRepository(pool), catalog.NewSeasonRepository(pool),
		catalog.NewEpisodeRepository(pool), catalog.NewFolderRepository(pool), fileRepo)
	executor := newItemRefreshDBExecutor(pool, scan, fileRepo, &itemRefreshTestRefresher{})
	for _, mode := range []ItemRefreshMode{ItemRefreshModeQuick, ItemRefreshModeComplete} {
		if _, err := pool.Exec(ctx, `WITH show AS (UPDATE media_items SET title = 'Old' WHERE content_id = $1)
			UPDATE episodes SET title = 'Old' WHERE content_id = $2`, showID, episodeID); err != nil {
			t.Fatal(err)
		}
		req, err := resolver.ResolveScope(ctx, showID, 0, mode)
		if err != nil {
			t.Fatalf("ResolveScope: %v", err)
		}
		if _, err := executor.Execute(ctx, *req, nil); err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if gotShow, gotEpisode, title, episode := load(); gotShow != showID || gotEpisode != episodeID || title != "Tagged" || episode != "One" {
			t.Fatalf("%s refresh: show %s %q, episode %s %q, want %s Tagged and %s One", mode, gotShow, title, gotEpisode, episode, showID, episodeID)
		}
	}
}

type ebookRefreshFixture struct {
	fileRepo  *scanner.FileRepository
	executor  *ItemRefreshExecutor
	refresher *itemRefreshTestRefresher
	folderID  int
	contentID string
	fileID    int
	userID    int
}

// newEbookRefreshFixture scans an ebook library holding one EPUB with an
// ISBN and gives a profile reading progress on it.
func newEbookRefreshFixture(t *testing.T, pool *pgxpool.Pool, isbn string) *ebookRefreshFixture {
	t.Helper()
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "ebooks")
	bookPath := filepath.Join(root, "Frank Herbert", "Dune.epub")
	writeItemRefreshTestEPUB(t, bookPath, "Dune", "Frank Herbert", isbn)

	folder := &models.MediaFolder{Type: "ebooks", Name: "Ebook refresh test", Enabled: true, Paths: []string{root}}
	if err := pool.QueryRow(ctx,
		`INSERT INTO media_folders (type, name, enabled) VALUES ($1, $2, true) RETURNING id`, folder.Type, folder.Name,
	).Scan(&folder.ID); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `
			DELETE FROM media_items WHERE content_id IN (
				SELECT content_id FROM media_files WHERE media_folder_id = $1 AND content_id IS NOT NULL
				UNION
				SELECT content_id FROM media_item_libraries WHERE media_folder_id = $1
			)`, folder.ID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_files WHERE media_folder_id = $1`, folder.ID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folder_paths WHERE media_folder_id = $1`, folder.ID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, folder.ID)
	})
	if _, err := pool.Exec(ctx,
		`INSERT INTO media_folder_paths (media_folder_id, path) VALUES ($1, $2)`, folder.ID, root,
	); err != nil {
		t.Fatalf("seed folder path: %v", err)
	}

	fileRepo := scanner.NewFileRepository(pool)
	scan := scanner.NewScanner(fileRepo, "ffprobe", nil, 1, false, 0)
	if _, err := scan.ScanFolder(ctx, folder); err != nil {
		t.Fatalf("ScanFolder: %v", err)
	}
	f := &ebookRefreshFixture{fileRepo: fileRepo, refresher: &itemRefreshTestRefresher{}, folderID: folder.ID}
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(content_id, ''), id FROM media_files WHERE media_folder_id = $1 AND file_path = $2`,
		folder.ID, bookPath,
	).Scan(&f.contentID, &f.fileID); err != nil || f.contentID == "" {
		t.Fatalf("load scanned book: content_id=%q err=%v", f.contentID, err)
	}
	if got := ebookISBNOwner(t, pool, isbn); got != f.contentID {
		t.Fatalf("isbn owner after scan = %q, want %q", got, f.contentID)
	}

	username := fmt.Sprintf("ebook-refresh-%d", time.Now().UnixNano())
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (username, email, password_hash, role, enabled)
		VALUES ($1, $2, 'test', 'user', true) RETURNING id`, username, username+"@example.invalid",
	).Scan(&f.userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, f.userID) })
	if _, err := pool.Exec(ctx, `
		INSERT INTO ebook_reader_progress (user_id, profile_id, content_id, file_id, location, progress)
		VALUES ($1, 'profile-1', $2, $3, 'epubcfi(/6/4)', 0.4)`, f.userID, f.contentID, f.fileID,
	); err != nil {
		t.Fatalf("seed reader progress: %v", err)
	}
	f.executor = newItemRefreshDBExecutor(pool, scan, fileRepo, f.refresher)
	return f
}

func ebookISBNOwner(t *testing.T, pool *pgxpool.Pool, isbn string) string {
	t.Helper()
	var owner string
	if err := pool.QueryRow(context.Background(),
		`SELECT COALESCE(MAX(content_id), '') FROM media_item_provider_ids WHERE provider = 'isbn' AND provider_id = $1`, isbn,
	).Scan(&owner); err != nil {
		t.Fatalf("load isbn owner: %v", err)
	}
	return owner
}

// writeItemRefreshTestEPUB writes a minimal EPUB whose OPF carries the title,
// author and ISBN.
func writeItemRefreshTestEPUB(t *testing.T, path, title, author, isbn string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir book: %v", err)
	}
	file, err := os.Create(path)
	if err != nil {
		t.Fatalf("create epub: %v", err)
	}
	zw := zip.NewWriter(file)
	for _, entry := range []struct{ name, body string }{
		{"META-INF/container.xml", `<?xml version="1.0"?>
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles>
    <rootfile full-path="OPS/content.opf" media-type="application/oebps-package+xml"/>
  </rootfiles>
</container>`},
		{"OPS/content.opf", `<?xml version="1.0" encoding="UTF-8"?>
<package xmlns:dc="http://purl.org/dc/elements/1.1/">
  <metadata>
    <dc:title>` + title + `</dc:title>
    <dc:creator>` + author + `</dc:creator>
    <dc:identifier>` + isbn + `</dc:identifier>
    <dc:language>en</dc:language>
  </metadata>
</package>`},
	} {
		w, err := zw.Create(entry.name)
		if err != nil {
			t.Fatalf("create zip entry %s: %v", entry.name, err)
		}
		if _, err := w.Write([]byte(entry.body)); err != nil {
			t.Fatalf("write zip entry %s: %v", entry.name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close epub: %v", err)
	}
}

func (r *itemRefreshTestFileRepo) OnlyLinkMakesFilm(context.Context, int, string) (bool, error) {
	return r.onlyLinkMakesFilm, nil
}

// While its link is cleared, a match of the show in its folder would take a film
// that only the link makes one. In a folder without a year such a film has a root
// of its own.
func TestCompleteRefreshKeepsLinkThatMakesFilm(t *testing.T) {
	files := &itemRefreshTestFileRepo{onlyLinkMakesFilm: true}
	executor := &ItemRefreshExecutor{fileRepo: files, rootClaimRepo: &itemRefreshTestRootClaimRepo{}}
	req := ItemRefreshRequest{RequestedContentID: "movie-1", RequestedType: "movie", ScanPath: "/m/Show/Show (2001) - 1080p.mkv", CanonicalRootPath: "/m/Show/Show (2001)"}
	if err := executor.prepareCompleteRefresh(t.Context(), &models.MediaFolder{Type: "mixed"}, req); err != nil || files.clearedPath != "" {
		t.Errorf("cleared the links below %q, %v; want the film's link kept", files.clearedPath, err)
	}
}

func (r *itemRefreshTestFileRepo) ReleaseEpisodesOfFilm(context.Context, int, string, string) (string, error) {
	return "", nil
}

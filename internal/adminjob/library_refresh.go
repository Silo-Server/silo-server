package adminjob

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/database/pglock"
	"github.com/Silo-Server/silo-server/internal/libraryingest"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/notifications"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/sections"
)

const (
	JobTypeLibraryRefresh = "library_refresh"

	// metadataUpdatedChange is the realtime change a metadata refresh
	// publishes.
	metadataUpdatedChange = "metadata_updated"

	defaultUnmatchedRefreshDelay = 2 * time.Second
	libraryRefreshWorkerCount    = 4

	// libraryRefreshFlushInterval is how often a library refresh tells the
	// other API nodes which items it changed, so they evict the cached home
	// rails that list them. One flush covers every item that finished in the
	// interval, so a large refresh sends one cache event per interval rather
	// than one per item.
	libraryRefreshFlushInterval = 5 * time.Second
	// libraryRefreshPublishTimeout bounds each publish that no longer follows
	// the job's cancellation.
	libraryRefreshPublishTimeout = 5 * time.Second
)

type LibraryRefreshMode string

const (
	LibraryRefreshModeQuick LibraryRefreshMode = "quick"
	LibraryRefreshModeFull  LibraryRefreshMode = "full"
)

type LibraryRefreshRequest struct {
	LibraryID   int                `json:"library_id"`
	LibraryName string             `json:"library_name"`
	Mode        LibraryRefreshMode `json:"mode,omitempty"`

	// waitForLibraryLock makes Execute wait for the per-library lock instead of
	// returning ErrLibraryRefreshInProgress. The runner sets it for a recovered
	// job, whose earlier attempt may still hold the lock.
	waitForLibraryLock bool
}

type LibraryRefreshResult struct {
	LibraryID       int                `json:"library_id"`
	LibraryName     string             `json:"library_name"`
	Mode            LibraryRefreshMode `json:"mode"`
	TotalItems      int                `json:"total_items"`
	ItemsWithIDs    int                `json:"items_with_ids"`
	ItemsWithoutIDs int                `json:"items_without_ids"`
	RefreshedOK     int                `json:"refreshed_ok"`
	RefreshedFailed int                `json:"refreshed_failed"`
	PipelineOK      int                `json:"pipeline_ok"`
	PipelineFailed  int                `json:"pipeline_failed"`
	// AudiobooksQueued counts the unmatched audiobooks a full refresh of an
	// audiobook library made due for the next enrichment sweep.
	AudiobooksQueued int `json:"audiobooks_queued,omitempty"`
}

type LibraryRefreshItem struct {
	ContentID string
	TmdbID    string
	TvdbID    string
	ImdbID    string
	// Audiobook marks an audiobook. A full refresh reads its tags again and
	// leaves provider matching to the audiobook enricher; a quick refresh
	// skips it.
	Audiobook bool
}

type libraryRefreshItemLister interface {
	ListLibraryItems(ctx context.Context, libraryID int, mode LibraryRefreshMode) ([]LibraryRefreshItem, error)
}

type libraryRefreshFolderRepo interface {
	GetByID(ctx context.Context, id int) (*models.MediaFolder, error)
}

type libraryRefreshScopeResolver interface {
	ResolveForLibrary(ctx context.Context, contentID string, libraryID int) (*ItemRefreshRequest, error)
}

type libraryRefreshIngester interface {
	IngestSubtree(ctx context.Context, folder *models.MediaFolder, subtreePath string) (*libraryingest.Result, error)
}

// libraryRefreshAudiobookRequeuer is the audiobook enricher
// (audiobooks.Enricher), which alone matches audiobooks.
type libraryRefreshAudiobookRequeuer interface {
	RequeueUnmatched(ctx context.Context, contentID string) (bool, error)
	RequeueUnmatchedInLibrary(ctx context.Context, folderID int) (int, error)
}

type libraryRefreshRefresher interface {
	RefreshItem(ctx context.Context, contentID string) error
	RefreshItemForLibrary(ctx context.Context, contentID string, folderID int) error
}

type PGLibraryRefreshItemLister struct {
	pool *pgxpool.Pool
}

func NewPGLibraryRefreshItemLister(pool *pgxpool.Pool) *PGLibraryRefreshItemLister {
	return &PGLibraryRefreshItemLister{pool: pool}
}

func (l *PGLibraryRefreshItemLister) ListLibraryItems(ctx context.Context, libraryID int, mode LibraryRefreshMode) ([]LibraryRefreshItem, error) {
	query := `
		SELECT mi.content_id, COALESCE(mi.tmdb_id, ''), COALESCE(mi.tvdb_id, ''), COALESCE(mi.imdb_id, ''),
		       mi.type = 'audiobook'
		FROM media_item_libraries mil
		JOIN media_folders f ON f.id = mil.media_folder_id
		JOIN media_items mi ON mi.content_id = mil.content_id
		WHERE mil.media_folder_id = $1
		  -- An item an admin ignored is left unmatched on purpose; refreshing
		  -- it would only rescan its folder for nothing. An ignored audiobook
		  -- still has its tags read again.
		  AND (mi.match_ignored_at IS NULL OR mi.type = 'audiobook')`
	args := []any{libraryID}

	if normalizeLibraryRefreshMode(mode) == LibraryRefreshModeQuick {
		query += `
		  AND (
			COALESCE(mi.tmdb_id, '') <> ''
			OR COALESCE(mi.tvdb_id, '') <> ''
			OR COALESCE(mi.imdb_id, '') <> ''
		  )
		  AND (
			mi.last_refreshed IS NULL
			OR COALESCE(mi.overview, '') = ''
			OR COALESCE(mi.poster_path, '') = ''
			OR COALESCE(mi.backdrop_path, '') = ''
			OR COALESCE(mi.logo_path, '') = ''
			OR COALESCE(mi.poster_path, '') LIKE '%//poster/%'
			OR COALESCE(mi.backdrop_path, '') LIKE '%//backdrop/%'
			OR COALESCE(mi.logo_path, '') LIKE '%//logo/%'
			OR LOWER(COALESCE(mi.logo_source_path, '')) LIKE '%/clearart/%'
			OR LOWER(COALESCE(mi.logo_path, '')) LIKE '%/clearart/%'
			OR mi.refresh_failures > 0
			OR mi.episode_metadata_incomplete = TRUE
			OR (
				LOWER(TRIM(COALESCE(mi.status, ''))) = 'matched'
				AND COALESCE(mi.tmdb_id, '') = ''
				AND (
					COALESCE(mi.tvdb_id, '') <> ''
					OR COALESCE(mi.imdb_id, '') <> ''
				)
				AND NOT EXISTS (
					SELECT 1
					FROM stale_media_ids rejected_tmdb
					WHERE rejected_tmdb.content_id = mi.content_id
					  AND LOWER(TRIM(rejected_tmdb.provider)) = 'tmdb'
					  AND TRIM(rejected_tmdb.provider_id) <> ''
				)
			)
			OR EXISTS (
				SELECT 1
				FROM stale_media_ids smi
				WHERE smi.content_id = mi.content_id
				  AND LOWER(TRIM(smi.provider)) IN ('tmdb', 'tvdb', 'imdb')
				  AND TRIM(smi.provider_id) <> ''
				  AND (
					LOWER(TRIM(COALESCE(mi.status, ''))) <> 'matched'
					OR (
						LOWER(TRIM(smi.provider)) = 'tmdb'
						AND TRIM(smi.provider_id) = TRIM(COALESCE(mi.tmdb_id, ''))
					)
					OR (
						LOWER(TRIM(smi.provider)) = 'tvdb'
						AND TRIM(smi.provider_id) = TRIM(COALESCE(mi.tvdb_id, ''))
					)
					OR (
						LOWER(TRIM(smi.provider)) = 'imdb'
						AND LOWER(TRIM(smi.provider_id)) = LOWER(TRIM(COALESCE(mi.imdb_id, '')))
					)
					OR LOWER(TRIM(mi.content_id)) =
						'movie-' || LOWER(TRIM(smi.provider)) || '-' || LOWER(TRIM(smi.provider_id))
					OR LOWER(TRIM(mi.content_id)) =
						'series-' || LOWER(TRIM(smi.provider)) || '-' || LOWER(TRIM(smi.provider_id))
				  )
			)
			OR (
				COALESCE(mi.default_metadata_language, '') <> ''
				AND LOWER(TRIM(mi.default_metadata_language))
					<> LOWER(TRIM(COALESCE(NULLIF(f.metadata_language, ''), 'en')))
			)
		  )`
	}

	query += "\n\t\tORDER BY mi.content_id ASC"

	rows, err := l.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query library items: %w", err)
	}
	defer rows.Close()

	items := make([]LibraryRefreshItem, 0)
	for rows.Next() {
		var item LibraryRefreshItem
		if err := rows.Scan(&item.ContentID, &item.TmdbID, &item.TvdbID, &item.ImdbID, &item.Audiobook); err != nil {
			return nil, fmt.Errorf("scan library refresh item: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate library refresh items: %w", err)
	}
	return items, nil
}

type LibraryRefreshExecutor struct {
	itemLister     libraryRefreshItemLister
	folderRepo     libraryRefreshFolderRepo
	resolver       libraryRefreshScopeResolver
	ingester       libraryRefreshIngester
	scanRuns       directScanRunRepository
	refresher      libraryRefreshRefresher
	audiobooks     libraryRefreshAudiobookRequeuer
	eventBus       cache.EventBus
	realtimeHub    *notifications.Hub
	unmatchedDelay time.Duration
	wait           func(ctx context.Context, delay time.Duration) error
	lockPool       *pgxpool.Pool
	// lockRetryInterval spaces lock attempts while a recovered job waits;
	// zero means defaultLibraryLockRetryInterval.
	lockRetryInterval time.Duration
	// scanHeartbeatEvery spaces an audiobook library scan's heartbeats;
	// zero means directScanHeartbeatEvery.
	scanHeartbeatEvery time.Duration
}

const defaultLibraryLockRetryInterval = 5 * time.Second

// ErrLibraryRefreshInProgress reports that another refresh of the same
// library holds its lock, on this server or another one.
var ErrLibraryRefreshInProgress = errors.New("another metadata refresh is already running for this library")

// libraryRefreshAdvisoryLockNamespace ("SILR") fills the high 32 bits of a
// library's lock key; the library ID fills the low 32 bits.
const libraryRefreshAdvisoryLockNamespace int64 = 0x53494C52

func libraryRefreshLockKey(libraryID int) int64 {
	return libraryRefreshAdvisoryLockNamespace<<32 | int64(uint32(libraryID))
}

// SetLibraryLockPool makes Execute hold a per-library advisory lock, so a
// library refresh job and the full refresh task never refresh the same library
// at the same time. Without a pool, Execute takes no lock.
func (e *LibraryRefreshExecutor) SetLibraryLockPool(pool *pgxpool.Pool) {
	e.lockPool = pool
}

// SetAudiobookEnricher installs the audiobook enricher, which a full refresh
// asks to retry the library's unmatched audiobooks. Without it, a full
// refresh only reads audiobook tags again. Audiobooks never go through the
// general metadata refresher.
func (e *LibraryRefreshExecutor) SetAudiobookEnricher(enricher libraryRefreshAudiobookRequeuer) {
	e.audiobooks = enricher
}

func NewLibraryRefreshExecutor(
	itemLister libraryRefreshItemLister,
	folderRepo libraryRefreshFolderRepo,
	resolver libraryRefreshScopeResolver,
	ingester libraryRefreshIngester,
	scanRuns directScanRunRepository,
	refresher libraryRefreshRefresher,
	eventBus cache.EventBus,
	realtimeHub *notifications.Hub,
) *LibraryRefreshExecutor {
	return &LibraryRefreshExecutor{
		itemLister:     itemLister,
		folderRepo:     folderRepo,
		resolver:       resolver,
		ingester:       ingester,
		scanRuns:       scanRuns,
		refresher:      refresher,
		eventBus:       eventBus,
		realtimeHub:    realtimeHub,
		unmatchedDelay: defaultUnmatchedRefreshDelay,
		wait:           waitWithContext,
	}
}

func (e *LibraryRefreshExecutor) Execute(
	ctx context.Context,
	req LibraryRefreshRequest,
	progress func(current, total int, message string),
) (*LibraryRefreshResult, error) {
	if e == nil || e.itemLister == nil || e.folderRepo == nil || e.refresher == nil {
		return nil, fmt.Errorf("library refresh executor is not fully configured")
	}
	req.Mode = normalizeLibraryRefreshMode(req.Mode)
	if req.LibraryID <= 0 {
		return nil, fmt.Errorf("library_id is required")
	}
	if err := e.ensureLibraryEnabled(ctx, req.LibraryID); err != nil {
		return nil, err
	}
	if e.lockPool != nil {
		lock, err := e.lockLibrary(ctx, req, progress)
		if err != nil {
			return nil, err
		}
		defer func() {
			if err := lock.Release(ctx); err != nil {
				slog.WarnContext(ctx, "library refresh: releasing library lock failed", "component", "adminjob",
					"library_id", req.LibraryID, "error", err)
			}
		}()
	}

	if req.Mode == LibraryRefreshModeFull {
		if result, handled, err := e.refreshAudiobookLibrary(ctx, req, progress); handled || err != nil {
			return result, err
		}
	}

	items, err := e.itemLister.ListLibraryItems(ctx, req.LibraryID, req.Mode)
	if err != nil {
		return nil, fmt.Errorf("load library items: %w", err)
	}
	// Only a full refresh touches audiobooks, and only to read their tags
	// again and hand unmatched ones back to the audiobook enricher.
	if req.Mode != LibraryRefreshModeFull {
		items = slices.DeleteFunc(items, func(item LibraryRefreshItem) bool { return item.Audiobook })
	}

	result := &LibraryRefreshResult{
		LibraryID:   req.LibraryID,
		LibraryName: req.LibraryName,
		Mode:        req.Mode,
		TotalItems:  len(items),
	}
	if result.TotalItems == 0 {
		if progress != nil {
			progress(0, 0, "No library items need refresh")
		}
		return result, nil
	}

	withIDs := make([]string, 0, len(items))
	withoutIDs := make([]string, 0, len(items))
	audiobooks := make(map[string]bool)
	for _, item := range items {
		if item.Audiobook {
			// Whatever IDs an audiobook carries, the general refresher
			// must not match or rebind it.
			audiobooks[item.ContentID] = true
			withoutIDs = append(withoutIDs, item.ContentID)
			continue
		}
		if item.TmdbID == "" && item.TvdbID == "" && item.ImdbID == "" {
			withoutIDs = append(withoutIDs, item.ContentID)
		} else {
			withIDs = append(withIDs, item.ContentID)
		}
	}
	result.ItemsWithIDs = len(withIDs)
	result.ItemsWithoutIDs = len(withoutIDs)

	changes := startLibraryRefreshChanges(ctx, e.eventBus, req.LibraryID)
	// This runs on every return, including a failure or a cancel after some
	// items were committed. The rails go before the library-wide notice,
	// because clients reload Home when they get it.
	defer func() {
		changes.stop(ctx)
		if result.RefreshedOK > 0 || result.PipelineOK > 0 {
			e.publishLibraryRefreshed(ctx, req.LibraryID)
		}
	}()

	current := 0
	advance := func(message string) {
		current++
		if progress != nil {
			progress(current, result.TotalItems, message)
		}
	}

	if len(withIDs) > 0 {
		if err := e.refreshItemsWithIDs(ctx, withIDs, result, changes, advance); err != nil {
			return nil, err
		}
	}

	if req.Mode == LibraryRefreshModeFull && len(withoutIDs) > 0 {
		if err := e.refreshItemsWithoutIDs(ctx, req.LibraryID, withoutIDs, audiobooks, result, changes, advance); err != nil {
			return nil, err
		}
	}

	return result, nil
}

func (e *LibraryRefreshExecutor) refreshItemsWithIDs(
	ctx context.Context,
	contentIDs []string,
	result *LibraryRefreshResult,
	changes *libraryRefreshChanges,
	advance func(message string),
) error {
	workerCount := min(libraryRefreshWorkerCount, len(contentIDs))

	// jobs is unbuffered, so the library check below runs just before each
	// item starts rather than for the whole list up front. results carries
	// each item's refresh error.
	jobs := make(chan string)
	results := make(chan error, workerCount)

	var wg sync.WaitGroup
	for range workerCount {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for contentID := range jobs {
				err := e.refresher.RefreshItemForLibrary(ctx, contentID, result.LibraryID)
				// This node's rails are evicted before the item's notice
				// goes out, so a client that reloads on it reads the new
				// values. A failed refresh can have committed part of its
				// changes, so it is evicted too.
				changes.add(contentID)
				if err == nil {
					e.publishItemRefreshed(ctx, result.LibraryID, contentID)
				}
				results <- err
			}
		}()
	}

	// The scheduler stops at a cancel or a disabled library. Items already
	// started finish, and results closes once they have.
	var scheduleErr error
	go func() {
		defer func() {
			close(jobs)
			wg.Wait()
			close(results)
		}()
		for _, contentID := range contentIDs {
			if err := e.ensureLibraryEnabled(ctx, result.LibraryID); err != nil {
				scheduleErr = err
				return
			}
			select {
			case <-ctx.Done():
				scheduleErr = ctx.Err()
				return
			case jobs <- contentID:
			}
		}
	}()

	for err := range results {
		if err != nil {
			result.RefreshedFailed++
		} else {
			result.RefreshedOK++
		}
		// After a cancel the job's progress can no longer be saved.
		if ctx.Err() == nil {
			advance("Refreshing items with external IDs")
		}
	}
	// results is closed after the scheduler set scheduleErr.
	if scheduleErr != nil {
		return scheduleErr
	}
	return ctx.Err()
}

func (e *LibraryRefreshExecutor) refreshItemsWithoutIDs(
	ctx context.Context,
	libraryID int,
	contentIDs []string,
	audiobooks map[string]bool,
	result *LibraryRefreshResult,
	changes *libraryRefreshChanges,
	advance func(message string),
) error {
	fullPipelineAvailable := e.resolver != nil && e.ingester != nil && e.scanRuns != nil
	askedProvider := false
	for _, contentID := range contentIDs {
		if err := e.ensureLibraryEnabled(ctx, libraryID); err != nil {
			return err
		}
		// The delay spaces provider requests; an audiobook makes none here.
		if askedProvider && !audiobooks[contentID] && e.unmatchedDelay > 0 {
			if err := e.wait(ctx, e.unmatchedDelay); err != nil {
				return err
			}
		}

		if !fullPipelineAvailable {
			result.PipelineFailed++
			advance("Full refresh unavailable for unmatched items")
			continue
		}

		refreshedID, err := e.refreshUnmatchedItem(ctx, libraryID, contentID, audiobooks[contentID])
		// A cached rail still holds the listed ID when the refresh resolved
		// another one. A failed refresh can have committed part of its
		// changes under either ID, so it is evicted too.
		changes.add(refreshedID, contentID)
		if err != nil {
			slog.WarnContext(ctx, "library refresh: item refresh failed", "component", "adminjob",
				"library_id", libraryID, "content_id", contentID, "error", err)
			result.PipelineFailed++
		} else {
			result.PipelineOK++
			e.publishItemRefreshed(ctx, libraryID, refreshedID)
		}
		askedProvider = askedProvider || !audiobooks[contentID]
		advance("Refreshing unmatched items")
	}
	return nil
}

// refreshUnmatchedItem scans the item's folder and refreshes its metadata,
// returning the content ID it refreshed. Once the item's scope is resolved, a
// failure returns that ID too, since the scan or refresh may have committed
// part of its changes under it. An audiobook gets no general metadata
// refresh: after its tags are read again, an unmatched one is made due for the
// audiobook enricher's next sweep, and a matched or ignored one keeps its
// state.
func (e *LibraryRefreshExecutor) refreshUnmatchedItem(ctx context.Context, libraryID int, contentID string, audiobook bool) (string, error) {
	req, err := e.resolver.ResolveForLibrary(ctx, contentID, libraryID)
	if err != nil {
		return "", fmt.Errorf("resolve scope: %w", err)
	}
	if req.ScanFolderID != libraryID {
		return req.RefreshContentID, fmt.Errorf("resolved scan folder %d does not match requested library %d", req.ScanFolderID, libraryID)
	}

	folder, err := e.folderRepo.GetByID(ctx, req.ScanFolderID)
	if err != nil {
		return req.RefreshContentID, fmt.Errorf("load folder %d: %w", req.ScanFolderID, err)
	}
	if !folder.Enabled {
		return req.RefreshContentID, fmt.Errorf("load folder %d: library is disabled", req.ScanFolderID)
	}
	scanCtx, scanRun, err := beginDirectSubtreeScan(ctx, e.scanRuns, req.ScanFolderID, req.ScanPath, libraryRefreshScanTrigger)
	if err != nil {
		return req.RefreshContentID, fmt.Errorf("ingest subtree: %w", err)
	}
	stopScanHeartbeat := startDirectScanHeartbeat(e.scanRuns, scanRun, directScanHeartbeatEvery)
	// A full refresh is an explicit admin action, so the item, when it is an
	// audiobook, is read from its tags again even when its files are unchanged.
	ingestResult, err := e.ingester.IngestSubtree(scanner.WithAudiobookTagReread(scanCtx, req.RefreshContentID), folder, req.ScanPath)
	stopScanHeartbeat()
	if err != nil {
		return req.RefreshContentID, fmt.Errorf("ingest subtree: %w", failDirectScan(ctx, e.scanRuns, scanRun, err))
	}
	if err := completeDirectScan(ctx, e.scanRuns, scanRun, ingestResult); err != nil {
		return req.RefreshContentID, fmt.Errorf("ingest subtree: %w", err)
	}
	switch {
	case audiobook && e.audiobooks != nil:
		if _, err := e.audiobooks.RequeueUnmatched(ctx, req.RefreshContentID); err != nil {
			return req.RefreshContentID, fmt.Errorf("queue audiobook for matching: %w", err)
		}
	case !audiobook:
		if err := e.refresher.RefreshItemForLibrary(ctx, req.RefreshContentID, req.ScanFolderID); err != nil {
			return req.RefreshContentID, fmt.Errorf("refresh metadata: %w", err)
		}
	}
	// Publish only after the metadata refresh: scan_complete advances the resolved
	// list-cache generation, so emitting it earlier lets a rail rebuild from
	// pre-refresh titles/posters and serve them for the whole cache TTL.
	e.publish(cache.EventScanComplete, strconv.Itoa(req.ScanFolderID))
	return req.RefreshContentID, nil
}

func (e *LibraryRefreshExecutor) publish(eventType, payload string) {
	if e.eventBus == nil {
		return
	}
	_ = e.eventBus.Publish(context.Background(), cache.ChannelCatalog, cache.Event{
		Type:    eventType,
		Payload: payload,
	})
}

// publishLibraryRefreshed tells the API nodes and clients that the library's
// metadata changed. It must not depend on the job's context, which a cancel
// has already ended.
func (e *LibraryRefreshExecutor) publishLibraryRefreshed(ctx context.Context, libraryID int) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), libraryRefreshPublishTimeout)
	defer cancel()
	if e.eventBus != nil {
		_ = e.eventBus.Publish(ctx, cache.ChannelCatalog, cache.Event{
			Type:    cache.EventMetadataUpdated,
			Payload: strconv.Itoa(libraryID),
		})
	}
	if e.realtimeHub != nil {
		_ = e.realtimeHub.PublishCatalogItemChanged(ctx, notifications.MetadataUpdateEvent{
			LibraryID: libraryID,
			Change:    metadataUpdatedChange,
		})
	}
}

// publishItemRefreshed tells clients about one refreshed item as soon as it
// commits, so a large refresh spreads these notices out rather than sending
// a burst that can overflow a subscriber's queue. It must not depend on the
// job's context, which a cancel can end while the item is still refreshing.
func (e *LibraryRefreshExecutor) publishItemRefreshed(ctx context.Context, libraryID int, contentID string) {
	if e.realtimeHub == nil || contentID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), libraryRefreshPublishTimeout)
	defer cancel()
	_ = e.realtimeHub.PublishCatalogItemChanged(ctx, notifications.MetadataUpdateEvent{
		LibraryID: libraryID,
		ContentID: contentID,
		Change:    metadataUpdatedChange,
	})
}

// libraryRefreshChanges evicts this node's cached home rails for each item a
// library refresh touches as the item finishes, and holds the item's content
// IDs for the next flush, which tells the other API nodes. A flush runs every
// libraryRefreshFlushInterval while the refresh works and once more when it
// stops.
type libraryRefreshChanges struct {
	bus       cache.EventBus
	libraryID int

	mu  sync.Mutex
	ids []string

	// Only the timer goroutine flushes until stop, which waits for it to
	// exit before the final flush, so flushes never overlap.
	done    chan struct{}
	stopped chan struct{}
}

// startLibraryRefreshChanges starts the timer that flushes the held changes
// while the refresh runs. The caller must call stop.
func startLibraryRefreshChanges(ctx context.Context, bus cache.EventBus, libraryID int) *libraryRefreshChanges {
	c := &libraryRefreshChanges{
		bus:       bus,
		libraryID: libraryID,
		done:      make(chan struct{}),
		stopped:   make(chan struct{}),
	}
	go func() {
		defer close(c.stopped)
		ticker := time.NewTicker(libraryRefreshFlushInterval)
		defer ticker.Stop()
		for {
			select {
			case <-c.done:
				return
			case <-ticker.C:
				c.flush(ctx)
			}
		}
	}()
	return c
}

// add evicts this node's cached home rails that list an item's content IDs
// and holds the IDs for the next flush. An eviction scans every cached rail
// under the cache lock; on a large catalog with several access scopes it took
// well under a millisecond, so it runs per item rather than per flush.
func (c *libraryRefreshChanges) add(contentIDs ...string) {
	sections.EvictResolvedListItems(contentIDs...)
	if c.bus == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, id := range contentIDs {
		if id != "" && !slices.Contains(contentIDs[:i], id) {
			c.ids = append(c.ids, id)
		}
	}
}

// stop ends the timer and flushes what is still held.
func (c *libraryRefreshChanges) stop(ctx context.Context) {
	close(c.done)
	<-c.stopped
	c.flush(ctx)
}

// flush publishes one catalog_item_changed naming every held item, so the
// other API nodes evict their cached home rails that list them. add already
// evicted this node's, which matters without Redis, where the bus reaches no
// subscriber.
func (c *libraryRefreshChanges) flush(ctx context.Context) {
	c.mu.Lock()
	ids := c.ids
	c.ids = nil
	c.mu.Unlock()
	if len(ids) == 0 {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), libraryRefreshPublishTimeout)
	defer cancel()
	event := cache.Event{Type: cache.EventCatalogItemChanged, Payload: strings.Join(ids, " ")}
	if err := c.bus.Publish(ctx, cache.ChannelCatalog, event); err != nil {
		slog.WarnContext(ctx, "library refresh: failed to publish catalog item changes", "component", "adminjob",
			"library_id", c.libraryID, "items", len(ids), "error", err)
	}
}

func decodeLibraryRefreshRequest(data json.RawMessage) (LibraryRefreshRequest, error) {
	var req LibraryRefreshRequest
	if len(data) == 0 {
		return req, fmt.Errorf("missing library refresh payload")
	}
	if err := json.Unmarshal(data, &req); err != nil {
		return req, fmt.Errorf("invalid library refresh payload: %w", err)
	}
	req.Mode = normalizeLibraryRefreshMode(req.Mode)
	return req, nil
}

// lockLibrary takes the library's refresh lock. When it is held, a request
// without waitForLibraryLock gets ErrLibraryRefreshInProgress; a recovered job
// retries until the holder lets go or ctx ends. The holder may be the job's own
// earlier attempt, which keeps the lock until its worker sees the new claim or
// PostgreSQL closes the session of a server that disappeared.
func (e *LibraryRefreshExecutor) lockLibrary(
	ctx context.Context,
	req LibraryRefreshRequest,
	progress func(current, total int, message string),
) (*pglock.Lock, error) {
	interval := e.lockRetryInterval
	if interval <= 0 {
		interval = defaultLibraryLockRetryInterval
	}
	announced := false
	for {
		lock, acquired, err := pglock.TryAcquire(ctx, e.lockPool, libraryRefreshLockKey(req.LibraryID))
		if err != nil {
			return nil, fmt.Errorf("lock library %d for refresh: %w", req.LibraryID, err)
		}
		if acquired {
			return lock, nil
		}
		if !req.waitForLibraryLock {
			return nil, ErrLibraryRefreshInProgress
		}
		if !announced && progress != nil {
			progress(0, 0, "Waiting for an earlier refresh of this library to stop")
			announced = true
		}
		if err := waitWithContext(ctx, interval); err != nil {
			return nil, err
		}
	}
}

func normalizeLibraryRefreshMode(mode LibraryRefreshMode) LibraryRefreshMode {
	if mode == LibraryRefreshModeFull {
		return LibraryRefreshModeFull
	}
	return LibraryRefreshModeQuick
}

func waitWithContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (e *LibraryRefreshExecutor) ensureLibraryEnabled(ctx context.Context, libraryID int) error {
	if e == nil || e.folderRepo == nil {
		return nil
	}
	folder, err := e.folderRepo.GetByID(ctx, libraryID)
	if err != nil {
		return fmt.Errorf("load library %d: %w", libraryID, err)
	}
	if !folder.Enabled {
		return fmt.Errorf("library %d is disabled", libraryID)
	}
	return nil
}

package usercollections

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/collectionutil"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// ErrOwnerAccessUnavailable reports that a sync could not resolve what the
// collection's owner profile may access. The sync records it as the
// collection's failed status and leaves the members unchanged; it never fills
// the collection from the whole catalog instead.
var ErrOwnerAccessUnavailable = errors.New("couldn't check which titles this collection's owner can access, so the collection was not updated")

// SourceError is a sync that failed reading the collection's source list,
// such as MDBList or TMDB refusing or not answering the request. Its message
// is the one RunSync stores on the collection.
type SourceError struct{ Err error }

func (e *SourceError) Error() string { return e.Err.Error() }

func (e *SourceError) Unwrap() error { return e.Err }

// recordFailedSyncTimeout bounds the write that stores a failed sync. It runs
// detached from the sync's context, which may be the one that just expired.
const recordFailedSyncTimeout = 10 * time.Second

// Service performs sync runs for user-owned imported collections. The result
// of each sync is written into user_personal_collection_items via the
// per-user store. Members are limited to titles the collection's owner
// profile can access, so the item limit fills with titles the owner can see;
// catalog reads still apply each viewer's own access on top.
type Service struct {
	storeProvider userstore.UserStoreProvider
	items         *catalog.ItemRepository
	libraryItems  *catalog.LibraryItemRepository
	owners        catalog.PersonalCollectionAccess
	httpClient    *http.Client
	logger        *slog.Logger

	TMDBCollections catalog.TMDBCollectionFetcher
	TMDBLists       catalog.TMDBListFetcher

	// MDBList reads a list the public MDBList feed refuses, such as a
	// private one, with the owner profile's own MDBList connection. Nil
	// leaves such lists failing with the feed's refusal. It never falls back
	// to the server's MDBList key, which could read lists of an account the
	// profile doesn't own.
	MDBList ProfileMDBListReader

	// Collages builds the collage of a synced collection without an uploaded
	// or imported poster; nil when artwork storage is not configured.
	Collages *catalog.PersonalCollectionCollages
}

// NewService builds the sync service. owners resolves each collection
// owner's access; without it every sync fails with ErrOwnerAccessUnavailable.
func NewService(
	storeProvider userstore.UserStoreProvider,
	items *catalog.ItemRepository,
	libraryItems *catalog.LibraryItemRepository,
	owners catalog.PersonalCollectionAccess,
	httpClient *http.Client,
	logger *slog.Logger,
) *Service {
	httpClient = collectionutil.MDBListHTTPClient(httpClient)
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		storeProvider: storeProvider,
		items:         items,
		libraryItems:  libraryItems,
		owners:        owners,
		httpClient:    httpClient,
		logger:        logger,
	}
}

// SyncResult summarizes the outcome of one sync run.
type SyncResult struct {
	Status         string    `json:"status"`
	Message        string    `json:"message"`
	ItemsMatched   int       `json:"items_matched"`
	ItemsUnmatched int       `json:"items_unmatched"`
	StartedAt      time.Time `json:"started_at"`
	CompletedAt    time.Time `json:"completed_at"`
}

// SyncCollection loads the collection by id and dispatches to the right
// per-source sync implementation.
func (s *Service) SyncCollection(ctx context.Context, userID int, collectionID string) (*SyncResult, error) {
	store, err := s.storeProvider.ForUser(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("opening user store: %w", err)
	}
	collection, err := store.GetCollection(ctx, collectionID)
	if err != nil {
		return nil, err
	}
	result, _, err := s.RunSync(ctx, userID, store, collection)
	return result, err
}

// ProfileMDBListReader reads an MDBList list with a profile's own MDBList
// connection (watchsync.MDBListProfileLists). Refusals are
// *collectionutil.MDBListReadError or one of the collectionutil
// ErrMDBListNo… errors.
type ProfileMDBListReader interface {
	ListItems(ctx context.Context, userID int, profileID, listURL string, maxEntries int) ([]collectionutil.MDBListEntry, error)
}

// sourceMatcher fetches a collection's source list and returns, for each
// entry in source order, the catalog content_id it names ("" when the
// catalog has no such title).
type sourceMatcher func(ctx context.Context, collection *userstore.Collection, cfg SourceConfig) ([]string, error)

// RunSync syncs an already-loaded collection of account userID. Handlers
// that have validated ownership pass the collection in to avoid a second
// GetCollection round trip. Returns both the sync result and the post-sync
// collection state so callers can render the updated row without an extra
// read. A sync that fails before it writes anything is recorded as the
// collection's failed status with the error's message, whether it ran on
// import, on a schedule or by hand, and the members, item count and next run
// stay as they were. A collection with no source is left alone.
func (s *Service) RunSync(ctx context.Context, userID int, store userstore.UserStore, collection *userstore.Collection) (*SyncResult, *userstore.Collection, error) {
	fail := func(err error) (*SyncResult, *userstore.Collection, error) {
		s.recordFailedSync(ctx, userID, store, collection, logredact.SanitizeURLError(err).Error())
		return nil, nil, err
	}
	cfg, err := ParseSourceConfig(collection.SourceConfig)
	if err != nil {
		return fail(fmt.Errorf("parsing source_config: %w", err))
	}
	var match sourceMatcher
	switch cfg.Mode {
	case SourceModeMDBList:
		match = func(ctx context.Context, collection *userstore.Collection, cfg SourceConfig) ([]string, error) {
			return s.matchMDBList(ctx, userID, collection, cfg)
		}
	case SourceModeTMDBPreset:
		match = s.matchTMDB
	case SourceModeTMDBList:
		match = s.matchTMDBList
	default:
		return nil, nil, ErrSyncUnsupported
	}
	startedAt := time.Now().UTC()
	// ownerFilter records its own failure.
	owner, err := s.ownerFilter(ctx, userID, store, collection)
	if err != nil {
		return nil, nil, err
	}
	contentIDs, err := match(ctx, collection, cfg)
	if err != nil {
		return fail(err)
	}
	members, scanned, unmatched, err := s.selectMembers(ctx, owner, cfg, contentIDs)
	if err != nil {
		return fail(err)
	}
	if err := store.ReplaceCollectionItems(ctx, collection.ID, members); err != nil {
		return fail(err)
	}
	// The members are replaced, so a failure recording the sync is not
	// recorded over them with the old item count.
	result, updated, err := s.applyResult(ctx, store, collection, startedAt, members, len(contentIDs), scanned, unmatched)
	if err == nil {
		s.refreshCollage(userID, store, updated, owner)
	}
	return result, updated, err
}

// refreshCollage builds, in the background, the collage a synced collection
// shows its owner when it has no uploaded or imported poster. A sync has no
// request, so the owner's content access stands in for the owner's own read;
// other viewers' collages are built when they first read the collection.
func (s *Service) refreshCollage(userID int, store userstore.UserStore, c *userstore.Collection, owner catalog.AccessFilter) {
	RefreshCollage(s.Collages, store, userID, c, owner)
}

// ownerFilter resolves the access of the collection's owner profile, which
// limits its members. A scheduled sync has no request, so the owner is the
// only profile whose access can apply. When it cannot be resolved, the sync
// fails: the failure is recorded on the collection, so the owner sees it
// whether the sync ran on a schedule or by hand, and its members stay as
// they were.
func (s *Service) ownerFilter(ctx context.Context, userID int, store userstore.UserStore, collection *userstore.Collection) (catalog.AccessFilter, error) {
	var (
		filter catalog.AccessFilter
		err    error
	)
	switch {
	case s.owners == nil:
		err = errors.New("owner access is not configured")
	case collection.CreatorProfileID == "":
		err = errors.New("the collection has no owner profile")
	default:
		filter, err = s.owners.OwnerFilter(ctx, userID, collection.CreatorProfileID)
	}
	if err == nil {
		return filter, nil
	}
	s.logger.ErrorContext(ctx, "user collection sync: resolving owner access failed",
		"user_id", userID,
		"collection_id", collection.ID,
		"owner_profile_id", collection.CreatorProfileID,
		"error", err,
	)
	s.recordFailedSync(ctx, userID, store, collection, ErrOwnerAccessUnavailable.Error())
	return catalog.AccessFilter{}, ErrOwnerAccessUnavailable
}

// recordFailedSync stores a failed sync with message on the collection,
// keeping its members, item count and next run. It writes only while the
// collection's last sync is still the one this sync started from, so a sync
// that started later and finished first keeps its result.
func (s *Service) recordFailedSync(ctx context.Context, userID int, store userstore.UserStore, collection *userstore.Collection, message string) {
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordFailedSyncTimeout)
	defer cancel()
	if err := store.UpdateCollectionSyncState(recordCtx, userstore.UpdateCollectionSyncStateInput{
		ID:                collection.ID,
		Status:            "failed",
		Message:           message,
		ItemCount:         collection.ItemCount,
		LastSyncAt:        time.Now().UTC(),
		NextSyncAt:        collection.NextSyncAt,
		ScheduleAtStart:   collection.SyncSchedule,
		NextSyncAtAtStart: collection.NextSyncAt,
		RequireLastSyncAt: true,
		LastSyncAtAtStart: collection.LastSyncAt,
	}); err != nil {
		s.logger.ErrorContext(ctx, "user collection sync: recording the failed sync failed",
			"user_id", userID,
			"collection_id", collection.ID,
			"error", err,
		)
	}
}

// ── MDBList ──────────────────────────────────────────────────────────────────

// matchMDBList matches the collection's MDBList list. A list the public feed
// refuses is read with the MDBList connection of the collection's owner
// profile, never the profile that asked for the sync.
func (s *Service) matchMDBList(ctx context.Context, userID int, collection *userstore.Collection, cfg SourceConfig) ([]string, error) {
	urls := collectionutil.MDBListURLCandidates(cfg.URL, collection.SourceURL)
	if len(urls) == 0 {
		return nil, fmt.Errorf("mdblist sync: url is required")
	}

	fetchLimit := collectionutil.SourceFetchLimit(cfg.Limit)
	entries, err := collectionutil.FetchMDBListEntries(ctx, s.httpClient, urls, fetchLimit, func(ref collectionutil.MDBListRef, feedErr *collectionutil.MDBListFeedError) ([]collectionutil.MDBListEntry, error) {
		return s.readMDBListWithOwnerConnection(ctx, userID, collection.CreatorProfileID, ref, fetchLimit, feedErr)
	})
	if err != nil {
		return nil, &SourceError{Err: err}
	}

	var movieBatch, seriesBatch catalog.ExternalIDBatch
	for _, entry := range entries {
		batch := &movieBatch
		if entry.ItemType() == "series" {
			batch = &seriesBatch
		}
		if entry.ID > 0 {
			batch.TMDBIDs = append(batch.TMDBIDs, fmt.Sprintf("%d", entry.ID))
		}
		if entry.IMDbID != "" {
			batch.IMDbIDs = append(batch.IMDbIDs, entry.IMDbID)
		}
		if entry.TVDBID != nil && *entry.TVDBID > 0 && batch == &seriesBatch {
			batch.TVDBIDs = append(batch.TVDBIDs, fmt.Sprintf("%d", *entry.TVDBID))
		}
	}

	movieLookup, err := s.items.GetByExternalIDs(ctx, movieBatch, "movie")
	if err != nil {
		return nil, err
	}
	seriesLookup, err := s.items.GetByExternalIDs(ctx, seriesBatch, "series")
	if err != nil {
		return nil, err
	}

	return matchEntries(len(entries), func(i int) string {
		entry := entries[i]
		itemType := entry.ItemType()
		lookup := movieLookup
		if itemType == "series" {
			lookup = seriesLookup
		}
		var tvdb string
		if entry.TVDBID != nil && *entry.TVDBID > 0 {
			tvdb = fmt.Sprintf("%d", *entry.TVDBID)
		}
		var tmdb string
		if entry.ID > 0 {
			tmdb = fmt.Sprintf("%d", entry.ID)
		}
		return lookup.Resolve(itemType, tvdb, tmdb, entry.IMDbID)
	}), nil
}

// readMDBListWithOwnerConnection reads a list the public feed refused with
// the owner profile's MDBList connection. Its errors are the messages the
// sync stores, which say what to change.
func (s *Service) readMDBListWithOwnerConnection(ctx context.Context, userID int, ownerProfileID string, ref collectionutil.MDBListRef, maxEntries int, feedErr *collectionutil.MDBListFeedError) ([]collectionutil.MDBListEntry, error) {
	if feedErr == nil {
		// The feed answered empty. The connection reads lists through the
		// watch provider plugin, which returns no episodes either, so an
		// episode list stays empty here.
		return nil, nil
	}
	if s.MDBList == nil || ownerProfileID == "" {
		return nil, feedErr
	}
	entries, err := s.MDBList.ListItems(ctx, userID, ownerProfileID, ref.URL(), maxEntries)
	if err == nil {
		return entries, nil
	}
	var readErr *collectionutil.MDBListReadError
	switch {
	case errors.Is(err, collectionutil.ErrMDBListNoConnection):
		return nil, fmt.Errorf("%w. To sync a private list, connect MDBList for this profile in Settings › Watch providers with the account that owns the list", feedErr)
	case errors.Is(err, collectionutil.ErrMDBListNoProvider):
		return nil, fmt.Errorf("%w. Private lists sync through the MDBList watch provider, which this server doesn't have", feedErr)
	case errors.Is(err, collectionutil.ErrMDBListProviderTooOld):
		return nil, fmt.Errorf("%w. Update the MDBList watch provider plugin to sync private lists", feedErr)
	case !errors.As(err, &readErr):
		// The text becomes the collection's stored sync message.
		if msg := logredact.SanitizeText(err.Error()); msg != err.Error() {
			return nil, errors.New(msg)
		}
		return nil, err
	case readErr.Kind == collectionutil.MDBListKeyRejected:
		return nil, errors.New("MDBList rejected this profile's MDBList connection. Reconnect it in Settings › Watch providers")
	case readErr.Kind == collectionutil.MDBListRateLimited:
		return nil, errors.New("this profile's MDBList connection has used up its daily MDBList limit. The next sync tries again")
	case readErr.Reason != "":
		return nil, fmt.Errorf("%s. If the list is private, connect MDBList for this profile with the account that owns it", logredact.SanitizeText(readErr.Reason))
	default:
		return nil, errors.New("this profile's MDBList connection can't read this list. If it is private, connect MDBList for this profile with the account that owns it")
	}
}

// matchEntries resolves each of total source entries to its catalog
// content_id, in source order.
func matchEntries(total int, resolve func(i int) string) []string {
	contentIDs := make([]string, total)
	for i := range contentIDs {
		contentIDs[i] = resolve(i)
	}
	return contentIDs
}

// selectMembers picks the collection's members from the matched source
// entries: titles the owner can access and, when the source config names
// libraries, that are in one of them. All matches are checked before the item
// limit applies, so titles the owner can't access never use up the limit.
func (s *Service) selectMembers(ctx context.Context, owner catalog.AccessFilter, cfg SourceConfig, contentIDs []string) ([]userstore.CollectionItemReplacement, int, int, error) {
	ids := make([]string, 0, len(contentIDs))
	seen := make(map[string]struct{}, len(contentIDs))
	for _, id := range contentIDs {
		if _, dup := seen[id]; id == "" || dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	allowed, err := s.items.EnsureAccessibleIDs(ctx, ids, owner)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("checking the owner's access to matched titles: %w", err)
	}
	if len(cfg.LibraryIDs) > 0 && s.libraryItems != nil {
		// A title must sit in a chosen library the owner can also access, not
		// pass each check through a different library.
		libraries := cfg.LibraryIDs
		if owner.AllowedLibraryIDs != nil {
			libraries = slices.DeleteFunc(slices.Clone(libraries), func(id int) bool {
				return !slices.Contains(owner.AllowedLibraryIDs, id)
			})
		}
		inLibraries := map[string]bool{}
		if len(libraries) > 0 {
			inLibraries, err = s.libraryItems.GetItemsInFolders(ctx, ids, libraries)
			if err != nil {
				return nil, 0, 0, err
			}
		}
		for id := range allowed {
			allowed[id] = inLibraries[id]
		}
	}
	members, scanned, unmatched := pickMembers(contentIDs, allowed, cfg.Limit)
	return members, scanned, unmatched, nil
}

// pickMembers walks the matched source entries in order and keeps each
// allowed title once, until limit members are kept. It returns the members,
// the number of entries scanned, and how many of those were unmatched. An
// entry whose title is not allowed counts as unmatched, exactly like one the
// catalog lacks, so the sync summary never reveals titles outside the
// owner's access.
func pickMembers(contentIDs []string, allowed map[string]bool, limit *int) ([]userstore.CollectionItemReplacement, int, int) {
	capacity := len(contentIDs)
	if limit != nil && *limit > 0 && *limit < capacity {
		capacity = *limit
	}
	members := make([]userstore.CollectionItemReplacement, 0, capacity)
	seen := make(map[string]struct{}, capacity)
	scanned, unmatched := 0, 0
	for _, id := range contentIDs {
		scanned++
		if !allowed[id] {
			unmatched++
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		members = append(members, userstore.CollectionItemReplacement{MediaItemID: id, Position: len(members)})
		if collectionutil.ItemLimitReached(len(members), limit) {
			break
		}
	}
	return members, scanned, unmatched
}

// ── TMDB presets ─────────────────────────────────────────────────────────────

func (s *Service) matchTMDB(ctx context.Context, _ *userstore.Collection, cfg SourceConfig) ([]string, error) {
	if s.TMDBCollections == nil {
		return nil, fmt.Errorf("TMDB sync requires configured TMDB access")
	}
	preset := cfg.Preset
	mediaType := cfg.MediaType
	timeWindow := cfg.TimeWindow
	if timeWindow == "" && preset == "trending" {
		timeWindow = "day"
	}
	limit := collectionutil.SourceFetchLimit(cfg.Limit)
	results, err := s.TMDBCollections.GetCollectionPreset(ctx, preset, mediaType, timeWindow, limit)
	if err != nil {
		// The error text reaches the collection's stored sync message, and a
		// transport error embeds the request URL, which carries the API key.
		return nil, &SourceError{Err: fmt.Errorf("fetching TMDB preset: %w", logredact.SanitizeURLError(err))}
	}
	return catalog.MatchTMDBEntries(ctx, s.items, s.TMDBCollections, results)
}

// ── TMDB lists ───────────────────────────────────────────────────────────────

func (s *Service) matchTMDBList(ctx context.Context, collection *userstore.Collection, cfg SourceConfig) ([]string, error) {
	if s.TMDBLists == nil {
		return nil, fmt.Errorf("TMDB list sync requires configured TMDB access")
	}
	listURL := cfg.URL
	if strings.TrimSpace(listURL) == "" {
		listURL = collection.SourceURL
	}
	listID, err := collectionutil.ParseTMDBListURL(listURL)
	if err != nil {
		return nil, fmt.Errorf("TMDB list sync: %w", err)
	}
	results, err := s.TMDBLists.GetList(ctx, listID, collectionutil.SourceFetchLimit(cfg.Limit))
	if err != nil {
		return nil, &SourceError{Err: fmt.Errorf("fetching TMDB list %d: %w", listID, logredact.SanitizeURLError(err))}
	}
	return catalog.MatchTMDBEntries(ctx, s.items, s.TMDBLists, results)
}

// ── Result application ───────────────────────────────────────────────────────

func (s *Service) applyResult(
	ctx context.Context,
	store userstore.UserStore,
	collection *userstore.Collection,
	startedAt time.Time,
	matched []userstore.CollectionItemReplacement,
	sourceTotal int,
	scanned int,
	unmatched int,
) (*SyncResult, *userstore.Collection, error) {
	completedAt := time.Now().UTC()

	status := "success"
	// Report the full source size as the denominator so users see
	// "Matched 10 of 200" rather than "Matched 10 of 10" when the limit
	// truncated mid-source; the trailing clause exposes the actual scan depth.
	message := fmt.Sprintf("Matched %d of %d entries", len(matched), sourceTotal)
	if scanned < sourceTotal {
		message = fmt.Sprintf("%s (item limit reached after %d scanned)", message, scanned)
	}

	var nextSyncAt *time.Time
	if collection.SyncSchedule != nil && *collection.SyncSchedule != "" {
		nextSyncAt = catalog.ComputeNextSyncAtFrom(*collection.SyncSchedule, completedAt)
	}

	if err := store.UpdateCollectionSyncState(ctx, userstore.UpdateCollectionSyncStateInput{
		ID:                collection.ID,
		Status:            status,
		Message:           message,
		ItemCount:         len(matched),
		LastSyncAt:        completedAt,
		NextSyncAt:        nextSyncAt,
		ScheduleAtStart:   collection.SyncSchedule,
		NextSyncAtAtStart: collection.NextSyncAt,
	}); err != nil {
		return nil, nil, err
	}

	// Read the row back: a schedule edited while the sync ran, on any node,
	// kept its own next run, and the caller renders what was stored.
	updated, err := store.GetCollection(ctx, collection.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("reading the synced collection: %w", err)
	}

	s.logger.InfoContext(ctx, "user collection synced",
		"collection_id", collection.ID,
		"status", status,
		"matched", len(matched),
		"unmatched", unmatched,
		"scanned", scanned,
		"total", sourceTotal,
		"duration", completedAt.Sub(startedAt).Round(time.Millisecond),
	)

	return &SyncResult{
		Status:         status,
		Message:        message,
		ItemsMatched:   len(matched),
		ItemsUnmatched: unmatched,
		StartedAt:      startedAt,
		CompletedAt:    completedAt,
	}, updated, nil
}

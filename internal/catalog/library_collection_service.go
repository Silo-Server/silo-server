package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/collage"
	"github.com/Silo-Server/silo-server/internal/collectionutil"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/mdblist"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/ratingsources"
)

// TMDBCollectionEntry is a lightweight TMDB preset result used by the collection sync.
type TMDBCollectionEntry struct {
	ID        int
	MediaType string
	Title     string
	IMDbID    string
	TVDBID    int
}

// TMDBCollectionFetcher abstracts the TMDB preset API so the catalog package
// does not import the tmdb package directly.
type TMDBCollectionFetcher interface {
	GetCollectionPreset(ctx context.Context, preset, mediaType, timeWindow string, limit int) ([]TMDBCollectionEntry, error)
}

// TMDBCollectionByIDFetcher abstracts TMDB's /collection/{id} franchise/saga
// endpoint. It returns the curated, ordered list of parts in a TMDB
// collection (e.g. all MCU films in MCU collection 86311). Entries carry only
// their TMDB IDs; MatchTMDBEntries asks the fetcher for more when it needs
// them.
//
// Implementations are expected to deal with pagination internally — TMDB
// collection responses are single-page, so this is currently trivial.
type TMDBCollectionByIDFetcher interface {
	GetCollection(ctx context.Context, id int) ([]TMDBCollectionEntry, error)
}

// TMDBDiscoverParams mirrors templates.TMDBDiscoverSpec so the catalog package
// can hand discover params to the fetcher without importing the tmdb package
// directly.
type TMDBDiscoverParams struct {
	WithGenres       []int
	WithoutGenres    []int
	SortBy           string
	VoteCountGte     int
	VoteAverageGte   float64
	ReleaseDateGte   string
	ReleaseDateLte   string
	Certifications   []string
	CertificationLte string
	WithRuntimeGte   int
	WithRuntimeLte   int
	OriginalLanguage string
}

// TMDBDiscoverFetcher abstracts TMDB's `/discover/{movie,tv}` endpoint so the
// catalog package does not import the tmdb package directly.
type TMDBDiscoverFetcher interface {
	Discover(ctx context.Context, mediaType string, params TMDBDiscoverParams, limit int) ([]TMDBCollectionEntry, error)
}

// TMDBListFetcher abstracts TMDB's `/list/{id}` endpoint for public,
// user-authored lists. Entries come back in list order, carrying only their
// TMDB IDs like the other TMDB fetchers. A limit <= 0 reads the whole list.
type TMDBListFetcher interface {
	GetList(ctx context.Context, id, limit int) ([]TMDBCollectionEntry, error)
}

// MDBListListReader reads an MDBList list through the MDBList API with the
// server's key (internal/mdblist.Client). Refusals are
// *collectionutil.MDBListReadError.
type MDBListListReader interface {
	Configured() bool
	ListItems(ctx context.Context, ref collectionutil.MDBListRef, maxEntries int) ([]collectionutil.MDBListEntry, error)
}

// CollageGenerator composes and stores collection collages. Stored collages
// are deleted through the artwork revision collector, never directly.
type CollageGenerator interface {
	// CollectionCollagePath returns the path ComposeCollectionCollage stores
	// the collection's collage key under.
	CollectionCollagePath(collectionID, key string) string
	// ComposeCollectionCollage composes a poster from the source poster paths,
	// in order, and stores it as the collection's collage key. It returns the
	// stored poster path and its thumbhash, or collage.ErrNotEnoughImages when
	// no source image is usable.
	ComposeCollectionCollage(ctx context.Context, collectionID, key string, sources []string) (path, thumbhash string, err error)
}

var ErrLibraryCollectionSyncUnsupported = errors.New("smart collections cannot be synchronized")

// ErrLibraryCollectionSyncModeUnsupported reports a collection whose source
// mode has no importer. Manual collections carry no mode at all, so a sync
// request for one lands here; it is a caller mistake, not a server fault.
var ErrLibraryCollectionSyncModeUnsupported = errors.New("unsupported collection sync mode")

type LibraryCollectionService struct {
	collections  *LibraryCollectionRepository
	items        *ItemRepository
	libraryItems *LibraryItemRepository
	// episodes and seasons match the episodes and seasons of an MDBList
	// list.
	episodes   *EpisodeRepository
	seasons    *SeasonRepository
	httpClient *http.Client

	// TMDBCollections is nil when TMDB is not configured.
	TMDBCollections TMDBCollectionFetcher

	// TMDBFranchises is nil when TMDB is not configured. It serves the
	// `tmdb_collection` source mode (curated franchises / sagas).
	TMDBFranchises TMDBCollectionByIDFetcher

	// TMDBDiscovers is nil when TMDB is not configured. It serves the
	// `tmdb_discover` source mode (genre matrices, decade filters, etc.).
	TMDBDiscovers TMDBDiscoverFetcher

	// TMDBLists is nil when TMDB is not configured. It serves the `tmdb_list`
	// source mode (public user-authored lists).
	TMDBLists TMDBListFetcher

	// MDBList reads a list the public MDBList feed refuses, such as a
	// private one, through the MDBList API with the server's key. Nil
	// leaves such lists failing with the feed's refusal.
	MDBList MDBListListReader

	// CollageGen is nil when S3/image processing is not configured.
	CollageGen CollageGenerator

	// RatingSources tells which optional ratings clients are shown, so a smart
	// collection's collage skips a default or own sort by a hidden one. Nil
	// shows only IMDb and TMDB.
	RatingSources *ratingsources.Policy

	collageBuildsOnce sync.Once
	collageBuilds     *collageBuildQueue
}

func NewLibraryCollectionService(
	collections *LibraryCollectionRepository,
	items *ItemRepository,
	libraryItems *LibraryItemRepository,
	httpClient *http.Client,
) *LibraryCollectionService {
	httpClient = collectionutil.MDBListHTTPClient(httpClient)

	svc := &LibraryCollectionService{
		collections:  collections,
		items:        items,
		libraryItems: libraryItems,
		httpClient:   httpClient,
	}
	if items != nil {
		svc.episodes = NewEpisodeRepository(items.pool)
		svc.seasons = NewSeasonRepository(items.pool)
	}
	return svc
}

// CollectionBuilders holds per-builder item limits for synced collections.
type CollectionBuilders struct {
	MDBList int `json:"mdblist,omitempty"`
}

type SyncCollectionOptions struct {
	SkipCollage bool
}

type libraryCollectionSourceConfig struct {
	Mode       string              `json:"mode"`
	Provider   string              `json:"provider,omitempty"`
	Preset     string              `json:"preset,omitempty"`
	URL        string              `json:"url,omitempty"`
	ListURL    string              `json:"list_url,omitempty"`
	MediaType  string              `json:"media_type,omitempty"`
	TimeWindow string              `json:"time_window,omitempty"`
	ProfileID  string              `json:"profile_id,omitempty"`
	Limit      *int                `json:"limit,omitempty"`
	Builders   *CollectionBuilders `json:"builders,omitempty"`
	// CollectionID is the TMDB collection ID for the `tmdb_collection` mode.
	// Stored as a plain int (not *int) so zero round-trips as "unset" via the
	// omitempty tag — the sync path treats 0 as a placeholder sentinel.
	CollectionID int `json:"collection_id,omitempty"`

	// Discover holds the TMDB /discover parameters for the `tmdb_discover`
	// mode. The pointer lets the JSON omit the object entirely for non-
	// discover modes so existing tmdb_preset / mdblist_json
	// configs round-trip unchanged.
	Discover *libraryCollectionDiscoverConfig `json:"discover,omitempty"`
}

// TMDBCollectionSourceUnset reports whether a collection's source names no
// TMDB collection: the placeholder a franchise template creates until an
// administrator sets one.
func TMDBCollectionSourceUnset(sourceConfig json.RawMessage) bool {
	var cfg libraryCollectionSourceConfig
	return json.Unmarshal(sourceConfig, &cfg) != nil || cfg.CollectionID <= 0
}

// TMDBCollectionSourceID is the TMDB collection a collection syncs from, or
// false when its source is not a TMDB collection.
func TMDBCollectionSourceID(sourceConfig json.RawMessage) (int64, bool) {
	var cfg libraryCollectionSourceConfig
	if json.Unmarshal(sourceConfig, &cfg) != nil || cfg.Mode != "tmdb_collection" || cfg.CollectionID <= 0 {
		return 0, false
	}
	return int64(cfg.CollectionID), true
}

// libraryCollectionDiscoverConfig persists TMDB /discover filters in the
// collection's source_config JSON. Field names follow the TMDBDiscoverSpec
// JSON contract so the on-disk shape matches the template spec.
type libraryCollectionDiscoverConfig struct {
	WithGenres       []int    `json:"with_genres,omitempty"`
	WithoutGenres    []int    `json:"without_genres,omitempty"`
	SortBy           string   `json:"sort_by"`
	VoteCountGte     int      `json:"vote_count_gte,omitempty"`
	VoteAverageGte   float64  `json:"vote_average_gte,omitempty"`
	ReleaseDateGte   string   `json:"release_date_gte,omitempty"`
	ReleaseDateLte   string   `json:"release_date_lte,omitempty"`
	Certifications   []string `json:"certifications,omitempty"`
	CertificationLte string   `json:"certification_lte,omitempty"`
	WithRuntimeGte   int      `json:"with_runtime_gte,omitempty"`
	WithRuntimeLte   int      `json:"with_runtime_lte,omitempty"`
	OriginalLanguage string   `json:"original_language,omitempty"`
}

func (s *LibraryCollectionService) SyncCollection(ctx context.Context, collectionID string) (*models.LibraryCollectionSyncRun, error) {
	return s.SyncCollectionWithOptions(ctx, collectionID, SyncCollectionOptions{})
}

func (s *LibraryCollectionService) SyncCollectionWithOptions(ctx context.Context, collectionID string, opts SyncCollectionOptions) (*models.LibraryCollectionSyncRun, error) {
	collection, err := s.collections.GetByID(ctx, collectionID)
	if err != nil {
		return nil, err
	}
	if IsLiveQueryType(collection.CollectionType) {
		return nil, ErrLibraryCollectionSyncUnsupported
	}

	var source libraryCollectionSourceConfig
	if err := json.Unmarshal(collection.SourceConfig, &source); err != nil {
		return nil, fmt.Errorf("parsing collection source config: %w", err)
	}

	startedAt := syncTimestamp()
	var run *models.LibraryCollectionSyncRun
	switch source.Mode {
	case "smart":
		return nil, ErrLibraryCollectionSyncUnsupported
	case "mdblist_json":
		run, err = s.syncMDBListCollection(ctx, collection, collectionutil.MDBListURLCandidates(source.URL, collection.SourceURL), source.Limit, opts)
	case "tmdb_preset":
		run, err = s.syncTMDBPresetCollection(ctx, collection, source, opts)
	case "tmdb_collection":
		run, err = s.syncTMDBFranchiseCollection(ctx, collection, source, opts)
	case "tmdb_discover":
		run, err = s.syncTMDBDiscoverCollection(ctx, collection, source, opts)
	case "tmdb_list":
		run, err = s.syncTMDBListCollection(ctx, collection, source, opts)
	default:
		return nil, fmt.Errorf("%w: %s", ErrLibraryCollectionSyncModeUnsupported, source.Mode)
	}
	if err != nil && run == nil {
		// A source error that returned before RecordSyncRun would otherwise
		// leave last_sync_status on the previous success. The ctx may be the
		// one that just expired, so the insert runs detached from it. The
		// message is stored and shown to admins, and a transport error embeds
		// the request URL, which for TMDB carries the API key.
		recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		message := logredact.SanitizeURLError(err).Error()
		if _, recordErr := s.recordFailedCollectionSync(recordCtx, collection.ID, startedAt, message); recordErr != nil {
			slog.ErrorContext(ctx, "recording failed collection sync run", "component", "catalog",
				"collection_id", collection.ID,
				"error", recordErr,
			)
		}
	}
	return run, err
}

func (s *LibraryCollectionService) syncMDBListCollection(ctx context.Context, collection *models.LibraryCollection, listURLs []string, limit *int, opts SyncCollectionOptions) (*models.LibraryCollectionSyncRun, error) {
	startedAt := syncTimestamp()

	if len(listURLs) == 0 {
		return nil, fmt.Errorf("mdblist sync: url is required")
	}
	// Read only as far as the same fetch-multiplier bound used for TMDB
	// sources. MDBList lists can hold thousands of entries; without this,
	// the two GetByExternalIDs IN arrays balloon to the full list size even
	// when the user's limit is small.
	fetchLimit := collectionutil.SourceFetchLimit(limit)
	entries, err := collectionutil.FetchMDBListEntries(ctx, s.httpClient, listURLs, fetchLimit, func(ref collectionutil.MDBListRef, feedErr *collectionutil.MDBListFeedError) ([]collectionutil.MDBListEntry, error) {
		return s.readMDBListWithServerKey(ctx, ref, fetchLimit, feedErr)
	})
	if errors.Is(err, errMDBListEmptyFeedNeedsKey) {
		return s.recordCollectionSyncOutcome(ctx, collection.ID, "warning", startedAt, err.Error())
	}
	if err != nil {
		return nil, err
	}

	// Pre-fetch all external-ID lookups grouped by item type (movie vs series)
	// in two batched queries instead of up to 3×N GetByExternalID calls
	// (audit 2026-05-01 §3.7).
	var movieBatch, seriesBatch ExternalIDBatch
	for _, entry := range entries {
		itemType := entry.ItemType()
		if entry.ID > 0 {
			idStr := fmt.Sprintf("%d", entry.ID)
			if itemType == "movie" {
				movieBatch.TMDBIDs = append(movieBatch.TMDBIDs, idStr)
			} else {
				seriesBatch.TMDBIDs = append(seriesBatch.TMDBIDs, idStr)
			}
		}
		if entry.IMDbID != "" {
			if itemType == "movie" {
				movieBatch.IMDbIDs = append(movieBatch.IMDbIDs, entry.IMDbID)
			} else {
				seriesBatch.IMDbIDs = append(seriesBatch.IMDbIDs, entry.IMDbID)
			}
		}
		if entry.TVDBID != nil && *entry.TVDBID > 0 && itemType != "movie" {
			seriesBatch.TVDBIDs = append(seriesBatch.TVDBIDs, fmt.Sprintf("%d", *entry.TVDBID))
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
	parts, err := s.matchMDBListEpisodesAndSeasons(ctx, entries)
	if err != nil {
		return nil, err
	}

	// First pass: collect ALL candidate content_ids per entry in priority
	// order. The legacy resolveMDBListEntry walked every external-ID hit and
	// returned the first library-resident match, so we must keep the full
	// candidate list (not just the highest-priority hit) for the membership
	// check below.
	type resolvedEntry struct {
		entryIndex int
		candidates []string
		// kind is the member kind of every candidate: an entry names
		// titles, or one episode or season.
		kind       string
		sourceRank int
	}
	resolved := make([]resolvedEntry, 0, len(entries))
	candidateIDs := make([]string, 0, len(entries))
	candidateSet := make(map[string]struct{}, len(entries))
	matchedItems := make([]LibraryCollectionItemInput, 0, len(entries))
	warnings := make([]string, 0)

	for index, entry := range entries {
		itemType := entry.ItemType()
		var lookup *ExternalIDLookup
		if itemType == "movie" {
			lookup = movieLookup
		} else {
			lookup = seriesLookup
		}
		candidates := pickCandidatesByPriority(lookup, entry, itemType)
		var kind string
		if part, ok := parts[index]; ok {
			candidates, kind = []string{part.id}, part.kind
		}
		if len(candidates) == 0 {
			continue
		}
		sourceRank := entry.Rank
		if sourceRank <= 0 {
			sourceRank = index + 1
		}
		resolved = append(resolved, resolvedEntry{entryIndex: index, candidates: candidates, kind: kind, sourceRank: sourceRank})
		for _, candidate := range candidates {
			if _, exists := candidateSet[candidate]; !exists {
				candidateSet[candidate] = struct{}{}
				candidateIDs = append(candidateIDs, candidate)
			}
		}
	}

	// Single batched library membership query covering EVERY candidate across
	// all entries (preserves the libraryID filter from the legacy
	// resolveMDBListEntry).
	libraryMembers, err := s.libraryItems.GetItemsInFolders(ctx, candidateIDs, collection.LibraryIDs)
	if err != nil {
		return nil, err
	}

	resolvedByIndex := make(map[int]resolvedEntry, len(resolved))
	for _, r := range resolved {
		resolvedByIndex[r.entryIndex] = r
	}

	scannedEntries := 0
	limitReached := false
	for index := range entries {
		scannedEntries = index + 1
		r, ok := resolvedByIndex[index]
		if !ok {
			continue
		}
		var chosen string
		for _, candidate := range r.candidates {
			if libraryMembers[candidate] {
				chosen = candidate
				break
			}
		}
		if chosen == "" {
			continue
		}
		matchedItems = append(matchedItems, LibraryCollectionItemInput{
			MediaItemID: chosen,
			Kind:        r.kind,
			Position:    len(matchedItems),
			SourceRank:  r.sourceRank,
		})
		if collectionutil.ItemLimitReached(len(matchedItems), limit) {
			limitReached = true
			break
		}
	}

	if err := s.collections.ReplaceItems(ctx, collection.ID, matchedItems); err != nil {
		return nil, err
	}

	status := "success"
	if len(warnings) > 0 {
		status = "warning"
	}
	warningsJSON, err := json.Marshal(warnings)
	if err != nil {
		return nil, fmt.Errorf("marshaling sync warnings: %w", err)
	}

	// Report the full source size as the denominator so operators can tell
	// "limit reached" apart from "perfect coverage of a small source"; the
	// extra clause exposes how many entries were actually scanned before the
	// break.
	message := fmt.Sprintf("Matched %d of %d entries", len(matchedItems), len(entries))
	if limitReached {
		message = fmt.Sprintf("%s (item limit reached after %d scanned)", message, scannedEntries)
	}

	completedAt := syncTimestamp()
	run, err := s.collections.RecordSyncRun(ctx, RecordLibraryCollectionSyncRunInput{
		CollectionID:   collection.ID,
		Status:         status,
		Message:        message,
		ItemsAdded:     len(matchedItems),
		ItemsRemoved:   0,
		ItemsMatched:   len(matchedItems),
		ItemsUnmatched: scannedEntries - len(matchedItems),
		Warnings:       warningsJSON,
		StartedAt:      startedAt,
		CompletedAt:    completedAt,
	})
	if err != nil {
		return nil, err
	}

	if !opts.SkipCollage {
		s.MaybeGenerateCollage(ctx, collection.ID)
	}

	return run, nil
}

func (s *LibraryCollectionService) syncTMDBPresetCollection(ctx context.Context, collection *models.LibraryCollection, cfg libraryCollectionSourceConfig, opts SyncCollectionOptions) (*models.LibraryCollectionSyncRun, error) {
	startedAt := syncTimestamp()

	if s.TMDBCollections == nil {
		return nil, fmt.Errorf("TMDB preset sync requires configured TMDB access")
	}

	preset := cfg.Preset
	mediaType := cfg.MediaType
	timeWindow := cfg.TimeWindow
	if timeWindow == "" && preset == "trending" {
		timeWindow = "day"
	}
	if mediaType == "" {
		switch preset {
		case "trending":
			mediaType = "all"
		case "popular", "top_rated", "now_playing", "upcoming":
			mediaType = "movie"
		case "airing_today", "on_the_air":
			mediaType = "tv"
		}
	}

	fetchLimit := collectionutil.SourceFetchLimit(cfg.Limit)
	results, err := s.TMDBCollections.GetCollectionPreset(ctx, preset, mediaType, timeWindow, fetchLimit)
	if err != nil {
		return nil, fmt.Errorf("fetching TMDB preset: %w", err)
	}

	slog.InfoContext(ctx, "TMDB preset sync: fetched results", "component", "catalog",
		"collection_id", collection.ID,
		"preset", preset,
		"media_type", mediaType,
		"time_window", timeWindow,
		"count", len(results),
	)

	return s.completeTMDBEntrySync(ctx, collection, s.TMDBCollections, results, cfg.Limit, startedAt, opts, "preset")
}

// syncTMDBFranchiseCollection populates a collection from TMDB's curated
// /collection/{id} franchise/saga endpoint. Items are written in TMDB's
// returned order (typically chronological by release date) without any
// re-sorting; the matcher resolves each part against the local library via
// TMDB / IMDb / TVDB IDs.
//
// A configured CollectionID of 0 is treated as a placeholder sentinel — the
// generic "TMDB Franchise" catalog template ships with collection_id=0 so
// admins can edit it after apply. Sync records a failed run with a clear
// message rather than fetching collection 0 (which TMDB does not have).
// validateTMDBFranchiseConfig returns a non-empty admin-facing failure message
// when the collection_id field is unsuitable for sync (0 = placeholder, < 0 =
// programmer error). Extracted as a pure helper so the message format can be
// unit-tested without spinning up the full sync stack.
func validateTMDBFranchiseConfig(collectionID int) string {
	switch {
	case collectionID == 0:
		return "TMDB franchise template requires a collection_id — edit the collection's source config and supply a real TMDB collection ID"
	case collectionID < 0:
		return fmt.Sprintf("TMDB collection_id must be > 0 (got %d)", collectionID)
	default:
		return ""
	}
}

func (s *LibraryCollectionService) syncTMDBFranchiseCollection(ctx context.Context, collection *models.LibraryCollection, cfg libraryCollectionSourceConfig, opts SyncCollectionOptions) (*models.LibraryCollectionSyncRun, error) {
	startedAt := syncTimestamp()

	if reason := validateTMDBFranchiseConfig(cfg.CollectionID); reason != "" {
		return s.recordFailedCollectionSync(ctx, collection.ID, startedAt, reason)
	}
	if s.TMDBFranchises == nil {
		return nil, fmt.Errorf("TMDB franchise sync requires configured TMDB access")
	}

	results, err := s.TMDBFranchises.GetCollection(ctx, cfg.CollectionID)
	if err != nil {
		return nil, fmt.Errorf("fetching TMDB collection: %w", err)
	}

	slog.InfoContext(ctx, "TMDB franchise sync: fetched results", "component", "catalog",
		"collection_id", collection.ID,
		"tmdb_collection_id", cfg.CollectionID,
		"count", len(results),
	)

	return s.completeTMDBEntrySync(ctx, collection, s.TMDBFranchises, results, cfg.Limit, startedAt, opts, "collection")
}

// validateTMDBDiscoverConfig returns a non-empty admin-facing failure message
// when the source_config is unsuitable for the discover sync path. Extracted
// as a pure helper so the message format can be unit-tested without spinning
// up the full sync stack.
//
// Returns the normalized media_type alongside the failure message: when the
// config is valid, the second return is the canonical media_type to use.
func validateTMDBDiscoverConfig(cfg libraryCollectionSourceConfig) (string, string) {
	if cfg.Discover == nil {
		return "TMDB discover sync requires a discover spec — edit the collection's source config", ""
	}
	mediaType := strings.TrimSpace(cfg.MediaType)
	if mediaType == "" {
		// Default to "movie" if unset so older configs without an explicit
		// media_type still run; discover collections must pick one or the
		// other on the TMDB side.
		mediaType = "movie"
	}
	if mediaType != "movie" && mediaType != "tv" {
		return fmt.Sprintf("TMDB discover sync: unsupported media_type %q", mediaType), ""
	}
	if strings.TrimSpace(cfg.Discover.SortBy) == "" {
		return "TMDB discover sync: sort_by is required", ""
	}
	return "", mediaType
}

func (s *LibraryCollectionService) syncTMDBDiscoverCollection(ctx context.Context, collection *models.LibraryCollection, cfg libraryCollectionSourceConfig, opts SyncCollectionOptions) (*models.LibraryCollectionSyncRun, error) {
	startedAt := syncTimestamp()

	if s.TMDBDiscovers == nil {
		return nil, fmt.Errorf("TMDB discover sync requires configured TMDB access")
	}
	reason, mediaType := validateTMDBDiscoverConfig(cfg)
	if reason != "" {
		return s.recordFailedCollectionSync(ctx, collection.ID, startedAt, reason)
	}

	params := TMDBDiscoverParams{
		WithGenres:       cfg.Discover.WithGenres,
		WithoutGenres:    cfg.Discover.WithoutGenres,
		SortBy:           cfg.Discover.SortBy,
		VoteCountGte:     cfg.Discover.VoteCountGte,
		VoteAverageGte:   cfg.Discover.VoteAverageGte,
		ReleaseDateGte:   cfg.Discover.ReleaseDateGte,
		ReleaseDateLte:   cfg.Discover.ReleaseDateLte,
		Certifications:   cfg.Discover.Certifications,
		CertificationLte: cfg.Discover.CertificationLte,
		WithRuntimeGte:   cfg.Discover.WithRuntimeGte,
		WithRuntimeLte:   cfg.Discover.WithRuntimeLte,
		OriginalLanguage: cfg.Discover.OriginalLanguage,
	}

	fetchLimit := collectionutil.SourceFetchLimit(cfg.Limit)
	results, err := s.TMDBDiscovers.Discover(ctx, mediaType, params, fetchLimit)
	if err != nil {
		return nil, fmt.Errorf("fetching TMDB discover: %w", err)
	}

	slog.InfoContext(ctx, "TMDB discover sync: fetched results", "component", "catalog",
		"collection_id", collection.ID,
		"media_type", mediaType,
		"sort_by", params.SortBy,
		"count", len(results),
	)

	return s.completeTMDBEntrySync(ctx, collection, s.TMDBDiscovers, results, cfg.Limit, startedAt, opts, "discover")
}

// syncTMDBListCollection populates a collection from a public, user-authored
// TMDB list. The list comes from cfg.URL (a themoviedb.org list page URL),
// falling back to the collection's source_url. Lists mix movies and shows and
// are synced in list order.
func (s *LibraryCollectionService) syncTMDBListCollection(ctx context.Context, collection *models.LibraryCollection, cfg libraryCollectionSourceConfig, opts SyncCollectionOptions) (*models.LibraryCollectionSyncRun, error) {
	startedAt := syncTimestamp()

	listURL := strings.TrimSpace(cfg.URL)
	if listURL == "" {
		listURL = strings.TrimSpace(collection.SourceURL)
	}
	listID, err := collectionutil.ParseTMDBListURL(listURL)
	if err != nil {
		return s.recordFailedCollectionSync(ctx, collection.ID, startedAt, "TMDB list sync: expected a URL like https://www.themoviedb.org/list/{id}")
	}
	if s.TMDBLists == nil {
		return nil, fmt.Errorf("TMDB list sync requires configured TMDB access")
	}

	results, err := s.TMDBLists.GetList(ctx, listID, collectionutil.SourceFetchLimit(cfg.Limit))
	if err != nil {
		return nil, fmt.Errorf("fetching TMDB list %d: %w", listID, err)
	}

	slog.InfoContext(ctx, "TMDB list sync: fetched results", "component", "catalog",
		"collection_id", collection.ID,
		"tmdb_list_id", listID,
		"count", len(results),
	)

	return s.completeTMDBEntrySync(ctx, collection, s.TMDBLists, results, cfg.Limit, startedAt, opts, "list")
}

// completeTMDBEntrySync matches the entries fetcher returned against the
// collection's libraries in source order and records the sync. fetcher fills
// in external IDs for entries their TMDB ID leaves unmatched; see
// MatchTMDBEntries. Shared by every TMDB source mode; source names the mode in
// logs.
func (s *LibraryCollectionService) completeTMDBEntrySync(ctx context.Context, collection *models.LibraryCollection, fetcher any, results []TMDBCollectionEntry, limit *int, startedAt time.Time, opts SyncCollectionOptions, source string) (*models.LibraryCollectionSyncRun, error) {
	contentIDs, err := s.matchTMDBEntriesInLibraries(ctx, collection.LibraryIDs, fetcher, results)
	if err != nil {
		return nil, err
	}

	matchedItems := make([]LibraryCollectionItemInput, 0, len(results))
	seenContentIDs := make(map[string]int, len(results))
	warnings := make([]string, 0)
	unmatchedCount := 0
	duplicateCount := 0
	scannedEntries := 0
	limitReached := false

	for i, entry := range results {
		scannedEntries = i + 1
		contentID := contentIDs[i]
		if contentID == "" {
			slog.DebugContext(ctx, "TMDB sync: no match", "component", "catalog",
				"source", source,
				"rank", i+1,
				"title", entry.Title,
				"type", entry.MediaType,
				"tmdb_id", entry.ID,
				"imdb_id", entry.IMDbID,
				"tvdb_id", entry.TVDBID,
			)
			unmatchedCount++
			continue
		}
		if firstRank, exists := seenContentIDs[contentID]; exists {
			slog.DebugContext(ctx, "TMDB sync: duplicate match skipped", "component", "catalog",
				"source", source,
				"rank", i+1,
				"title", entry.Title,
				"type", entry.MediaType,
				"tmdb_id", entry.ID,
				"content_id", contentID,
				"first_rank", firstRank,
			)
			duplicateCount++
			warnings = append(warnings, fmt.Sprintf("Duplicate TMDB entry for %s matched existing item %s", entry.Title, contentID))
			continue
		}
		seenContentIDs[contentID] = i + 1

		slog.DebugContext(ctx, "TMDB sync: matched", "component", "catalog",
			"source", source,
			"rank", i+1,
			"title", entry.Title,
			"type", entry.MediaType,
			"tmdb_id", entry.ID,
			"content_id", contentID,
		)
		matchedItems = append(matchedItems, LibraryCollectionItemInput{
			MediaItemID: contentID,
			Position:    len(matchedItems),
			SourceRank:  i + 1,
		})
		if collectionutil.ItemLimitReached(len(matchedItems), limit) {
			limitReached = true
			break
		}
	}

	slog.InfoContext(ctx, "TMDB sync: complete", "component", "catalog",
		"collection_id", collection.ID,
		"source", source,
		"matched", len(matchedItems),
		"unmatched", unmatchedCount,
		"duplicates", duplicateCount,
		"scanned", scannedEntries,
		"total", len(results),
	)

	return s.recordTMDBEntrySync(ctx, collection.ID, tmdbEntrySyncTally{
		matched:      matchedItems,
		warnings:     warnings,
		unmatched:    unmatchedCount,
		duplicates:   duplicateCount,
		scanned:      scannedEntries,
		limitReached: limitReached,
	}, len(results), startedAt, opts)
}

// tmdbEntrySyncTally is what a TMDB sync found walking its entries.
type tmdbEntrySyncTally struct {
	matched      []LibraryCollectionItemInput
	warnings     []string
	unmatched    int
	duplicates   int
	scanned      int
	limitReached bool
}

// recordTMDBEntrySync stores a TMDB sync's members and its run record out of
// total fetched entries.
func (s *LibraryCollectionService) recordTMDBEntrySync(ctx context.Context, collectionID string, tally tmdbEntrySyncTally, total int, startedAt time.Time, opts SyncCollectionOptions) (*models.LibraryCollectionSyncRun, error) {
	if err := s.collections.ReplaceItems(ctx, collectionID, tally.matched); err != nil {
		return nil, err
	}

	status := "success"
	if len(tally.warnings) > 0 {
		status = "warning"
	}
	message := fmt.Sprintf("Matched %d of %d entries", len(tally.matched), total)
	if tally.limitReached {
		message = fmt.Sprintf("%s (item limit reached after %d scanned)", message, tally.scanned)
	}
	if tally.duplicates > 0 {
		message = fmt.Sprintf("%s (%d duplicates skipped)", message, tally.duplicates)
	}
	warningsJSON, _ := json.Marshal(tally.warnings)

	completedAt := syncTimestamp()
	run, err := s.collections.RecordSyncRun(ctx, RecordLibraryCollectionSyncRunInput{
		CollectionID:   collectionID,
		Status:         status,
		Message:        message,
		ItemsAdded:     len(tally.matched),
		ItemsRemoved:   0,
		ItemsMatched:   len(tally.matched),
		ItemsUnmatched: tally.unmatched,
		Warnings:       warningsJSON,
		StartedAt:      startedAt,
		CompletedAt:    completedAt,
	})
	if err != nil {
		return nil, err
	}

	if !opts.SkipCollage {
		s.MaybeGenerateCollage(ctx, collectionID)
	}

	return run, nil
}

func (s *LibraryCollectionService) recordFailedCollectionSync(ctx context.Context, collectionID string, startedAt time.Time, message string) (*models.LibraryCollectionSyncRun, error) {
	return s.recordCollectionSyncOutcome(ctx, collectionID, "failed", startedAt, message)
}

// recordCollectionSyncOutcome records a sync run that matched nothing and left
// the members as they were, with message as its one warning.
func (s *LibraryCollectionService) recordCollectionSyncOutcome(ctx context.Context, collectionID, status string, startedAt time.Time, message string) (*models.LibraryCollectionSyncRun, error) {
	warningsJSON, err := json.Marshal([]string{message})
	if err != nil {
		return nil, fmt.Errorf("marshaling sync warnings: %w", err)
	}
	return s.collections.RecordSyncRun(ctx, RecordLibraryCollectionSyncRunInput{
		CollectionID: collectionID,
		Status:       status,
		Message:      message,
		Warnings:     warningsJSON,
		StartedAt:    startedAt,
		CompletedAt:  syncTimestamp(),
	})
}

// matchTMDBEntriesInLibraries returns, for each entry in order, the
// content_id of the title it names in one of libraryIDs, or "" when it names
// none there.
func (s *LibraryCollectionService) matchTMDBEntriesInLibraries(ctx context.Context, libraryIDs []int, fetcher any, entries []TMDBCollectionEntry) ([]string, error) {
	contentIDs, err := MatchTMDBEntries(ctx, s.items, fetcher, entries)
	if err != nil {
		return nil, err
	}
	matched := make([]string, 0, len(contentIDs))
	for _, id := range contentIDs {
		if id != "" {
			matched = append(matched, id)
		}
	}
	inLibraries, err := s.libraryItems.GetItemsInFolders(ctx, matched, libraryIDs)
	if err != nil {
		return nil, err
	}
	for i, id := range contentIDs {
		if !inLibraries[id] {
			contentIDs[i] = ""
		}
	}
	return contentIDs, nil
}

// errMDBListEmptyFeedNeedsKey is the sync's answer when MDBList's public feed
// lists nothing and the server has no key to ask the API. The empty feed says
// nothing about the list, so the sync ends in this warning and keeps the
// members a key synced before. Stored runs carry this text and
// SyncMessageReason matches it exactly: rewording it drops the reason from
// every run already stored.
var errMDBListEmptyFeedNeedsKey = errors.New("MDBList's public feed lists nothing for this list. A list of episodes or seasons syncs only with an MDBList API key; add one in Settings › Providers")

// mdblistPrivateListKeyHint ends the message of a private list's sync on a
// server without an MDBList key. SyncMessageReason matches stored messages by
// this suffix: rewording it drops the reason from every run already stored.
const mdblistPrivateListKeyHint = ". To sync a private list, add an MDBList API key from the account that owns it in Settings › Providers"

// SyncReasonMDBListAPIKeyRequired is the reason of a sync that read nothing
// because the list syncs only with an MDBList API key the server lacks.
const SyncReasonMDBListAPIKeyRequired = "mdblist_api_key_required" //nolint:gosec // A reason code that names a key, not a credential.

// SyncMessageReason returns the reason code a stored sync message carries,
// for clients that show it in their own words, or "" when it carries none.
func SyncMessageReason(message string) string {
	if message == errMDBListEmptyFeedNeedsKey.Error() || strings.HasSuffix(message, mdblistPrivateListKeyHint) {
		return SyncReasonMDBListAPIKeyRequired
	}
	return ""
}

// ErrMDBListLinkInvalid is MDBListLinkNeedsKey's answer for a link that is
// not an MDBList list page.
var ErrMDBListLinkInvalid = errors.New("not an MDBList list link")

// MDBListLinkNeedsKey reports whether a server collection following listURL
// would sync only with an MDBList API key the server lacks: MDBList's public
// feed refuses the list, as it does a private one, or lists nothing, as it
// does a list of episodes or seasons. It reads one feed entry, and nothing
// when the server has a key.
func (s *LibraryCollectionService) MDBListLinkNeedsKey(ctx context.Context, listURL string) (bool, error) {
	if _, err := collectionutil.CanonicalMDBListURL(listURL); err != nil {
		return false, fmt.Errorf("%w: %w", ErrMDBListLinkInvalid, err)
	}
	if s.MDBList != nil && s.MDBList.Configured() {
		return false, nil
	}
	entries, err := collectionutil.FetchMDBListJSON[collectionutil.MDBListEntry](ctx, s.httpClient, listURL, 1)
	if feedErr, ok := errors.AsType[*collectionutil.MDBListFeedError](err); ok && feedErr != nil {
		return true, nil //nolint:nilerr // A refused feed is the answer: the list is private.
	}
	if err != nil {
		return false, err
	}
	return len(entries) == 0, nil
}

// readMDBListWithServerKey reads a list the public feed refused or answered
// empty through the MDBList API with the server's key, so an admin's private
// list, or a list of episodes or seasons, can sync.
// Its errors are the messages the sync stores, which say what to change.
func (s *LibraryCollectionService) readMDBListWithServerKey(ctx context.Context, ref collectionutil.MDBListRef, maxEntries int, feedErr *collectionutil.MDBListFeedError) ([]collectionutil.MDBListEntry, error) {
	noKey := func() error {
		if feedErr == nil {
			// The feed answered empty, as it does for a list of episodes
			// or seasons, which only the API returns.
			return errMDBListEmptyFeedNeedsKey
		}
		return fmt.Errorf("%w"+mdblistPrivateListKeyHint, feedErr)
	}
	if s.MDBList == nil || !s.MDBList.Configured() {
		return nil, noKey()
	}
	entries, err := s.MDBList.ListItems(ctx, ref, maxEntries)
	if err == nil {
		return entries, nil
	}
	// The key can be cleared between the check above and the read.
	if errors.Is(err, mdblist.ErrNotConfigured) {
		return nil, noKey()
	}
	var readErr *collectionutil.MDBListReadError
	if !errors.As(err, &readErr) {
		return nil, err
	}
	switch readErr.Kind {
	case collectionutil.MDBListKeyRejected:
		return nil, errors.New("MDBList rejected the server's MDBList API key. Check it in Settings › Providers")
	case collectionutil.MDBListRateLimited:
		return nil, errors.New("the server's MDBList API key has used up its daily MDBList limit. The next sync tries again")
	default:
		return nil, fmt.Errorf("%w. The server's MDBList API key can't read this list; if it is private, use a key from the account that owns it in Settings › Providers", readErr)
	}
}

// mdblistMember is the catalog episode or season an MDBList entry names.
type mdblistMember struct {
	id   string
	kind string
}

// matchMDBListEpisodesAndSeasons maps the index of each episode or season
// entry that names one in the catalog to it. MDBList names them by their own
// TMDB ID, which finds them however the library numbers the series, and by
// their show's TMDB ID and TMDB's numbers, which are the provider numbers of
// a series matched with TMDB; a season's number is its own.
func (s *LibraryCollectionService) matchMDBListEpisodesAndSeasons(ctx context.Context, entries []collectionutil.MDBListEntry) (map[int]mdblistMember, error) {
	var shows ExternalIDBatch
	for _, entry := range entries {
		switch {
		case entry.Episode != nil:
			shows.TMDBIDs = append(shows.TMDBIDs, strconv.Itoa(entry.Episode.ShowTMDBID))
		case entry.Season != nil:
			shows.TMDBIDs = append(shows.TMDBIDs, strconv.Itoa(entry.Season.ShowTMDBID))
		}
	}
	if len(shows.TMDBIDs) == 0 || s.episodes == nil || s.seasons == nil {
		return nil, nil
	}
	seriesLookup, err := s.items.GetByExternalIDs(ctx, shows, "series")
	if err != nil {
		return nil, err
	}
	episodeRefs := make(map[int]EpisodeProviderNumber)
	seasonRefs := make(map[int]SeasonNumber)
	var episodeList []EpisodeProviderNumber
	var seasonList []SeasonNumber
	for index, entry := range entries {
		switch {
		case entry.Episode != nil:
			seriesID := seriesLookup.ByTMDB[strconv.Itoa(entry.Episode.ShowTMDBID)]
			if seriesID == "" {
				continue
			}
			ref := EpisodeProviderNumber{SeriesID: seriesID, Season: entry.Episode.Season, Episode: entry.Episode.Episode, TMDBID: positiveIDString(entry.Episode.TMDBID)}
			episodeRefs[index] = ref
			episodeList = append(episodeList, ref)
		case entry.Season != nil:
			seriesID := seriesLookup.ByTMDB[strconv.Itoa(entry.Season.ShowTMDBID)]
			if seriesID == "" {
				continue
			}
			ref := SeasonNumber{SeriesID: seriesID, Season: entry.Season.Season, TMDBID: positiveIDString(entry.Season.TMDBID)}
			seasonRefs[index] = ref
			seasonList = append(seasonList, ref)
		}
	}
	episodes, err := s.episodes.ListByProviderNumbers(ctx, episodeList)
	if err != nil {
		return nil, err
	}
	seasons, err := s.seasons.ListIDsByNumbers(ctx, seasonList)
	if err != nil {
		return nil, err
	}
	members := make(map[int]mdblistMember, len(episodes)+len(seasons))
	for index, ref := range episodeRefs {
		if id := episodes[ref]; id != "" {
			members[index] = mdblistMember{id: id, kind: CollectionMemberEpisode}
		}
	}
	for index, ref := range seasonRefs {
		if id := seasons[ref]; id != "" {
			members[index] = mdblistMember{id: id, kind: CollectionMemberSeason}
		}
	}
	return members, nil
}

// pickCandidatesByPriority returns all matching content_ids in priority order
// (highest first), deduped. The caller resolves library membership against
// this list and picks the first hit — matching the legacy resolveMDBListEntry
// fallback semantic where any library-resident candidate wins regardless of
// which external ID resolved it.
//
// Priority order: for series TVDB > TMDB > IMDb, for movies TMDB > IMDb.
func pickCandidatesByPriority(lookup *ExternalIDLookup, entry collectionutil.MDBListEntry, itemType string) []string {
	if lookup == nil {
		return nil
	}
	var candidates []string
	seen := make(map[string]bool, 3)
	add := func(id string) {
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		candidates = append(candidates, id)
	}
	if itemType == "series" && entry.TVDBID != nil && *entry.TVDBID > 0 {
		add(lookup.ByTVDB[fmt.Sprintf("%d", *entry.TVDBID)])
	}
	if entry.ID > 0 {
		add(lookup.ByTMDB[fmt.Sprintf("%d", entry.ID)])
	}
	if entry.IMDbID != "" {
		add(lookup.ByIMDb[entry.IMDbID])
	}
	return candidates
}

func slugifyCollectionTitle(title string) string {
	title = strings.ToLower(strings.TrimSpace(title))
	title = strings.ReplaceAll(title, "'", "")
	var builder strings.Builder
	lastHyphen := false
	for _, r := range title {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			builder.WriteRune(r)
			lastHyphen = false
			continue
		}
		if !lastHyphen {
			builder.WriteByte('-')
			lastHyphen = true
		}
	}
	return strings.Trim(builder.String(), "-")
}

// MaybeGenerateCollage builds the collage an unrestricted viewer sees after a
// sync, unless the collection has an uploaded or template poster, so the
// common case is ready before anyone asks. For a smart collection, saved
// rather than synced, it queues the build in the background. Restricted
// viewers' collages are built when first read (CollectionPosters). Errors are
// logged but never propagated so that sync operations are not blocked by
// collage failures.
func (s *LibraryCollectionService) MaybeGenerateCollage(ctx context.Context, collectionID string) {
	if s.CollageGen == nil {
		return
	}

	collection, err := s.collections.GetByID(ctx, collectionID)
	if err != nil {
		slog.WarnContext(ctx, "collage: failed to load collection", "component", "catalog", "collection_id", collectionID, "error", err)
		return
	}
	if _, assigned := AssignedCollectionPoster(collection); assigned {
		return
	}

	if collectionUsesLiveQuery(collection) {
		// Through the build queue, so a read of the saved collection that
		// asked for the same refresh shares this one.
		s.smartCollageSet().refreshLater(s.smartCollection(collection, AccessFilter{}), serverSmartCollageAccessKey(AccessFilter{}))
		return
	}

	if err := s.PrepareCollectionCollage(ctx, collectionID, AccessFilter{}); err != nil {
		if errors.Is(err, collage.ErrNotEnoughImages) {
			slog.DebugContext(ctx, "collage: not enough images", "component", "catalog", "collection_id", collectionID)
		} else {
			slog.WarnContext(ctx, "collage: poster generation failed", "component", "catalog", "collection_id", collectionID, "error", err)
		}
	}
}

func syncTimestamp() time.Time {
	return time.Now().UTC().Truncate(time.Microsecond)
}

// positiveIDString is id in decimal, or "" for none.
func positiveIDString(id int) string {
	if id <= 0 {
		return ""
	}
	return strconv.Itoa(id)
}

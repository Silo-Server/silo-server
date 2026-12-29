package jellycompat

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/ctxerr"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// AccessFilterResolver resolves catalog access constraints for a compat user.
type AccessFilterResolver func(ctx context.Context, userID int, profileID string) catalog.AccessFilter

// LibraryArtworkResolver resolves the artwork-store key of a library poster or
// a collection image to its link. The value carries the key it read, that the
// key was asked for by name (Exact), and the issuer's link expiry, so the image
// route can serve the bytes or bound a redirect. An empty URL means the key
// has no link.
type LibraryArtworkResolver interface {
	ResolveLibraryArtwork(ctx context.Context, key string) catalog.ResolvedImageURL
}

type artworkResolverAdapter struct{ resolver artworkurl.Resolver }

// NewLibraryArtworkResolver adapts the artwork resolver to a
// LibraryArtworkResolver. It returns nil for a nil resolver.
//
//nolint:iface // a nil resolver must give a nil interface, which a concrete return type cannot
func NewLibraryArtworkResolver(resolver artworkurl.Resolver) LibraryArtworkResolver {
	if resolver == nil {
		return nil
	}
	return artworkResolverAdapter{resolver: resolver}
}

func (a artworkResolverAdapter) ResolveLibraryArtwork(ctx context.Context, key string) catalog.ResolvedImageURL {
	resolved := a.resolver.ResolveURLs(ctx, []string{key})[key]
	if resolved.URL == "" {
		return catalog.ResolvedImageURL{}
	}
	resolved.Key = key
	resolved.Exact = true
	return resolved
}

// browseSource is the subset of *catalog.BrowseRepository that
// directContentService relies on. Defined as an interface so tests can
// substitute a stub without standing up a Postgres pool.
type browseSource interface {
	BrowsePage(ctx context.Context, filters catalog.BrowseFilters, includeTotal bool) (*catalog.BrowseResult, error)
	BrowseRecentlyAddedAcrossLibraries(ctx context.Context, base catalog.BrowseFilters, libraryIDs []int) (*catalog.BrowseResult, error)
	ListGenres(ctx context.Context, filters catalog.BrowseFilters) ([]string, error)
}

const (
	compatBrowseChunkLimit = 100
	compatBrowseMaxLimit   = 1000
	// compatBrowseNoLimit is BrowseItems' limit for every matching item.
	compatBrowseNoLimit = "none"
	// compatDefaultBrowseLimit is the page size of the lists that keep one when
	// a client omits Limit.
	// Shared by BrowseItems and the /Items/Latest section fast path so the two
	// paths always agree on the default page size.
	compatDefaultBrowseLimit = 24
)

// compatVideoTypes is the media_items type scope the Jellyfin compat surface
// exposes when a request carries no explicit type filter. Silo serves
// audiobooks and podcasts through the audiobookshelf-compat API instead, so
// those rows must never leak into jellycompat responses.
const compatVideoTypes = "movie,series,episode"

// compatVideoTypeList is compatVideoTypes as a slice for APIs that take
// []string (e.g. ItemRepository.Search).
var compatVideoTypeList = strings.Split(compatVideoTypes, ",")

// compatExcludedMediaTypes lists the media_items.type values the Jellyfin
// compat surface never exposes. Injected into every catalog.AccessFilter the
// compat layer resolves (see withCompatAccessExclusions) so access-filtered
// queries — search, favorites, recommendations, detail, batch hydration —
// inherit the exclusion without per-call-site guards.
var compatExcludedMediaTypes = []string{"audiobook", "podcast"}

func isCompatExcludedMediaType(mediaType string) bool {
	for _, excluded := range compatExcludedMediaTypes {
		if strings.EqualFold(strings.TrimSpace(mediaType), excluded) {
			return true
		}
	}
	return false
}

// isCompatHiddenLibraryType reports whether a media folder type marks a
// library the Jellyfin compat surface hides. Audiobook ('audiobooks'
// canonical, 'audiobook' legacy — mirrors internal/audiobooks/media_store.go)
// and podcast libraries are served by the ABS-compat API instead.
func isCompatHiddenLibraryType(folderType string) bool {
	switch strings.ToLower(strings.TrimSpace(folderType)) {
	case "audiobooks", "audiobook", "podcasts", "podcast":
		return true
	}
	return false
}

// withCompatAccessExclusions merges the compat surface's media-type
// exclusions into a resolved access filter, preserving any exclusions the
// base resolver already supplied. Centralizing the exclusion here lets
// catalog query builders enforce it everywhere an AccessFilter flows.
func withCompatAccessExclusions(filter catalog.AccessFilter) catalog.AccessFilter {
	merged := make([]string, 0, len(filter.ExcludedMediaTypes)+len(compatExcludedMediaTypes))
	merged = append(merged, filter.ExcludedMediaTypes...)
	for _, excluded := range compatExcludedMediaTypes {
		present := false
		for _, existing := range merged {
			if strings.EqualFold(existing, excluded) {
				present = true
				break
			}
		}
		if !present {
			merged = append(merged, excluded)
		}
	}
	filter.ExcludedMediaTypes = merged
	return filter
}

// compatAccessFilterResolver wraps an AccessFilterResolver so every filter it
// returns carries the compat media-type exclusions. A nil base resolver still
// yields exclusion-only filters.
func compatAccessFilterResolver(base AccessFilterResolver) AccessFilterResolver {
	return func(ctx context.Context, userID int, profileID string) catalog.AccessFilter {
		if base == nil {
			return withCompatAccessExclusions(catalog.AccessFilter{})
		}
		return withCompatAccessExclusions(base(ctx, userID, profileID))
	}
}

// compatNoMatchType is a sentinel media type that matches no media_items row.
// Used when a caller's explicit type filter reduces to nothing exposable so
// the query returns empty instead of silently broadening to all video types.
const compatNoMatchType = "__compat_none__"

// compatAllowedTypeSet is the closed set of catalog types an explicit compat
// type filter may pass through ("season" matches no media_items row but is
// kept so season-typed filters keep their empty-result semantics).
var compatAllowedTypeSet = map[string]struct{}{
	"movie":   {},
	"series":  {},
	"episode": {},
	"season":  {},
}

// compatScopedSearchTypes clamps an item-type filter to the types the compat
// surface exposes: empty defaults to all video types, explicit filters keep
// only allowlisted entries, and a filter that reduces to nothing returns the
// no-match sentinel.
func compatScopedSearchTypes(itemTypes []string) []string {
	if len(itemTypes) == 0 {
		return compatVideoTypeList
	}
	kept := make([]string, 0, len(itemTypes))
	for _, t := range itemTypes {
		t = strings.ToLower(strings.TrimSpace(t))
		if _, ok := compatAllowedTypeSet[t]; !ok {
			continue
		}
		kept = append(kept, t)
	}
	if len(kept) == 0 {
		return []string{compatNoMatchType}
	}
	return kept
}

// compatScopedTypes is compatScopedSearchTypes for comma-separated filters.
func compatScopedTypes(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return compatVideoTypes
	}
	return strings.Join(compatScopedSearchTypes(strings.Split(raw, ",")), ",")
}

// itemAccessSource is the subset of *catalog.ItemRepository that
// directContentService season/episode handlers rely on. Defined as an
// interface so tests can substitute a stub without standing up a Postgres
// pool.
type itemAccessSource interface {
	EnsureAccessible(ctx context.Context, contentID string, filter catalog.AccessFilter) error
	Search(ctx context.Context, query string, itemTypes []string, limit, offset int, filter catalog.AccessFilter) ([]*models.MediaItem, int, error)
	GetByIDs(ctx context.Context, contentIDs []string) ([]*models.MediaItem, error)
}

// folderListSource is the subset of *catalog.FolderRepository that
// directContentService relies on. Defined as an interface so tests can
// substitute a stub without standing up a Postgres pool.
type folderListSource interface {
	ListEnabledWithoutPaths(ctx context.Context, ids []int) ([]*models.MediaFolder, error)
}

// seasonListSource is the subset of *catalog.SeasonRepository that
// directContentService relies on.
type seasonListSource interface {
	ListBySeries(ctx context.Context, seriesID string) ([]*models.Season, error)
	GetBySeriesAndNumber(ctx context.Context, seriesID string, seasonNum int) (*models.Season, error)
	GetByID(ctx context.Context, contentID string) (*models.Season, error)
}

// episodeListSource is the subset of *catalog.EpisodeRepository that
// directContentService relies on. ListBySeriesGroupedBySeason replaces the
// previous N+1 per-season ListBySeason loop in ListSeasons (audit
// 2026-05-01 §2.2).
type episodeListSource interface {
	ListBySeason(ctx context.Context, seriesID string, seasonNum int) ([]*models.Episode, error)
	ListBySeriesGroupedBySeason(ctx context.Context, seriesID string) (map[int][]*models.Episode, error)
	ListBySeriesIDs(ctx context.Context, seriesIDs []string) (map[string][]*models.Episode, error)
	GetByIDs(ctx context.Context, contentIDs []string) ([]*models.Episode, error)
}

// directContentService implements ContentService by calling catalog repos directly.
type directContentService struct {
	catalogUserState bool
	browseRepo       browseSource
	itemRepo         itemAccessSource
	searchProvider   catalog.CatalogSearchProvider
	seasonRepo       seasonListSource
	episodeRepo      episodeListSource
	detailSvc        *catalog.DetailService
	folderRepo       folderListSource
	storeProvider    userstore.UserStoreProvider
	accessFilter     AccessFilterResolver
	libraryArtwork   LibraryArtworkResolver
	// files places a list entry's position on a multipart item.
	files catalog.FileVersionFetcher
}

func newDirectContentService(
	browseRepo *catalog.BrowseRepository,
	itemRepo *catalog.ItemRepository,
	seasonRepo *catalog.SeasonRepository,
	episodeRepo *catalog.EpisodeRepository,
	detailSvc *catalog.DetailService,
	folderRepo folderListSource,
	storeProvider userstore.UserStoreProvider,
	accessFilter AccessFilterResolver,
	searchProvider catalog.CatalogSearchProvider,
) *directContentService {
	return &directContentService{
		browseRepo:     browseRepo,
		itemRepo:       itemRepo,
		searchProvider: searchProvider,
		seasonRepo:     seasonRepo,
		episodeRepo:    episodeRepo,
		detailSvc:      detailSvc,
		folderRepo:     folderRepo,
		storeProvider:  storeProvider,
		accessFilter:   accessFilter,
	}
}

func (s *directContentService) resolveFilter(ctx context.Context, session *Session) catalog.AccessFilter {
	if s.accessFilter != nil {
		return withCompatAccessExclusions(s.accessFilter(ctx, session.StreamAppUserID, session.ProfileID))
	}
	return withCompatAccessExclusions(catalog.AccessFilter{})
}

func applyCompatPresentationLibrary(filter catalog.AccessFilter, libraryID *int) catalog.AccessFilter {
	if libraryID != nil && *libraryID > 0 {
		filter.PresentationLibraryID = libraryID
	}
	return filter
}

// clampMaxContentRating combines the profile's ceiling with the MaxOfficialRating
// a Jellyfin client asked for, keeping whichever admits less. A client value
// that sets no usable age is ignored rather than allowed to hide the whole
// library.
func clampMaxContentRating(existing, requested string) string {
	// The client's value is vetted FIRST, before the profile's ceiling is even
	// looked at: an absent, blank or unrecognized MaxOfficialRating is dropped
	// here, so it can never reach StricterCeiling and become a
	// deny-everything ceiling the profile never had.
	if _, ok := access.AgeForCeiling(requested); !ok {
		return existing
	}
	if !access.HasCeiling(existing) {
		return requested
	}
	return access.StricterCeiling(existing, requested)
}

// clampMaturityLimits returns the viewer's maturity limits with the content
// rating ceiling clamped to a Jellyfin client's MaxOfficialRating (see
// clampMaxContentRating). Every other limit passes through unchanged, so a
// client can tighten the ceiling but never drop the advisory-age limit. A
// client that tightens the ceiling asked for less than the profile may see,
// so the profile's allowed titles stop passing it too.
func clampMaturityLimits(limits access.MaturityLimits, requested string) access.MaturityLimits {
	clamped := clampMaxContentRating(limits.MaxContentRating, requested)
	if clamped != limits.MaxContentRating {
		limits.AllowedTitleIDs = nil
	}
	limits.MaxContentRating = clamped
	return limits
}

func (s *directContentService) ListUserLibraries(ctx context.Context, session *Session) ([]upstreamUserLibrary, error) {
	filter := s.resolveFilter(ctx, session)

	folders, err := s.accessibleFolders(ctx, filter)
	if err != nil {
		return nil, fmt.Errorf("list libraries: %w", err)
	}

	disabled := make(map[int]struct{}, len(filter.DisabledLibraryIDs))
	for _, id := range filter.DisabledLibraryIDs {
		disabled[id] = struct{}{}
	}

	libraries := make([]upstreamUserLibrary, 0, len(folders))
	for _, f := range folders {
		if _, ok := disabled[f.ID]; ok {
			continue
		}
		// Audiobook and podcast libraries are served by the ABS-compat API,
		// never here.
		if isCompatHiddenLibraryType(f.Type) {
			continue
		}
		lib := upstreamUserLibrary{
			ID:                 f.ID,
			Name:               f.Name,
			Type:               f.Type,
			PosterPath:         f.PosterPath,
			RealtimeMonitoring: f.RealtimeMonitoring,
		}
		if f.PosterPath != "" && s.libraryArtwork != nil {
			lib.PosterURL = s.libraryArtwork.ResolveLibraryArtwork(ctx, f.PosterPath).URL
		}
		libraries = append(libraries, lib)
	}
	return libraries, nil
}

// accessibleFolders resolves the media folders the viewer may browse, honoring
// the allowlist semantics shared by the library and browse endpoints. A nil
// AllowedLibraryIDs means unrestricted (all enabled libraries); a non-nil but
// empty allowlist grants access to no libraries at all.
func (s *directContentService) accessibleFolders(ctx context.Context, filter catalog.AccessFilter) ([]*models.MediaFolder, error) {
	libraryIDs, none := filter.LibraryScope(nil)
	if none {
		return nil, nil
	}
	return s.folderRepo.ListEnabledWithoutPaths(ctx, libraryIDs)
}

// accessibleLibraryIDs resolves the library IDs the viewer may browse, applying
// the same allowlist/disabled-list semantics as ListUserLibraries. It is used to
// fan a no-parentId recently_added browse into one fast single-library query per
// library.
func (s *directContentService) accessibleLibraryIDs(ctx context.Context, filter catalog.AccessFilter) ([]int, error) {
	folders, err := s.accessibleFolders(ctx, filter)
	if err != nil {
		return nil, err
	}
	disabled := make(map[int]struct{}, len(filter.DisabledLibraryIDs))
	for _, id := range filter.DisabledLibraryIDs {
		disabled[id] = struct{}{}
	}
	ids := make([]int, 0, len(folders))
	for _, f := range folders {
		if _, ok := disabled[f.ID]; ok {
			continue
		}
		// Audiobook and podcast libraries are served by the ABS-compat API and
		// are never exposed on the Jellyfin surface. ListUserLibraries skips
		// them; skip them here too so the recently_added fan-out can't pull
		// compat-hidden libraries into /Items/Latest and so we don't waste a
		// per-library query on folders that yield no Jellyfin-visible rows.
		if isCompatHiddenLibraryType(f.Type) {
			continue
		}
		ids = append(ids, f.ID)
	}
	return ids, nil
}

func (s *directContentService) BrowseItems(ctx context.Context, session *Session, params url.Values) (*upstreamBrowseResponse, error) {
	filter := s.resolveFilter(ctx, session)
	isPlayedFilter := params.Get("is_played") // "", "true", or "false"
	var played *bool
	if isPlayedFilter != "" && parseBool(params.Get("compose_state"), false) {
		played = new(parseBool(isPlayedFilter, false))
		isPlayedFilter = ""
	}
	contentIDs := parseContentIDParam(params.Get("content_ids"))
	includeTotal := parseBool(params.Get("include_total"), true)

	maxLimit := compatBrowseMaxLimit
	requestedLimit := catalog.ParseIntParam(params.Get("limit"))
	if params.Get("limit") == compatBrowseNoLimit {
		requestedLimit, maxLimit = math.MaxInt32, math.MaxInt32
	}
	if requestedLimit <= 0 {
		requestedLimit = compatDefaultBrowseLimit
	}
	requestedLimit = min(requestedLimit, maxLimit)
	requestedOffset := max(catalog.ParseIntParam(params.Get("offset")), 0)

	fetchLimit := requestedLimit
	if isPlayedFilter != "" {
		// Played status is a profile overlay, so browse over-fetches bounded
		// chunks and filters them locally instead of asking catalog for every
		// row in a large library.
		fetchLimit = min(max(requestedLimit*3, compatBrowseChunkLimit), compatBrowseMaxLimit)
	}

	filters := catalog.BrowseFilters{
		Type:                    compatScopedTypes(params.Get("type")),
		UserID:                  session.StreamAppUserID,
		ProfileID:               session.ProfileID,
		IsPlayed:                played,
		IsFavorite:              parseBool(params.Get("is_favorite"), false),
		IsResumable:             parseBool(params.Get("is_resumable"), false),
		Genre:                   params.Get("genre"),
		Genres:                  splitNonemptyGenres(params.Get("genres")),
		Years:                   parseBrowseYears(params.Get("years")),
		SearchTerm:              params.Get("search_term"),
		NamePrefix:              params.Get("name_prefix"),
		ContentIDs:              contentIDs,
		NameLessThan:            params.Get("name_less_than"),
		NameStartsWithOrGreater: params.Get("name_at_least"),
		ExcludeContentIDs:       parseContentIDParam(params.Get("exclude_content_ids")),
		Studios:                 splitNonemptyGenres(params.Get("studios")),
		OfficialRatings:         splitNonemptyGenres(params.Get("official_ratings")),
		MinCommunityRating:      parseFloatParam(params.Get("min_community_rating")),
		MinCriticRating:         parseFloatParam(params.Get("min_critic_rating")),
		MinPremiereDate:         params.Get("min_premiere_date"),
		MaxPremiereDate:         params.Get("max_premiere_date"),
		LibraryID:               catalog.ParseIntParam(params.Get("library_id")),
		LibraryIDs:              filter.AllowedLibraryIDs,
		DisabledLibraryIDs:      filter.DisabledLibraryIDs,
		MaturityLimits:          clampMaturityLimits(filter.MaturityLimits, params.Get("max_content_rating")),
		PersonID:                catalog.ParseInt64Param(params.Get("person_id")),
		Sort:                    params.Get("sort"),
		Order:                   params.Get("order"),
		Limit:                   fetchLimit,
		MaxLimit:                maxLimit,
		Offset:                  requestedOffset,
		RequireBackdrop:         parseBool(params.Get("require_backdrop"), false),
		AudioLanguages:          splitCommaValues([]string{params.Get("audio_languages")}),
		SubtitleLanguages:       splitCommaValues([]string{params.Get("subtitle_languages")}),
		MaxPlaybackQuality:      filter.MaxPlaybackQuality,
		KeepRuledOutMovies:      readsRecords(params),
	}
	if collectionID := params.Get("collection_id"); collectionID != "" {
		filters.RestrictToLibraryCollection(collectionID)
	}
	// Limit=0 wants only the total. Count directly unless played state is a
	// profile overlay applied after the catalog query.
	if parseBool(params.Get("count_only"), false) && isPlayedFilter == "" &&
		(s.catalogUserState || (!filters.IsFavorite && filters.IsPlayed == nil && !filters.IsResumable)) {
		if counter, ok := s.browseRepo.(interface {
			BrowseCount(context.Context, catalog.BrowseFilters) (int, error)
		}); ok {
			total, err := counter.BrowseCount(ctx, filters)
			if err != nil {
				return nil, fmt.Errorf("browse items: %w", err)
			}
			return &upstreamBrowseResponse{Total: total, Items: []upstreamListItem{}}, nil
		}
	}
	if !s.catalogUserState && (filters.IsFavorite || filters.IsPlayed != nil || filters.IsResumable || isPlayedFilter != "") {
		if isPlayedFilter != "" {
			filters.IsPlayed = new(parseBool(isPlayedFilter, false))
		}
		filters.Limit = requestedLimit
		result, err := s.browseConfiguredUserState(ctx, session, filters, includeTotal, func(page catalog.BrowseFilters) ([]upstreamListItem, bool, error) {
			result, err := s.browseRepo.BrowsePage(ctx, page, false)
			if err != nil {
				return nil, false, err
			}
			localized := result.Items
			if s.detailSvc != nil {
				if models, err := s.detailSvc.LocalizeItemModels(ctx, result.Items, filter); err == nil && models != nil {
					localized = models
				}
			}
			items := make([]upstreamListItem, 0, len(localized))
			for _, item := range localized {
				items = append(items, mediaItemToListItem(item))
			}
			return items, result.HasMore, nil
		})
		if err != nil {
			return nil, err
		}
		presignCompatListItems(ctx, s.detailSvc, result.Items)
		fillListItemDurations(ctx, s.detailSvc, result.Items)
		s.EnrichSeriesUserData(ctx, session, result.Items)
		return result, nil
	}

	// A no-parentId recently_added browse (the /Items/Latest hot path) would
	// otherwise run a multi-library MIN(first_seen_at) + GROUP BY scan over the
	// whole catalog. Fan it into one fast single-library index walk per library
	// and merge in memory instead. Only offset 0 is served this way; deeper
	// pages fall back to the multi-library query below.
	crossLibraryRecentlyAdded := filters.Sort == "recently_added" && filters.LibraryID == 0
	var crossLibraryIDs []int
	if crossLibraryRecentlyAdded {
		ids, err := s.accessibleLibraryIDs(ctx, filter)
		if err != nil {
			return nil, fmt.Errorf("browse items: %w", err)
		}
		// With 0 or 1 accessible libraries the single multi-library query is
		// already the fast path, so leave behavior unchanged.
		if len(ids) >= 2 {
			crossLibraryIDs = ids
		} else {
			crossLibraryRecentlyAdded = false
		}
	}

	var collected []upstreamListItem
	totalFromCatalog := 0
	totalKnown := false
	hasMore := false
	scannedRows := 0
	maxScannedRows := requestedLimit
	if isPlayedFilter != "" {
		maxScannedRows = max(requestedLimit*5, compatBrowseChunkLimit)
	}

	for len(collected) < requestedLimit && scannedRows < maxScannedRows {
		wantTotal := includeTotal && !totalKnown
		var result *catalog.BrowseResult
		var err error
		if crossLibraryRecentlyAdded && filters.Offset == 0 {
			// The merge helper returns a Total/HasMore consistent with offset 0,
			// so wantTotal is satisfied without the expensive cross-library count.
			//
			// The fast path cannot serve a global offset — a per-library top-N walk
			// can't satisfy a deep merged offset. When the isPlayed overlay drops
			// items, the offset-paging loop would advance filters.Offset on the next
			// iteration and fall through to BrowsePage's whole-catalog
			// MIN(first_seen_at) + GROUP BY (~0.8s+ on a large catalog). Instead,
			// pull the entire over-fetch budget in this single merged index walk so
			// the loop fills from one fast call.
			//
			// Caveat: BrowseRecentlyAddedAcrossLibraries clamps its limit to
			// MaxLimit (compatBrowseMaxLimit=1000), so this fully avoids the
			// BrowsePage fall-through only while maxScannedRows <= 1000 — i.e. for
			// requestedLimit <= 200, which covers the /Items/Latest hot path
			// (limit ~24-50). For very large requestedLimit (201-1000) the clamp
			// can still leave a 2nd chunk that pages into BrowsePage; that case is
			// rare for recently-added rails and remains correct, just not optimized.
			fastFilters := filters
			if isPlayedFilter != "" && fastFilters.Limit < maxScannedRows {
				fastFilters.Limit = maxScannedRows
			}
			result, err = s.browseRepo.BrowseRecentlyAddedAcrossLibraries(ctx, fastFilters, crossLibraryIDs)
		} else {
			result, err = s.browseRepo.BrowsePage(ctx, filters, wantTotal)
		}
		if err != nil {
			return nil, fmt.Errorf("browse items: %w", err)
		}
		if wantTotal {
			totalFromCatalog = result.Total
			totalKnown = true
		}
		hasMore = result.HasMore

		localizedItems := result.Items
		if s.detailSvc != nil {
			if localized, locErr := s.detailSvc.LocalizeItemModels(ctx, result.Items, filter); locErr == nil && localized != nil {
				localizedItems = localized
			}
		}
		batch := make([]upstreamListItem, 0, len(localizedItems))
		for _, mi := range localizedItems {
			batch = append(batch, mediaItemToListItem(mi))
		}
		presignCompatListItems(ctx, s.detailSvc, batch)
		if isPlayedFilter != "" {
			// Need user data to filter by played status. The handler's
			// resolveUserStateForContentIDs call covers UserData on the wire
			// for the unfiltered case, so we only fetch here when filtering.
			s.enrichListItemsUserData(ctx, session, batch)
			wantPlayed := isPlayedFilter == "true"
			for _, item := range batch {
				played := item.UserData != nil && item.UserData.Played
				if played == wantPlayed {
					collected = append(collected, item)
				}
			}
		} else {
			collected = append(collected, batch...)
		}

		scannedRows += len(result.Items)
		if len(result.Items) == 0 || !result.HasMore {
			break
		}
		filters.Offset += len(result.Items)
	}

	// Trim to requested limit.
	if len(collected) > requestedLimit {
		collected = collected[:requestedLimit]
	}
	fillListItemDurations(ctx, s.detailSvc, collected)

	// The handler's resolveUserStateForContentIDs overlay only covers items
	// with their own progress rows, which a series never has — aggregate
	// series watch state here so library views carry Played/UnplayedItemCount.
	// The is_played path already did this via enrichListItemsUserData.
	// That same absence is what keeps this safe from the handler overlay:
	// userDataDTO only overrides item-level UserData when a direct progress
	// row exists, and one never does for a series id.
	if isPlayedFilter == "" {
		s.EnrichSeriesUserData(ctx, session, collected)
	}

	if totalKnown {
		hasMore = totalFromCatalog > requestedOffset+requestedLimit
	}

	return &upstreamBrowseResponse{
		Total:   totalFromCatalog,
		HasMore: hasMore,
		Items:   collected,
	}, nil
}

func parseContentIDParam(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	ids := make([]string, 0)
	seen := make(map[string]struct{})
	for part := range strings.SplitSeq(raw, ",") {
		id := strings.TrimSpace(part)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	return ids
}

func (s *directContentService) SearchItems(ctx context.Context, session *Session, opts SearchItemsOptions) (*upstreamBrowseResponse, error) {
	filter := applyCompatPresentationLibrary(s.resolveFilter(ctx, session), opts.LibraryID)
	itemTypes := compatScopedSearchTypes(opts.ItemTypes)

	var items []*models.MediaItem
	var total int
	var hasMore bool
	if s.searchProvider != nil {
		result, err := s.searchProvider.Search(ctx, catalog.CatalogSearchRequest{
			Query:     opts.Query,
			ItemTypes: itemTypes,
			Limit:     opts.Limit,
			Offset:    opts.Offset,
			Access:    filter,
			SkipTotal: opts.SkipTotal,
		})
		if err != nil {
			return nil, fmt.Errorf("search items: %w", err)
		}
		if result != nil {
			items = result.Items
			total = result.Total
			hasMore = result.HasMore
		}
	} else {
		var err error
		items, total, err = s.itemRepo.Search(ctx, opts.Query, itemTypes, opts.Limit, opts.Offset, filter)
		if err != nil {
			return nil, fmt.Errorf("search items: %w", err)
		}
		hasMore = opts.Offset+len(items) < total
	}

	localizedItems := items
	if s.detailSvc != nil {
		if localized, locErr := s.detailSvc.LocalizeItemModels(ctx, items, filter); locErr == nil && localized != nil {
			localizedItems = localized
		}
	}
	listItems := make([]upstreamListItem, 0, len(localizedItems))
	for _, mi := range localizedItems {
		listItems = append(listItems, mediaItemToListItem(mi))
	}
	presignCompatListItems(ctx, s.detailSvc, listItems)
	fillListItemDurations(ctx, s.detailSvc, listItems)
	s.enrichListItemsUserData(ctx, session, listItems)

	return &upstreamBrowseResponse{
		Total:   total,
		HasMore: hasMore,
		Items:   listItems,
	}, nil
}

func (s *directContentService) GetItemDetail(ctx context.Context, session *Session, contentID string, libraryID *int) (*upstreamItemDetail, error) {
	filter := applyCompatPresentationLibrary(s.resolveFilter(ctx, session), libraryID)

	detail, err := s.detailSvc.GetItemDetail(ctx, contentID, filter)
	if err != nil {
		return nil, wrapCatalogError(err)
	}
	// ABS-surface media types are not exposed on the Jellyfin compat surface
	// (this guard also blocks PlaybackInfo, which resolves items through
	// GetItemDetail).
	if isCompatExcludedMediaType(detail.Type) {
		return nil, &HTTPError{StatusCode: 404, Message: "item not found"}
	}

	result := itemDetailToUpstream(detail)

	// Enrich with user data
	if s.storeProvider != nil {
		if store, storeErr := s.storeProvider.ForUser(ctx, session.StreamAppUserID); storeErr == nil {
			s.enrichDetailUserData(ctx, store, session.ProfileID, contentID, &result)
		}
	}

	return &result, nil
}

// GetItemVersions refuses audiobooks and podcasts as GetItemDetail does. The
// viewer filter excludes both types by their exact names only.
func (s *directContentService) GetItemVersions(ctx context.Context, session *Session, contentID string) ([]catalog.FileVersion, error) {
	versions, err := s.detailSvc.GetItemVersionsWithOptions(ctx, contentID, s.resolveFilter(ctx, session), catalog.ItemVersionsOptions{RefuseType: isCompatExcludedMediaType})
	if err != nil {
		return nil, wrapCatalogError(err)
	}
	sortCompatVersions(versions, true)
	// The saved point decides which part of a split item comes first. Other
	// items skip the progress read.
	if s.storeProvider != nil && slices.ContainsFunc(versions, isVideoPartVersion) {
		if store, storeErr := s.storeProvider.ForUser(ctx, session.StreamAppUserID); storeErr == nil {
			progress, _ := userstore.GetProgressWithCompletedHistory(ctx, store, session.ProfileID, contentID)
			openResumedPart(&upstreamItemDetail{Versions: versions, UserData: seasonUserDataFromProgress(progress)})
		}
	}
	return versions, nil
}

// enrichDetailUserData populates the per-profile UserData on an item detail from
// the user store: leaf progress for movies/episodes, and an episode rollup for
// series (which never own a progress row of their own). Shared by GetItemDetail
// and GetItemDetailsByIDs so both surfaces report identical Played/position/
// UnplayedItemCount values.
func (s *directContentService) enrichDetailUserData(ctx context.Context, store userstore.UserStore, profileID, contentID string, result *upstreamItemDetail) {
	progress, _ := userstore.GetProgressWithCompletedHistory(ctx, store, profileID, contentID)
	result.UserData = seasonUserDataFromProgress(progress)
	openResumedPart(result)

	// A series never has a progress row of its own, so roll watch state up from
	// its episodes (mirrors applySeasonUserData) to give clients Played/
	// UnplayedItemCount at the series level. Postgres-backed stores aggregate
	// the rollup in SQL; the chunked per-episode path remains as fallback.
	if result.UserData == nil && strings.EqualFold(result.Type, "series") && s.episodeRepo != nil {
		if rollupStore, ok := store.(userstore.SeriesEpisodeRollupStore); ok {
			counts, err := rollupStore.SeriesEpisodeWatchCounts(ctx, profileID, []string{contentID})
			if err == nil {
				// A series absent from counts has no available episodes; the
				// zero-value counts produce the same empty rollup the
				// episode-list path returned for it.
				result.UserData = catalog.SeasonUserDataFromCounts(counts[contentID])
				return
			}
			// Once ctx is done the fallback would fail on it too.
			fallBack := ctx.Err() == nil
			slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "series watch rollup query failed",
				"component", "jellycompat", "error", err, "fallback", fallBack)
			if !fallBack {
				return
			}
		}
		if episodesBySeries, epErr := s.episodeRepo.ListBySeriesIDs(ctx, []string{contentID}); epErr == nil {
			episodes := episodesBySeries[contentID]
			episodeIDs := modelEpisodeContentIDs(episodes)
			progressMap := chunkedProgressByMediaItems(ctx, store, profileID, episodeIDs)
			result.UserData = catalog.EpisodeRollupUserData(episodes, progressMap)
		}
	}
}

// GetItemDetailsByIDs is the batched form of GetItemDetail for a page of content
// IDs. It returns upstream item details keyed by content ID, each identical to
// what GetItemDetail would return for that id in every member the compat
// mapper reads: the catalog detail is built by the batched DetailService path
// (or GetEpisodeDetailsForSeries for episodes), then run through the same
// compat-excluded-type guard, itemDetailToUpstream conversion, and UserData
// enrichment. IDs that are excluded media types, access-filtered, or otherwise
// unresolved are simply absent from the map so the caller renders them from
// list data, mirroring GetItemDetail's error path.
//
// fields is the request's Fields (nil means all). Parts of the detail no list
// mapping shows are never built: a series' folder paths, which the compat
// surface does not expose, a movie's effective subtitle defaults, and cast and
// crew unless People is requested.
func (s *directContentService) GetItemDetailsByIDs(ctx context.Context, session *Session, contentIDs []string, libraryID *int, opts detailBatchOptions) (map[string]*upstreamItemDetail, error) {
	out := make(map[string]*upstreamItemDetail, len(contentIDs))
	if len(contentIDs) == 0 || s.detailSvc == nil {
		return out, nil
	}
	filter := applyCompatPresentationLibrary(s.resolveFilter(ctx, session), libraryID)

	details := make(map[string]*catalog.ItemDetail, len(contentIDs))

	// Movies/series (and any other media_items rows) in one batched call.
	itemDetails, err := s.detailSvc.GetItemDetailsByIDsWithOptions(ctx, contentIDs, filter, compatDetailBatchOptions(opts))
	if err != nil {
		return nil, wrapCatalogError(err)
	}
	for id, detail := range itemDetails {
		details[id] = detail
	}

	// Episodes: group the remaining ids by series and reuse the series-hoisted
	// batch path, which is the episode equivalent of GetItemDetailsByIDs.
	remaining := make([]string, 0, len(contentIDs))
	for _, id := range contentIDs {
		if _, ok := details[id]; !ok {
			remaining = append(remaining, id)
		}
	}
	if len(remaining) > 0 && s.episodeRepo != nil {
		if episodeIDsBySeries, err := s.groupEpisodesBySeries(ctx, remaining); err == nil {
			for _, epDetails := range s.episodeDetailsBySeries(ctx, episodeIDsBySeries, filter) {
				for id, detail := range epDetails {
					details[id] = detail
				}
			}
		}
	}

	if len(details) == 0 {
		return out, nil
	}
	s.addUpstreamDetailsWithUserData(ctx, session, details, out)
	return out, nil
}

// episodeDetailsConcurrency bounds how many series one page builds episode
// details for at once. Each build runs its own queries, so this is also the
// most pool connections one request holds for it.
const episodeDetailsConcurrency = 4

// episodeDetailsBySeries runs GetEpisodeDetailsForSeries for each series, at
// most episodeDetailsConcurrency at a time, and returns the details of the
// series that built. A series that fails (inaccessible, or a transient error)
// is left out so the caller renders its episodes from list data, matching
// per-item GetItemDetail erroring for each; so is every series not yet
// started when the request is canceled. The caller merges the results into
// a map, so their order does not matter.
func (s *directContentService) episodeDetailsBySeries(ctx context.Context, episodeIDsBySeries map[string][]string, filter catalog.AccessFilter) []map[string]*catalog.ItemDetail {
	results := make([]map[string]*catalog.ItemDetail, len(episodeIDsBySeries))
	var group errgroup.Group
	group.SetLimit(episodeDetailsConcurrency)
	i := 0
	for seriesID, epIDs := range episodeIDsBySeries {
		// Once the request is gone, start no more builds: group.Go waits for
		// a free slot, and each build left would only fail its first query.
		if ctx.Err() != nil {
			break
		}
		slot := i
		i++
		group.Go(func() error {
			// A panic here would escape the request's recovery middleware and
			// stop the process; treat it as this series failing instead. The
			// panic value is masked as that middleware masks it, since an
			// error's text can carry a credential.
			defer func() {
				if rv := recover(); rv != nil {
					slog.ErrorContext(ctx, "jellycompat: episode detail build panicked", "component", "jellycompat",
						"series_id", seriesID, "panic", logredact.SanitizeText(fmt.Sprint(rv)), "stack", string(debug.Stack()))
				}
			}()
			// group.Go may have waited for its slot past the cancellation.
			if ctx.Err() != nil {
				return nil
			}
			epDetails, err := s.detailSvc.GetEpisodeDetailsForSeries(ctx, seriesID, epIDs, filter)
			if err != nil {
				return nil
			}
			results[slot] = epDetails
			return nil
		})
	}
	_ = group.Wait()
	return results
}

// addUpstreamDetailsWithUserData converts a page of catalog details to their
// upstream form in out, with the viewer's UserData resolved for the whole page
// at once. Compat-excluded media types are left out.
func (s *directContentService) addUpstreamDetailsWithUserData(ctx context.Context, session *Session, details map[string]*catalog.ItemDetail, out map[string]*upstreamItemDetail) {
	// Resolve the user store once for the whole page.
	var store userstore.UserStore
	if s.storeProvider != nil {
		if resolved, storeErr := s.storeProvider.ForUser(ctx, session.StreamAppUserID); storeErr == nil {
			store = resolved
		}
	}

	// Batch the progress lookup. enrichDetailUserData issues
	// GetProgressWithCompletedHistory per item (two point queries each), so a
	// 50-item page cost ~100 sequential round-trips. One
	// ListProgressWithCompletedHistory call covers every id instead —
	// semantically identical to the per-item path (absent id → nil,
	// completed-history synthesized). A series owns no progress row of its own
	// and is looked up only so a stray row still wins over its rollup, exactly
	// as enrichDetailUserData lets it.
	var pageProgress map[string]userstore.WatchProgress
	progressBatchFailed := false
	if store != nil {
		ids := make([]string, 0, len(details))
		for id, detail := range details {
			if isCompatExcludedMediaType(detail.Type) {
				continue
			}
			ids = append(ids, id)
		}
		if len(ids) > 0 {
			if pm, err := userstore.ListProgressWithCompletedHistory(ctx, store, session.ProfileID, ids); err == nil {
				pageProgress = pm
			} else {
				// A transient store error must not blank played/position state
				// for the whole page at once: fall back to the per-item lookups
				// below, which degrade one id at a time exactly like the
				// pre-batch path did. Not once ctx is done: they would fail on
				// it too.
				progressBatchFailed = ctx.Err() == nil
				slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "jellycompat: batch progress lookup failed", "component", "jellycompat",
					"error", err, "item_count", len(ids), "fallback", progressBatchFailed)
			}
		}
	}
	var seriesRollups map[string]*catalog.SeasonUserData
	if store != nil && !progressBatchFailed {
		seriesRollups = s.batchSeriesRollups(ctx, store, session.ProfileID, details, pageProgress)
	}

	for id, detail := range details {
		if isCompatExcludedMediaType(detail.Type) {
			continue
		}
		upstream := itemDetailToUpstream(detail)
		if store != nil {
			var wp *userstore.WatchProgress
			if entry, ok := pageProgress[id]; ok {
				wp = &entry
			}
			isSeries := strings.EqualFold(detail.Type, "series")
			rollup, haveRollup := seriesRollups[id]
			switch {
			case progressBatchFailed:
				s.enrichDetailUserData(ctx, store, session.ProfileID, id, &upstream)
			case isSeries && wp == nil && haveRollup:
				upstream.UserData = rollup
			case isSeries && wp == nil && ctx.Err() == nil:
				// No batched rollup for this series: the store cannot compute
				// one in SQL, or the batched query failed. Not once ctx is
				// done: the per-series lookup would fail on it too.
				s.enrichDetailUserData(ctx, store, session.ProfileID, id, &upstream)
			default:
				upstream.UserData = seasonUserDataFromProgress(wp)
				openResumedPart(&upstream)
			}
		}
		out[id] = &upstream
	}
}

// compatDetailBatchOptions trims the batched catalog detail to what the caller reads.
func compatDetailBatchOptions(opts detailBatchOptions) catalog.ItemDetailBatchOptions {
	fields := opts.Fields
	return catalog.ItemDetailBatchOptions{
		SkipCredits: fields != nil && !fields["people"], SkipFolderPaths: true, SkipSubtitleDefaults: !opts.SubtitleDefaults,
		SkipPlaybackPreviews: fields != nil && !fields["trickplay"], SkipChapters: fields != nil && !fields["chapters"],
		SkipMarkers: true, SkipRatingSources: true,
		SkipAudioPreferences: fields != nil && !fields["mediasources"] && !fields["mediastreams"] && !opts.SubtitleDefaults,
	}
}

// batchSeriesRollups computes, in one query, the episode watch rollup
// enrichDetailUserData would compute for each series on the page that has no
// progress row of its own. A series whose rollup is absent from the result
// (the store has no SQL rollup, or the query failed) is left for the per-item
// path.
func (s *directContentService) batchSeriesRollups(ctx context.Context, store userstore.UserStore, profileID string, details map[string]*catalog.ItemDetail, progress map[string]userstore.WatchProgress) map[string]*catalog.SeasonUserData {
	rollupStore, ok := store.(userstore.SeriesEpisodeRollupStore)
	if !ok || s.episodeRepo == nil {
		return nil
	}
	seriesIDs := make([]string, 0, len(details))
	for id, detail := range details {
		if !strings.EqualFold(detail.Type, "series") {
			continue
		}
		if _, owned := progress[id]; owned {
			continue
		}
		seriesIDs = append(seriesIDs, id)
	}
	if len(seriesIDs) == 0 {
		return nil
	}
	counts, err := rollupStore.SeriesEpisodeWatchCounts(ctx, profileID, seriesIDs)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "jellycompat: batch series watch rollup failed", "component", "jellycompat",
			"error", err, "series_count", len(seriesIDs), "fallback", ctx.Err() == nil)
		return nil
	}
	rollups := make(map[string]*catalog.SeasonUserData, len(seriesIDs))
	for _, id := range seriesIDs {
		// A series absent from counts has no available episodes; the
		// zero-value counts give the same empty rollup enrichDetailUserData
		// gives it.
		rollups[id] = catalog.SeasonUserDataFromCounts(counts[id])
	}
	return rollups
}

// groupEpisodesBySeries maps the subset of contentIDs that are episodes to their
// series IDs, returning seriesID → episode content IDs. Non-episode ids are
// silently skipped.
func (s *directContentService) groupEpisodesBySeries(ctx context.Context, contentIDs []string) (map[string][]string, error) {
	episodes, err := s.episodeRepo.GetByIDs(ctx, contentIDs)
	if err != nil {
		return nil, err
	}
	grouped := make(map[string][]string, len(episodes))
	for _, ep := range episodes {
		if ep == nil || ep.SeriesID == "" {
			continue
		}
		grouped[ep.SeriesID] = append(grouped[ep.SeriesID], ep.ContentID)
	}
	return grouped, nil
}

func (s *directContentService) ListSeasons(ctx context.Context, session *Session, seriesID string, libraryID *int) ([]upstreamSeason, error) {
	filter := applyCompatPresentationLibrary(s.resolveFilter(ctx, session), libraryID)
	if err := s.itemRepo.EnsureAccessible(ctx, seriesID, filter); err != nil {
		return nil, wrapCatalogError(err)
	}

	seasons, err := s.seasonRepo.ListBySeries(ctx, seriesID)
	if err != nil {
		return nil, fmt.Errorf("list seasons: %w", err)
	}

	rollups, err := s.seasonEpisodeRollups(ctx, session, seriesID)
	if err != nil {
		return nil, err
	}

	if len(seasons) > 0 {
		if s.detailSvc != nil {
			if localized, locErr := s.detailSvc.LocalizeSeasonModels(ctx, seasons, filter); locErr == nil && len(localized) == len(seasons) {
				seasons = localized
			}
		}
		result := make([]upstreamSeason, 0, len(seasons))
		for _, season := range seasons {
			rollup := rollups[season.SeasonNumber]
			us := modelSeasonToUpstream(season, rollup.episodeCount)
			us.UserData = &rollup.userData
			result = append(result, us)
		}
		s.presignSeasons(ctx, result)
		return result, nil
	}

	// Fallback: seasons table is empty for this series; derive summaries from
	// the season numbers that have available episodes.
	seasonNumbers := make([]int, 0, len(rollups))
	for sn := range rollups {
		seasonNumbers = append(seasonNumbers, sn)
	}
	sort.Ints(seasonNumbers)
	result := make([]upstreamSeason, 0, len(seasonNumbers))
	for _, sn := range seasonNumbers {
		rollup := rollups[sn]
		us := syntheticSeason(seriesID, sn, rollup.episodeCount)
		us.UserData = &rollup.userData
		result = append(result, us)
	}
	return result, nil
}

// seasonRollup is one season's available episode count and aggregate
// UserData. The zero value is a season without available episodes: no
// episodes and the empty rollup.
type seasonRollup struct {
	episodeCount int
	userData     catalog.SeasonUserData
}

// seasonEpisodeRollups returns the rollup of each season number in a series
// that has available episodes. A store with the SQL rollup answers it in one
// aggregate. Other stores, and a failed rollup while the request is live,
// load every available episode of the series and fold its progress.
func (s *directContentService) seasonEpisodeRollups(ctx context.Context, session *Session, seriesID string) (map[int]seasonRollup, error) {
	store, storeErr := s.userStore(ctx, session)
	if rollupStore, ok := store.(userstore.SeriesEpisodeRollupStore); ok {
		counts, err := rollupStore.SeriesSeasonWatchCounts(ctx, session.ProfileID, seriesID)
		if err == nil {
			rollups := make(map[int]seasonRollup, len(counts))
			for seasonNumber, season := range counts {
				rollups[seasonNumber] = seasonRollup{
					episodeCount: season.TotalEpisodes,
					userData:     *catalog.SeasonUserDataFromCounts(season),
				}
			}
			return rollups, nil
		}
		// Once ctx is done the fallback would fail on it too.
		fallBack := ctx.Err() == nil
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "season watch rollup query failed",
			"component", "jellycompat", "error", err, "fallback", fallBack)
		if !fallBack {
			return nil, fmt.Errorf("season watch rollup: %w", err)
		}
	}

	groupedEpisodes, err := s.episodeRepo.ListBySeriesGroupedBySeason(ctx, seriesID)
	if err != nil {
		return nil, fmt.Errorf("list seasons episodes: %w", err)
	}
	// One progress read for the whole series. Without a store, or when the
	// read fails, every episode counts as unplayed.
	progressMap := map[string]userstore.WatchProgress{}
	if storeErr == nil {
		episodeIDs := make([]string, 0, len(groupedEpisodes))
		for _, episodes := range groupedEpisodes {
			episodeIDs = append(episodeIDs, modelEpisodeContentIDs(episodes)...)
		}
		if pm, err := userstore.ListProgressWithCompletedHistory(ctx, store, session.ProfileID, episodeIDs); err == nil {
			progressMap = pm
		}
	}
	rollups := make(map[int]seasonRollup, len(groupedEpisodes))
	for seasonNumber, episodes := range groupedEpisodes {
		rollups[seasonNumber] = seasonRollup{
			episodeCount: len(episodes),
			userData:     *catalog.EpisodeRollupUserData(episodes, progressMap),
		}
	}
	return rollups, nil
}

func (s *directContentService) GetSeason(ctx context.Context, session *Session, seriesID string, seasonNumber int, libraryID *int) (*upstreamSeason, error) {
	filter := applyCompatPresentationLibrary(s.resolveFilter(ctx, session), libraryID)
	if err := s.itemRepo.EnsureAccessible(ctx, seriesID, filter); err != nil {
		return nil, wrapCatalogError(err)
	}

	season, err := s.seasonRepo.GetBySeriesAndNumber(ctx, seriesID, seasonNumber)
	if err == nil {
		episodes, _ := s.episodeRepo.ListBySeason(ctx, seriesID, seasonNumber)
		if s.detailSvc != nil {
			if localized, locErr := s.detailSvc.LocalizeSeasonModel(ctx, season, filter); locErr == nil && localized != nil {
				season = localized
			}
		}
		result := modelSeasonToUpstream(season, len(episodes))
		s.presignSeason(ctx, &result)
		s.enrichSeasonUserData(ctx, session, &result, episodes)
		return &result, nil
	}
	if !strings.Contains(err.Error(), "not found") {
		return nil, wrapCatalogError(err)
	}

	// Fallback: season row missing; synthesize from episodes.
	episodes, epErr := s.episodeRepo.ListBySeason(ctx, seriesID, seasonNumber)
	if epErr != nil || len(episodes) == 0 {
		return nil, &HTTPError{StatusCode: 404, Message: "season not found"}
	}
	us := syntheticSeason(seriesID, seasonNumber, len(episodes))
	s.enrichSeasonUserData(ctx, session, &us, episodes)
	return &us, nil
}

func (s *directContentService) ListEpisodes(ctx context.Context, session *Session, seriesID string, seasonNumber int, libraryID *int) ([]upstreamEpisode, error) {
	filter := applyCompatPresentationLibrary(s.resolveFilter(ctx, session), libraryID)
	if err := s.itemRepo.EnsureAccessible(ctx, seriesID, filter); err != nil {
		return nil, wrapCatalogError(err)
	}

	episodes, err := s.episodeRepo.ListBySeason(ctx, seriesID, seasonNumber)
	if err != nil {
		return nil, fmt.Errorf("list episodes: %w", err)
	}

	progressMap := map[string]userstore.WatchProgress{}
	if store, err := s.userStore(ctx, session); err == nil {
		episodeIDs := make([]string, 0, len(episodes))
		for _, ep := range episodes {
			episodeIDs = append(episodeIDs, ep.ContentID)
		}
		if progressEntries, progressErr := userstore.ListProgressWithCompletedHistory(ctx, store, session.ProfileID, episodeIDs); progressErr == nil {
			progressMap = progressEntries
		}
	}
	if s.detailSvc != nil {
		if localized, locErr := s.detailSvc.LocalizeEpisodeModels(ctx, episodes, filter); locErr == nil && len(localized) == len(episodes) {
			episodes = localized
		}
	}

	result := make([]upstreamEpisode, 0, len(episodes))
	for _, ep := range episodes {
		ue := modelEpisodeToUpstream(ep, seriesID)
		if progress, ok := progressMap[ep.ContentID]; ok {
			progressCopy := progress
			openListedPart(ctx, s.files, &progressCopy)
			ue.UserData = seasonUserDataFromProgress(&progressCopy)
		}
		result = append(result, ue)
	}
	s.presignEpisodes(ctx, result)
	return result, nil
}

func (s *directContentService) ListEpisodesBySeasonID(ctx context.Context, session *Session, seasonID string, libraryID *int) ([]upstreamEpisode, error) {
	season, err := s.seasonRepo.GetByID(ctx, seasonID)
	if err != nil {
		return nil, wrapCatalogError(err)
	}
	return s.ListEpisodes(ctx, session, season.SeriesID, season.SeasonNumber, libraryID)
}

// readsRecords reports whether a browse reads favorites, played history or
// named items, which keep a movie the quality ceiling rules out, even when the
// user store resolves the state after the browse. Under a collection the same
// filters narrow the members it lists for the viewer.
func readsRecords(params url.Values) bool {
	if params.Get("collection_id") != "" {
		return false
	}
	return parseBool(params.Get("is_favorite"), false) || parseBool(params.Get("is_played"), false) ||
		parseBool(params.Get("named_items"), false)
}

func (s *directContentService) ListItemFilters(ctx context.Context, session *Session, params url.Values) (*upstreamItemFiltersResponse, error) {
	filter := s.resolveFilter(ctx, session)

	filters := catalog.BrowseFilters{
		Type:               compatScopedTypes(params.Get("type")),
		LibraryID:          catalog.ParseIntParam(params.Get("library_id")),
		LibraryIDs:         filter.AllowedLibraryIDs,
		DisabledLibraryIDs: filter.DisabledLibraryIDs,
		MaturityLimits:     clampMaturityLimits(filter.MaturityLimits, params.Get("max_content_rating")),
		// Offer only values of titles the browse can return.
		MaxPlaybackQuality: filter.MaxPlaybackQuality,
		KeepRuledOutMovies: readsRecords(params),
	}

	genres, err := s.browseRepo.ListGenres(ctx, filters)
	if err != nil {
		return nil, fmt.Errorf("list genres: %w", err)
	}
	result := &upstreamItemFiltersResponse{Genres: genres, Studios: []string{}, OfficialRatings: []string{}, Years: []int{}}
	if facets, ok := s.browseRepo.(interface {
		ListStudios(context.Context, catalog.BrowseFilters) ([]string, error)
		ListContentRatings(context.Context, catalog.BrowseFilters) ([]string, error)
		ListYears(context.Context, catalog.BrowseFilters) ([]int, error)
	}); ok {
		if result.Studios, err = facets.ListStudios(ctx, filters); err != nil {
			return nil, err
		}
		if result.OfficialRatings, err = facets.ListContentRatings(ctx, filters); err != nil {
			return nil, err
		}
		if result.Years, err = facets.ListYears(ctx, filters); err != nil {
			return nil, err
		}
	}
	if languageTypes := params.Get("language_facet_types"); languageTypes != "" {
		if facets, ok := s.browseRepo.(interface {
			ListAudioLanguages(context.Context, catalog.BrowseFilters) ([]string, error)
			ListSubtitleLanguages(context.Context, catalog.BrowseFilters) ([]string, error)
		}); ok {
			languageFilters := filters
			languageFilters.Type = languageTypes
			languageFilters.ScopeFacetFilesToAccess = true
			if result.AudioLanguages, err = facets.ListAudioLanguages(ctx, languageFilters); err != nil {
				return nil, err
			}
			if result.SubtitleLanguages, err = facets.ListSubtitleLanguages(ctx, languageFilters); err != nil {
				return nil, err
			}
		}
	}
	return result, nil
}

// enrichListItemsUserData adds user data to a batch of list items.
func (s *directContentService) enrichListItemsUserData(ctx context.Context, session *Session, items []upstreamListItem) {
	if s.storeProvider == nil || len(items) == 0 {
		return
	}
	store, err := s.userStore(ctx, session)
	if err != nil {
		return
	}

	contentIDs := make([]string, 0, len(items))
	for _, item := range items {
		if item.ContentID != "" {
			contentIDs = append(contentIDs, item.ContentID)
		}
	}
	progressMap, err := userstore.ListProgressWithCompletedHistory(ctx, store, session.ProfileID, contentIDs)
	if err != nil {
		return
	}

	for i := range items {
		progress, ok := progressMap[items[i].ContentID]
		if ok {
			progressCopy := progress
			openListedPart(ctx, s.files, &progressCopy)
			items[i].UserData = seasonUserDataFromProgress(&progressCopy)
		}
	}

	s.enrichSeriesListUserData(ctx, session, store, items)
}

// EnrichSeriesUserData is enrichSeriesListUserData with store acquisition,
// for callers that haven't already resolved the user store. It is exported on
// the ContentService interface so the native /Items/Latest fast path can apply
// the same series watch-state rollup the BrowseItems path applies (a series has
// no progress row of its own, so this rollup is the only source of its
// Played/UnplayedItemCount).
func (s *directContentService) EnrichSeriesUserData(ctx context.Context, session *Session, items []upstreamListItem) {
	if s.storeProvider == nil || len(items) == 0 {
		return
	}
	store, err := s.userStore(ctx, session)
	if err != nil {
		return
	}
	s.enrichSeriesListUserData(ctx, session, store, items)
}

// enrichSeriesListUserData fills aggregated user data for series rows in a
// list response. A series never has a progress row of its own, so Played and
// UnplayedItemCount are rolled up from episode progress, mirroring
// applySeasonUserData semantics.
func (s *directContentService) enrichSeriesListUserData(ctx context.Context, session *Session, store userstore.UserStore, items []upstreamListItem) {
	if s.episodeRepo == nil {
		return
	}
	series := make([]*upstreamListItem, 0, len(items))
	for i := range items {
		if items[i].UserData == nil && items[i].ContentID != "" && strings.EqualFold(items[i].Type, "series") {
			series = append(series, &items[i])
		}
	}
	// A browse can list a whole series library. Batches keep the per-episode
	// path from holding every episode of that library at once.
	const seriesUserDataBatch = 250
	for batch := range slices.Chunk(series, seriesUserDataBatch) {
		if ctx.Err() != nil {
			return
		}
		s.enrichSeriesBatchUserData(ctx, session, store, batch)
	}
}

func (s *directContentService) enrichSeriesBatchUserData(ctx context.Context, session *Session, store userstore.UserStore, series []*upstreamListItem) {
	seriesIDs := make([]string, 0, len(series))
	for _, item := range series {
		seriesIDs = append(seriesIDs, item.ContentID)
	}

	// Fast path: Postgres-backed stores aggregate the rollup in one SQL query
	// instead of loading every episode of every series and batching progress
	// lookups (a 50-series page of an episode-heavy library expanded to 32k
	// episode rows and ~65 sequential queries). A rollup failure falls through
	// to the chunked path below.
	if rollupStore, ok := store.(userstore.SeriesEpisodeRollupStore); ok {
		counts, err := rollupStore.SeriesEpisodeWatchCounts(ctx, session.ProfileID, seriesIDs)
		if err == nil {
			for _, item := range series {
				if c, ok := counts[item.ContentID]; ok {
					item.UserData = catalog.SeasonUserDataFromCounts(c)
				}
			}
			return
		}
		// Once ctx is done the fallback would fail on it too.
		fallBack := ctx.Err() == nil
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "series watch rollup query failed",
			"component", "jellycompat", "error", err, "fallback", fallBack)
		if !fallBack {
			return
		}
	}

	episodesBySeries, err := s.episodeRepo.ListBySeriesIDs(ctx, seriesIDs)
	if err != nil {
		return
	}
	episodeIDs := make([]string, 0, 256)
	for _, episodes := range episodesBySeries {
		episodeIDs = append(episodeIDs, modelEpisodeContentIDs(episodes)...)
	}
	progressMap := chunkedProgressByMediaItems(ctx, store, session.ProfileID, episodeIDs)
	for _, item := range series {
		if episodes, ok := episodesBySeries[item.ContentID]; ok {
			item.UserData = catalog.EpisodeRollupUserData(episodes, progressMap)
		}
	}
}

// modelEpisodeContentIDs returns the non-empty content ids of the given episodes.
func modelEpisodeContentIDs(episodes []*models.Episode) []string {
	ids := make([]string, 0, len(episodes))
	for _, ep := range episodes {
		if ep != nil && ep.ContentID != "" {
			ids = append(ids, ep.ContentID)
		}
	}
	return ids
}

// chunkedProgressByMediaItems batches ListProgressByMediaItems calls when a
// series list expands to thousands of episode ids: per-user stores may be
// SQLite-backed (999 bind-variable default), and chunking also keeps
// Postgres IN-lists at a sane size. Returns an empty map (never nil); chunks
// that error are skipped.
func chunkedProgressByMediaItems(ctx context.Context, store userstore.UserStore, profileID string, mediaItemIDs []string) map[string]userstore.WatchProgress {
	const chunkSize = 500
	result := make(map[string]userstore.WatchProgress, len(mediaItemIDs))
	for start := 0; start < len(mediaItemIDs); start += chunkSize {
		chunk, err := userstore.ListProgressWithCompletedHistory(ctx, store, profileID, mediaItemIDs[start:min(start+chunkSize, len(mediaItemIDs))])
		if err != nil {
			continue
		}
		for id, progress := range chunk {
			result[id] = progress
		}
	}
	return result
}

// enrichSeasonUserData adds aggregated user data for a season. Used by
// callers that handle a single season (GetSeason paths). ListSeasons reads
// every season at once through seasonEpisodeRollups instead.
func (s *directContentService) enrichSeasonUserData(ctx context.Context, session *Session, season *upstreamSeason, episodes []*models.Episode) {
	if s.storeProvider == nil {
		return
	}
	store, err := s.userStore(ctx, session)
	if err != nil {
		return
	}

	episodeIDs := make([]string, 0, len(episodes))
	for _, ep := range episodes {
		if ep != nil && ep.ContentID != "" {
			episodeIDs = append(episodeIDs, ep.ContentID)
		}
	}
	progressMap, err := userstore.ListProgressWithCompletedHistory(ctx, store, session.ProfileID, episodeIDs)
	if err != nil {
		return
	}
	applySeasonUserData(season, episodes, progressMap)
}

// applySeasonUserData computes WatchedCount/UnplayedCount/Played for a season
// using a pre-fetched progressMap. Pure function — no I/O.
func applySeasonUserData(season *upstreamSeason, episodes []*models.Episode, progressMap map[string]userstore.WatchProgress) {
	season.UserData = catalog.EpisodeRollupUserData(episodes, progressMap)
	if season.UserData == nil {
		season.UserData = &catalog.SeasonUserData{}
	}
}

// enrichEpisodeUserData adds user data for a single episode.
func (s *directContentService) enrichEpisodeUserData(ctx context.Context, session *Session, ep *upstreamEpisode) {
	if progressMap, err := s.progressForContentIDs(ctx, session, []string{ep.ContentID}); err == nil {
		if progress, ok := progressMap[ep.ContentID]; ok {
			progressCopy := progress
			openListedPart(ctx, s.files, &progressCopy)
			ep.UserData = seasonUserDataFromProgress(&progressCopy)
		}
	}
}

func (s *directContentService) userStore(ctx context.Context, session *Session) (userstore.UserStore, error) {
	if s.storeProvider == nil {
		return nil, fmt.Errorf("user store is not configured")
	}
	return s.storeProvider.ForUser(ctx, session.StreamAppUserID)
}

func (s *directContentService) progressForContentIDs(ctx context.Context, session *Session, contentIDs []string) (map[string]userstore.WatchProgress, error) {
	store, err := s.userStore(ctx, session)
	if err != nil {
		return nil, err
	}
	progressMap, err := userstore.ListProgressWithCompletedHistory(ctx, store, session.ProfileID, contentIDs)
	if err != nil {
		return nil, err
	}
	return progressMap, nil
}

func seasonUserDataFromProgress(progress *userstore.WatchProgress) *catalog.SeasonUserData {
	if progress == nil {
		return nil
	}
	return &catalog.SeasonUserData{
		PositionSeconds: progress.PositionSeconds,
		DurationSeconds: progress.DurationSeconds,
		Played:          progress.Completed,
		IsInProgress:    progress.PositionSeconds > 0,

		LastFileID:          progress.LastFileID,
		FilePositionSeconds: progress.FilePositionSeconds,
	}
}

// --- Image URL presigning helpers ---
//
// The list-item presign implementation (presignCompatListItems) and its shared
// collect/resolve helpers live in presign_list.go so directContentService and
// ItemsHandler share one batched path. Seasons and episodes carry a single
// relevant image type each, so they
// get their own bounded batch helpers below rather than reusing the four-type
// list presigner.

// presignSeason presigns a single season poster. It delegates to the batched
// presignSeasons so genuinely-singular callers (GetSeason) share one code path;
// page callers must use presignSeasons directly.
func (s *directContentService) presignSeason(ctx context.Context, season *upstreamSeason) {
	if season == nil {
		return
	}
	seasons := []upstreamSeason{*season}
	s.presignSeasons(ctx, seasons)
	*season = seasons[0]
}

// presignSeasons presigns every season poster in a single batched
// PresignImageURLsWithExpiry call for the whole collection instead of one
// singular call per season.
func (s *directContentService) presignSeasons(ctx context.Context, seasons []upstreamSeason) {
	if s.detailSvc == nil || len(seasons) == 0 {
		return
	}
	posterURLs := s.detailSvc.PresignImageURLsWithExpiry(ctx, collectImagePaths(seasons, func(se upstreamSeason) string { return se.PosterURL }), "poster", compatCardImageSize)
	for i := range seasons {
		seasons[i].PosterURL = resolvedListImageURL(posterURLs, seasons[i].PosterURL)
	}
}

// presignEpisodes presigns every episode still in a single batched
// PresignImageURLsWithExpiry call for the whole collection instead of one
// singular call per episode.
func (s *directContentService) presignEpisodes(ctx context.Context, episodes []upstreamEpisode) {
	if s.detailSvc == nil || len(episodes) == 0 {
		return
	}
	stillURLs := s.detailSvc.PresignImageURLsWithExpiry(ctx, collectImagePaths(episodes, func(ep upstreamEpisode) string { return ep.StillURL }), "still", compatCardImageSize)
	for i := range episodes {
		episodes[i].StillURL = resolvedListImageURL(stillURLs, episodes[i].StillURL)
	}
}

// --- Model-to-upstream mapping helpers ---

func mediaItemToListItem(mi *models.MediaItem) upstreamListItem {
	item := upstreamListItem{
		ContentID:        mi.ContentID,
		Type:             mi.Type,
		Title:            mi.Title,
		SortTitle:        mi.SortTitle,
		OriginalLanguage: mi.OriginalLanguage,
		Year:             mi.Year,
		Genres:           mi.Genres,
		ContentRating:    mi.ContentRating,
		Status:           mi.Status,
		RatingIMDB:       mi.RatingIMDB,
		RatingTMDB:       mi.RatingTMDB,
		RatingRTCritic:   mi.RatingRTCritic,
		ImdbID:           mi.ImdbID,
		TmdbID:           mi.TmdbID,
		TvdbID:           mi.TvdbID,
		Overview:         mi.Overview,
		Tagline:          mi.Tagline,
		PosterURL:        mi.PosterPath,
		BackdropURL:      mi.BackdropPath,
		LogoURL:          mi.LogoPath,
		PosterPath:       mi.PosterPath,
		BackdropPath:     mi.BackdropPath,
		LogoPath:         mi.LogoPath,
		BannerPath:       mi.BannerPath,
		ThumbPath:        mi.ThumbPath,
		ClearArtPath:     mi.ClearArtPath,
		DiscPath:         mi.DiscPath,
		UpdatedAt:        mi.UpdatedAt,
		Runtime:          mi.Runtime,
		SeasonCount:      mi.SeasonCount,
		Studios:          mi.Studios,
		Countries:        mi.Countries,
	}
	if premiereDate := compatPremiereDateString(mi.ReleaseDate, mi.FirstAirDate); premiereDate != "" {
		item.AirDate = premiereDate
	}
	return item
}

// sortCompatVersions puts the widest version first. applyListFileFields picks
// the same first version in SQL (widest first track, ties in file id order);
// keep the two orders in step. For a multipart item, openResumedPart can then
// list the resumed part first.
func sortCompatVersions(versions []catalog.FileVersion, idTieBreak bool) {
	sort.SliceStable(versions, func(i, j int) bool {
		wi, wj := compatPrimaryVideoTrack(versions[i]).Width, compatPrimaryVideoTrack(versions[j]).Width
		if wi != wj {
			return wi > wj
		}
		return idTieBreak && versions[i].FileID < versions[j].FileID
	})
}

func itemDetailToUpstream(d *catalog.ItemDetail) upstreamItemDetail {
	versions := append([]catalog.FileVersion(nil), d.Versions...)
	// The catalog ranks movie, episode and extra versions best first, so those
	// break ties by file id here. Other types arrive in their builder's order
	// (an audiobook's or ebook's parts in sequence), which ties keep.
	sortCompatVersions(versions, d.Type == compatMovieType || d.Type == compatEpisodeType || d.Type == "extra")
	detail := upstreamItemDetail{
		ContentID:        d.ContentID,
		Type:             d.Type,
		Title:            d.Title,
		SortTitle:        d.SortTitle,
		OriginalTitle:    d.OriginalTitle,
		OriginalLanguage: d.OriginalLanguage,
		Year:             d.Year,
		Overview:         d.Overview,
		Tagline:          d.Tagline,
		Runtime:          d.Runtime,
		ContentRating:    d.ContentRating,
		Genres:           d.Genres,
		RatingIMDB:       d.RatingIMDB,
		RatingTMDB:       d.RatingTMDB,
		RatingRTCritic:   d.RatingRTCritic,
		ImdbID:           d.ImdbID,
		TmdbID:           d.TmdbID,
		TvdbID:           d.TvdbID,
		PosterURL:        d.PosterURL,
		BackdropURL:      d.BackdropURL,
		LogoURL:          d.LogoURL,
		BannerURL:        d.BannerURL,
		ThumbURL:         d.ThumbURL,
		ClearArtURL:      d.ClearArtURL,
		DiscURL:          d.DiscURL,
		BackdropURLs:     d.BackdropURLs,
		Studios:          d.Studios,
		Countries:        d.Countries,
		SeasonCount:      d.SeasonCount,
		SeriesID:         d.SeriesID,
		SeriesTitle:      d.SeriesTitle,
		SeasonNumber:     d.SeasonNumber,
		EpisodeNumber:    d.EpisodeNumber,
		EpisodeCount:     d.EpisodeCount,
		AirDate:          compatPremiereDatePtr(d.ReleaseDate, d.FirstAirDate, d.AirDate),
		IsSpecials:       d.IsSpecials,
		UserData:         d.SeasonUserData,
		Versions:         versions,
		Cast:             d.Cast,
		Crew:             d.Crew,
		Videos:           d.Videos,
		Extras:           d.Extras,
		// Cached artwork paths that seed the image tags.
		BannerPath:         d.BannerPath,
		ThumbPath:          d.ThumbPath,
		ClearArtPath:       d.ClearArtPath,
		DiscPath:           d.DiscPath,
		ExtraBackdropPaths: d.ExtraBackdropPaths,
		// The stored paths seed the image tags: every kind of detail carries
		// the path of each image it shows, so its tags equal the list rows'.
		PosterPath:   d.PosterPath,
		BackdropPath: d.BackdropPath,
		LogoPath:     d.LogoPath,
		UpdatedAt:    d.UpdatedAt,

		SeriesPosterURL:  d.SeriesPosterURL,
		SeriesPosterPath: d.SeriesPosterPath,
		SeriesLogoPath:   d.SeriesLogoPath,
		SeriesThumbPath:  d.SeriesThumbPath,
	}
	// The schema doesn't hold an episode's season to its own series. Another
	// series' season may be one the viewer can't open.
	if d.Season != nil && d.Season.SeriesID == d.SeriesID {
		detail.Season = &upstreamSeason{
			ContentID:    d.Season.ContentID,
			SeasonNumber: d.Season.SeasonNumber,
			Title:        d.Season.Title,
			PosterPath:   d.Season.PosterPath,
		}
	}
	if detail.Genres == nil {
		detail.Genres = []string{}
	}
	if detail.Studios == nil {
		detail.Studios = []string{}
	}
	if detail.Countries == nil {
		detail.Countries = []string{}
	}
	if detail.Versions == nil {
		detail.Versions = []catalog.FileVersion{}
	}
	if detail.Cast == nil {
		detail.Cast = []catalog.CastCredit{}
	}
	if detail.Crew == nil {
		detail.Crew = []catalog.CrewCredit{}
	}
	detail.SubtitleLanguage = d.EffectiveSubtitleLanguage
	detail.SubtitleMode = d.EffectiveSubtitleMode
	detail.SubtitleModeSet = d.HasEffectiveSubtitleMode
	// playback.show_forced_subtitles defaults to true.
	detail.ShowForcedSubtitles = !d.HasEffectiveShowForcedSubtitles || d.EffectiveShowForcedSubtitles
	detail.SubtitleTrackSignature = d.EffectiveSubtitleTrackSignature
	return detail
}

func compatPremiereDateString(dates ...*string) string {
	for _, date := range dates {
		if date == nil {
			continue
		}
		if normalized := strings.TrimSpace(*date); normalized != "" {
			return normalized
		}
	}
	return ""
}

func compatPremiereDatePtr(dates ...*string) *string {
	if date := compatPremiereDateString(dates...); date != "" {
		return &date
	}
	return nil
}

func modelSeasonToUpstream(s *models.Season, episodeCount int) upstreamSeason {
	us := upstreamSeason{
		ContentID:    s.ContentID,
		SeasonNumber: s.SeasonNumber,
		Title:        s.Title,
		Overview:     s.Overview,
		EpisodeCount: episodeCount,
		PosterURL:    s.PosterPath,
		PosterPath:   s.PosterPath,
		IsSpecials:   s.SeasonNumber == 0,
	}
	if s.AirDate != nil {
		us.AirDate = s.AirDate.Format(time.DateOnly)
	}
	return us
}

// syntheticSeason creates an upstreamSeason from episode aggregation when no
// row exists in the seasons table for the given series/season number.
func syntheticSeason(seriesID string, seasonNumber, episodeCount int) upstreamSeason {
	title := fmt.Sprintf("Season %d", seasonNumber)
	if seasonNumber == 0 {
		title = "Specials"
	}
	return upstreamSeason{
		ContentID:    fmt.Sprintf("%s-S%02d", seriesID, seasonNumber),
		SeasonNumber: seasonNumber,
		Title:        title,
		EpisodeCount: episodeCount,
		IsSpecials:   seasonNumber == 0,
	}
}

func modelEpisodeToUpstream(ep *models.Episode, seriesID string) upstreamEpisode {
	ue := upstreamEpisode{
		ContentID:     ep.ContentID,
		SeasonNumber:  ep.SeasonNumber,
		EpisodeNumber: ep.EpisodeNumber,
		Title:         ep.Title,
		Overview:      ep.Overview,
		Runtime:       ep.Runtime,
		ImdbID:        ep.ImdbID,
		TmdbID:        ep.TmdbID,
		TvdbID:        ep.TvdbID,
		StillURL:      ep.StillPath,
		StillPath:     ep.StillPath,
		SeriesID:      seriesID,
		SeasonID:      ep.SeasonID,
	}
	if ep.AirDate != nil {
		ue.AirDate = ep.AirDate.Format(time.DateOnly)
	}
	return ue
}

// wrapCatalogError converts catalog-level errors to compat HTTPError.
func wrapCatalogError(err error) error {
	if err == nil {
		return nil
	}
	errMsg := err.Error()
	if strings.Contains(errMsg, "not found") || strings.Contains(errMsg, "not playable") {
		return &HTTPError{StatusCode: 404, Message: errMsg}
	}
	return err
}

func parseFloatParam(raw string) float64 {
	value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || value < 0 {
		return 0
	}
	return value
}

func splitNonemptyGenres(raw string) []string {
	var out []string
	for value := range strings.SplitSeq(raw, "|") {
		if value = strings.TrimSpace(value); value != "" {
			out = append(out, value)
		}
	}
	return out
}
func parseBrowseYears(raw string) []int {
	var out []int
	for value := range strings.SplitSeq(raw, ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && n > 0 {
			out = append(out, n)
		}
	}
	return out
}

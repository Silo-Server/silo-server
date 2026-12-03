package jellycompat

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/text/language"
	"golang.org/x/text/language/display"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/recommendations"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/settingsresolve"
	"github.com/Silo-Server/silo-server/internal/subtitles"
	"github.com/Silo-Server/silo-server/internal/themedelivery"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// ItemsHandler serves Jellyfin browse/search/item endpoints.
type ItemsHandler struct {
	storeProvider    userstore.UserStoreProvider
	adminDefaults    settingsresolve.ServerSettings
	themeSongs       themeSongStore
	themeRouter      *themedelivery.Router
	themeFFmpegPath  func() string
	content          ContentService
	userData         UserDataService
	codec            *ResourceIDCodec
	mapper           *mapper
	images           *ImageCache
	nextUpRepo       *catalog.NextUpRepository
	browseRepo       *catalog.BrowseRepository
	personRepo       itemPersonRepository
	detailSvc        *catalog.DetailService
	durationSrc      probedDurationSource
	itemRepo         itemRepoForBatchLoader
	episodeRepo      episodeRepoForBatchLoader
	catalogUserState bool
	seasonRepo       imageSeasonRepository
	accessFilter     AccessFilterResolver
	subtitleRepo     subtitles.Repository
	recommender      recommendations.Recommender
	// collections is optional; when set, library collections are exposed as
	// Jellyfin BoxSets. posterPresigner/presignTTL resolve their artwork keys.
	collections collectionSource
	// collectionPosters is optional; when set, BoxSets show each viewer the
	// collage of the members it can access. Without it, only uploaded and
	// template posters are shown.
	collectionPosters CollectionPosterResolver
	// queryExecutor is optional; when set, smart (live-query) collections
	// resolve their BoxSet children at read time instead of from stored items.
	queryExecutor   smartCollectionQueryExecutor
	posterPresigner LibraryPosterPresigner
	presignTTL      time.Duration
	// FileResolver reloads an authorized version before optional marker population.
	FileResolver     FilePathResolver
	MarkerPopulation MarkerPopulationService
	// sectionsFetcher is optional; when set, the Continue Watching (Resume) path
	// is served through the capped native continue-watching fetcher instead of an
	// unbounded progress scan. It is the section subsystem's read-time fetcher and
	// is independent of any virtual-library/hub-section exposure.
	sectionsFetcher *sections.Fetcher
	// realtimeMonitoring reads the live server-wide
	// scanner.realtime_monitoring switch. Nil counts as on, the default.
	realtimeMonitoring func() bool
}

type MarkerPopulationService interface {
	Populate(ctx context.Context, file *models.MediaFile) (*models.MediaFile, bool, error)
}

// NewItemsHandler creates a new items handler.
func NewItemsHandler(content ContentService, userData UserDataService, codec *ResourceIDCodec, cfg *config.Config, images *ImageCache, nextUpRepo *catalog.NextUpRepository, browseRepo *catalog.BrowseRepository, personRepo *catalog.PersonRepository, detailSvc *catalog.DetailService, itemRepo *catalog.ItemRepository, episodeRepo *catalog.EpisodeRepository, seasonRepo *catalog.SeasonRepository, accessFilter AccessFilterResolver, subtitleRepo subtitles.Repository) *ItemsHandler {
	h := &ItemsHandler{
		content:      content,
		userData:     userData,
		codec:        codec,
		mapper:       newMapper(codec, cfg),
		images:       images,
		nextUpRepo:   nextUpRepo,
		browseRepo:   browseRepo,
		detailSvc:    detailSvc,
		durationSrc:  detailSvc,
		itemRepo:     itemRepo,
		accessFilter: accessFilter,
		subtitleRepo: subtitleRepo,
	}
	// Assign through the typed pointer only when present so the interface field
	// stays a true nil (a typed nil would defeat the nil check in
	// handleSeasonEpisodeChildren and panic on GetByID).
	if seasonRepo != nil {
		h.seasonRepo = seasonRepo
	}
	if episodeRepo != nil {
		h.episodeRepo = episodeRepo
	}
	if personRepo != nil {
		h.personRepo = personRepo
	}
	return h
}

// itemPersonRepository is what GET /Items/{id} needs to answer a person.
type itemPersonRepository interface {
	GetVisible(ctx context.Context, id int64, filter catalog.AccessFilter) (*models.Person, error)
	EnsureAccessible(ctx context.Context, id int64, filter catalog.AccessFilter) error
	CountItemsByType(ctx context.Context, personID int64) (map[string]int, error)
}

// HandleViews serves GET /Users/{userId}/Views.
func (h *ItemsHandler) HandleViews(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}
	if userID := firstNonEmpty(chi.URLParam(r, "userId"), r.URL.Query().Get("userId")); userID != "" && !validatePseudoUser(w, userID, session) {
		return
	}

	h.handleViewsResponse(w, r, session)
}

// handleViewsResponse returns the user's library views as CollectionFolder items.
func (h *ItemsHandler) handleViewsResponse(w http.ResponseWriter, r *http.Request, session *Session) {
	items, err := h.userViews(r.Context(), session)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	applyItemsResponseOptions(items, h.parseItemsQuery(r))
	writeJSON(w, http.StatusOK, queryResultDTO{
		Items:            items,
		TotalRecordCount: len(items),
		StartIndex:       0,
	})
}

// userViews builds the session's library views as CollectionFolder items. The
// synthetic "Collections" view is prepended (first library) when the session
// can see at least one collection; see collectionsView/collectionsViewVisible.
// The profile's view order then applies; see loadUserViewOrder.
func (h *ItemsHandler) userViews(ctx context.Context, session *Session) ([]baseItemDTO, error) {
	libraries, err := h.content.ListUserLibraries(ctx, session)
	if err != nil {
		return nil, err
	}

	items := make([]baseItemDTO, 0, len(libraries)+1)
	if h.collectionsViewVisible(ctx, libraries) {
		items = append(items, h.collectionsView())
	}
	var order userViewOrder
	if len(libraries)+len(items) > 1 {
		order = h.loadUserViewOrder(ctx, session)
		sortByPreferredOrder(libraries, order.libraryOrder, func(library upstreamUserLibrary) string { return strconv.Itoa(library.ID) })
	}
	items = append(items, h.libraryViews(libraries)...)
	sortByPreferredOrder(items, order.orderedViews, func(item baseItemDTO) string { return item.ID })
	return items, nil
}

// libraryViews maps libraries to their CollectionFolder items, remembering
// each library's artwork for the image routes.
func (h *ItemsHandler) libraryViews(libraries []upstreamUserLibrary) []baseItemDTO {
	items := make([]baseItemDTO, 0, len(libraries))
	for _, library := range libraries {
		dto := h.mapper.viewFromLibrary(library)
		h.rememberLibraryImages(library, dto.ID)
		items = append(items, dto)
	}
	return items
}

// HandleItems serves GET /Items.
func (h *ItemsHandler) HandleItems(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}

	if userID := firstNonEmpty(chi.URLParam(r, "userId"), chi.URLParam(r, "id")); userID != "" && !validatePseudoUser(w, userID, session) {
		return
	}

	query := h.parseItemsQuery(r)
	if query.matchesNothing() {
		// A genre, person, studio, or item filter whose IDs name nothing
		// matches nothing, rather than falling back to an unfiltered browse
		// or the Collections view's BoxSet list.
		writeJSON(w, http.StatusOK, emptyQueryResult(query.startIndex))
		return
	}

	// Browsing the synthetic Collections view lists its BoxSets. The view ID is
	// a fixed Jellyfin sentinel (not a codec-encoded ID), so it is matched here
	// at the router rather than decoded in parseItemsQuery. With no
	// parentLibraryID set, handleBoxSetsList lists every visible collection
	// across libraries.
	if isCollectionsViewID(newCaseInsensitiveQuery(r.URL.Query()).Get("ParentId")) {
		// The view's only children are BoxSets. Clients commonly omit
		// IncludeItemTypes when browsing a library by ParentId, so an absent
		// filter still lists BoxSets; but an explicit filter that excludes
		// BoxSet (e.g. IncludeItemTypes=Movie) has no direct children here and
		// returns empty rather than the BoxSet list.
		if query.hasItemTypeFilter && !query.wantsBoxSets {
			writeJSON(w, http.StatusOK, emptyQueryResult(query.startIndex))
			return
		}
		h.handleBoxSetsList(w, r, session, query)
		return
	}

	switch {
	case len(query.specificIDs) > 0 || len(query.specificCollectionIDs) > 0 || idsRequestCollectionsView(r):
		h.handleSpecificItems(w, r, session, query)
	case query.parentCollectionID != "":
		h.handleBoxSetChildren(w, r, session, query)
	case query.hasItemTypeFilter && len(query.itemTypes) == 0:
		// Every requested type is one catalog browse cannot serve. BoxSet has
		// its own listing (unless a user-state filter applies — collections
		// carry no favorite/played state, so those return empty, matching the
		// pre-existing favorites guard); CollectionFolder means the library
		// views; anything else (Playlist, MusicAlbum, ...) is empty.
		hasUserStateFilter := query.isFavorite || query.isResumable || query.isPlayed != nil
		switch {
		case query.wantsBoxSets && !hasUserStateFilter:
			h.handleBoxSetsList(w, r, session, query)
		case query.wantsViews && !hasUserStateFilter && query.searchTerm == "":
			h.handleViewsResponse(w, r, session)
		default:
			writeJSON(w, http.StatusOK, emptyQueryResult(query.startIndex))
		}
	case query.parentSeasonID != "":
		h.handleSeasonEpisodeChildren(w, r, session, query)
	case query.parentItemID != "":
		h.handleItemParentChildren(w, r, session, query)
	case query.hasIntersectingFilters():
		h.handleBrowseItems(w, r, session, query)
	case query.isResumable:
		h.handleResumeResponse(w, r, session, query)
	case h.browsesPlayedListByCatalog(query):
		// The played list reads progress rows, which carry no catalog fields
		// to sort by; the catalog browse applies IsPlayed and sorts.
		h.handleBrowseItems(w, r, session, query)
	case query.isPlayed != nil && *query.isPlayed:
		h.handlePlayedItems(w, r, session, query)
	case query.isPlayed != nil:
		h.handleBrowseItems(w, r, session, query)
	case query.searchTerm != "":
		h.handleSearchItems(w, r, session, query)
	case query.isFavorite:
		h.handleFavoriteItems(w, r, session, query)
	case query.listsUserRootViews():
		// No ParentId and no filter: return top-level library views.
		// Jellyfin clients (e.g. Findroid "My Media") call GET /Items?userId=...
		// and expect CollectionFolder items representing the user's libraries.
		// Any Jellyfin 12 HasFilters parameter makes the request a recursive
		// search instead, even one Silo cannot apply.
		h.handleViewsResponse(w, r, session)
	default:
		h.handleBrowseItems(w, r, session, query)
	}
}

// emptyQueryResult is the canonical empty /Items page.
func emptyQueryResult(startIndex int) queryResultDTO {
	return queryResultDTO{
		Items:            []baseItemDTO{},
		TotalRecordCount: 0,
		StartIndex:       startIndex,
	}
}

// handleItemParentChildren serves GET /Items?ParentId={seriesId}. A series parent
// lists the series' seasons by default (and for an explicit IncludeItemTypes=Season);
// IncludeItemTypes=Episode lists every episode of the series instead. A type filter
// a series parent cannot satisfy (e.g. Movie) returns an empty page rather than a
// wrong-typed seasons listing. Movie/other item parents have no seasons, so the
// default path's ListSeasons yields an empty set and writes an empty page.
func (h *ItemsHandler) handleItemParentChildren(w http.ResponseWriter, r *http.Request, session *Session, query itemsQuery) {
	switch {
	case itemTypesContain(query.itemTypes, "episode") && !query.allowsVideo():
		// Episodes are video; MediaTypes=Audio and the like select none.
		writeJSON(w, http.StatusOK, emptyQueryResult(query.startIndex))
	case itemTypesContain(query.itemTypes, "episode"):
		h.writeSeriesEpisodesResponse(w, r, session, query, query.parentItemID, "", true)
	case !query.hasItemTypeFilter || itemTypesContain(query.itemTypes, "season"):
		h.handleSeasonChildItems(w, r, session, query)
	default:
		writeJSON(w, http.StatusOK, emptyQueryResult(query.startIndex))
	}
}

// handleSeasonEpisodeChildren serves GET /Items?ParentId={seasonId} by listing the
// episodes of that season. The season is resolved to its owning series so the
// shared episode-listing path (also used by /Shows/{id}/Episodes) can be reused.
func (h *ItemsHandler) handleSeasonEpisodeChildren(w http.ResponseWriter, r *http.Request, session *Session, query itemsQuery) {
	// A season's only children are its episodes; a type filter that excludes
	// Episode (e.g. IncludeItemTypes=Movie) or a MediaTypes filter that
	// excludes Video yields nothing, mirroring the series-parent path's
	// handling of unsatisfiable filters.
	if (query.hasItemTypeFilter && !itemTypesContain(query.itemTypes, "episode")) || !query.allowsVideo() {
		writeJSON(w, http.StatusOK, emptyQueryResult(query.startIndex))
		return
	}
	if h.seasonRepo == nil {
		writeJSON(w, http.StatusOK, emptyQueryResult(query.startIndex))
		return
	}
	season, err := h.seasonRepo.GetByID(r.Context(), query.parentSeasonID)
	if err != nil || season == nil {
		writeJSON(w, http.StatusOK, emptyQueryResult(query.startIndex))
		return
	}
	h.writeSeriesEpisodesResponse(w, r, session, query, season.SeriesID, query.parentSeasonID, true)
}

// itemTypesContain reports whether the mapped IncludeItemTypes contain target.
func itemTypesContain(itemTypes []string, target string) bool {
	for _, itemType := range itemTypes {
		if itemType == target {
			return true
		}
	}
	return false
}

func searchItemTypesForQuery(query itemsQuery) []string {
	itemTypes := append([]string(nil), query.itemTypes...)
	if query.mediaTypesExplicit && !query.mediaTypesSet["video"] {
		return []string{compatNoMatchType}
	}
	if query.hasItemTypeFilter && len(itemTypes) == 0 {
		return []string{compatNoMatchType}
	}
	return itemTypes
}

// HandleItem serves GET /Items/{id}.
func (h *ItemsHandler) HandleItem(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}
	if userID := chi.URLParam(r, "userId"); userID != "" && !validatePseudoUser(w, userID, session) {
		return
	}

	rawID := chi.URLParam(r, "id")
	if themeID, err := h.codec.DecodeIntID(EncodedIDThemeSong, rawID); err == nil {
		h.handleThemeItem(w, r, session, themeID)
		return
	}

	// The synthetic Collections view is a fixed sentinel ID, not a codec-encoded
	// one; clients fetch the CollectionFolder by ID (e.g. Infuse) before browsing
	// its children, so resolve it before the codec decode attempts.
	if isCollectionsViewID(rawID) {
		writeJSON(w, http.StatusOK, h.collectionsView())
		return
	}

	// Handle library IDs — clients like Infuse request /Items/{id} for
	// CollectionFolder items using the library UUID from /UserViews.
	if libraryID, err := h.codec.DecodeIntID(EncodedIDLibrary, rawID); err == nil {
		h.handleLibraryItem(w, r, session, int(libraryID))
		return
	}

	if collectionID, err := h.codec.DecodeStringID(EncodedIDCollection, rawID); err == nil {
		h.handleBoxSetItem(w, r, session, collectionID)
		return
	}

	if fileID, err := h.codec.DecodeIntID(EncodedIDMediaSource, rawID); err == nil {
		contentID, err := h.codec.ResolveMediaSourceOwner(r.Context(), fileID)
		if err != nil {
			writeItemIDError(w, r, err)
			return
		}
		rawID = h.codec.EncodeStringID(EncodedIDItem, contentID)
	}

	if personID, err := h.codec.DecodeIntID(EncodedIDPerson, rawID); err == nil {
		h.handlePersonItem(w, r, session, rawID, personID)
		return
	}

	contentID, err := decodeContentID(h.codec, rawID)
	if err != nil {
		writeError(w, http.StatusNotFound, "NotFound", "Item not found")
		return
	}

	detail, err := h.content.GetItemDetail(r.Context(), session, contentID, nil)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	h.rememberDetailImages(*detail)

	favorites, progress, err := resolveUserStateForContentIDs(r.Context(), session, h.userData, []string{detail.ContentID})
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	dto := h.mapper.itemFromDetail(*detail, favorites[detail.ContentID], progress[detail.ContentID])
	h.populateDetailSubtitles(r.Context(), detail, &dto, savedCompatSubtitleMode(r.Context(), h.storeProvider, session))
	if strings.EqualFold(detail.Type, "series") {
		if seasons, seasonErr := h.content.ListSeasons(r.Context(), session, detail.ContentID, nil); seasonErr == nil {
			browsableSeasons := filterBrowsableSeasons(seasons)
			dto.ChildCount = len(browsableSeasons)
			dto.RecursiveItemCount = len(browsableSeasons)
			dto.SeasonCount = len(browsableSeasons)
		}
	}
	if strings.EqualFold(detail.Type, "episode") && detail.SeriesID != "" {
		seriesImgCache := make(map[string]seriesImageSet)
		h.enrichEpisodeSeriesImages(r.Context(), session, &dto, detail.SeriesID, seriesImgCache)
		if detail.SeasonNumber != nil {
			season, seasonErr := h.content.GetSeason(r.Context(), session, detail.SeriesID, *detail.SeasonNumber, nil)
			if seasonErr == nil && season != nil {
				dto.SeasonID = h.codec.EncodeStringID(EncodedIDSeason, season.ContentID)
				dto.SeasonName = season.Title
				dto.ParentID = dto.SeasonID
				h.rememberSeasonImages([]upstreamSeason{*season}, "")
				h.mapper.applySeasonPrimaryImage(&dto, seriesImageSet{
					ContentID:       season.ContentID,
					PosterURL:       season.PosterURL,
					PosterPath:      season.PosterPath,
					PosterThumbhash: season.PosterThumbhash,
					UpdatedAt:       season.UpdatedAt,
				})
			}
		}
	}
	writeJSON(w, http.StatusOK, dto)
}

func (h *ItemsHandler) populateDetailSubtitles(ctx context.Context, detail *upstreamItemDetail, dto *baseItemDTO, savedMode string) {
	if h == nil || dto == nil || len(dto.MediaSources) == 0 || len(detail.Versions) == 0 {
		return
	}

	routeItemID := h.codec.EncodeStringID(EncodedIDItem, detail.ContentID)
	appendedAny := false

	for i, version := range detail.Versions {
		if i >= len(dto.MediaSources) {
			break
		}
		var downloaded []subtitles.DownloadedSubtitle
		if h.subtitleRepo != nil {
			var err error
			downloaded, err = h.subtitleRepo.ListDownloadedSubtitles(ctx, version.FileID)
			if err != nil {
				downloaded = nil
			}
		}
		dto.MediaSources[i].DefaultSubtitleStreamIndex = compatDetailSubtitleStreamIndex(detail, version, downloaded, savedMode, dto.MediaSources[i].DefaultAudioStreamIndex)

		sourceID := h.codec.EncodeIntID(EncodedIDMediaSource, int64(version.FileID))
		baseIndex := nextDownloadedSubtitleIndex(version)
		for j, dl := range downloaded {
			streamIndex := baseIndex + j
			format := subtitleRouteFormat(string(dl.Format))
			displayTitle := downloadedSubtitleDisplayTitle(dl)
			stream := mediaStreamDTO{
				Index:                  streamIndex,
				Type:                   "Subtitle",
				Codec:                  string(dl.Format),
				Language:               dl.Language,
				LocalizedLanguage:      compatLocalizedLanguage(dl.Language),
				DisplayTitle:           displayTitle,
				Title:                  displayTitle,
				IsDefault:              false,
				IsExternal:             true,
				IsForced:               false,
				IsHearingImpaired:      dl.HearingImpaired,
				IsTextSubtitleStream:   true,
				SupportsExternalStream: true,
				DeliveryURL:            storedSubtitleDeliveryURL(routeItemID, sourceID, streamIndex, format, "", dl.ID),
				DeliveryMethod:         "External",
				Path:                   subtitleStreamPath(routeItemID, sourceID, streamIndex, format),
				IsExternalURL:          boolPtr(false),
			}
			dto.MediaSources[i].MediaStreams = append(dto.MediaSources[i].MediaStreams, stream)
			dto.MediaStreams = append(dto.MediaStreams, stream)
			appendedAny = true
		}
	}

	if appendedAny {
		dto.HasSubtitles = true
	}
}

// handlePersonItem serves GET /Items/{id} when the ID decodes as a person.
func (h *ItemsHandler) handlePersonItem(w http.ResponseWriter, r *http.Request, session *Session, routeID string, personID int64) {
	if h.personRepo == nil {
		writeError(w, http.StatusNotFound, "NotFound", "Item not found")
		return
	}

	// A person whose credits are all on titles the viewer cannot see reads as
	// unknown, matching native person detail.
	access := h.resolveAccessFilter(r.Context(), session)
	person, err := h.personRepo.GetVisible(r.Context(), personID, access)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "NotFound", "Person not found")
		} else {
			writeCompatUpstreamError(w, err)
		}
		return
	}

	var photoURL string
	if h.detailSvc != nil && person.PhotoPath != "" {
		photoURL = compatPresignImage(h.detailSvc, r.Context(), person.PhotoPath, "poster", compatCardImageSize)
	}

	dto := baseItemDTO{
		ID:       routeID,
		Name:     person.Name,
		Type:     "Person",
		ServerID: h.mapper.serverID,
		SortName: firstNonEmpty(person.SortName, person.Name),
		Overview: person.Bio,
	}

	if person.BirthDate != nil {
		dto.PremiereDate = person.BirthDate.Format(time.RFC3339)
	}

	providerIDs := providerIDMap(person.ImdbID, person.TmdbID, person.TvdbID)
	var externalURLs []map[string]any
	if person.TmdbID != "" {
		externalURLs = append(externalURLs, map[string]any{
			"Name": "TMDB",
			"Url":  "https://www.themoviedb.org/person/" + person.TmdbID,
		})
	}
	if person.ImdbID != "" {
		externalURLs = append(externalURLs, map[string]any{
			"Name": "IMDb",
			"Url":  "https://www.imdb.com/name/" + person.ImdbID,
		})
	}
	if person.TvdbID != "" {
		externalURLs = append(externalURLs, map[string]any{
			"Name": "TheTVDB",
			"Url":  "https://www.thetvdb.com/people/" + person.TvdbID,
		})
	}
	if len(providerIDs) > 0 {
		dto.ProviderIDs = providerIDs
	}
	if len(externalURLs) > 0 {
		dto.ExternalURLs = externalURLs
	}
	if person.Birthplace != "" {
		dto.ProductionLocations = []string{person.Birthplace}
	}

	if photoURL != "" {
		// The signed tag authorizes anonymous image GETs, so mint it only for a
		// viewer with a visible credit; the image route refuses everyone else.
		err := h.personRepo.EnsureAccessible(r.Context(), personID, access)
		switch {
		case err == nil:
			dto.ImageTags = map[string]string{compatImagePrimary: personPrimaryImageTag(h.mapper.imageTagSigner, routeID, person.PhotoPath, person.PhotoThumbhash)}
			ratio := 2.0 / 3.0
			dto.PrimaryImageAspectRatio = &ratio
		case !errors.Is(err, pgx.ErrNoRows):
			writeCompatUpstreamError(w, err)
			return
		}
	}

	dto.UserData = &itemUserDataDTO{
		Key:    routeID,
		ItemID: routeID,
	}
	dto.People = []personDTO{}
	dto.Genres = []string{}
	dto.Tags = []string{}
	dto.LockedFields = []string{}
	dto.BackdropImageTags = []string{}

	if counts, err := h.personRepo.CountItemsByType(r.Context(), personID); err != nil {
		slog.WarnContext(r.Context(), "failed to load filmography counts", "component", "jellycompat", "person_id", personID, "error", err)
	} else {
		dto.MovieCount = counts["movie"]
		dto.SeriesCount = counts["series"]
		dto.EpisodeCount = counts["episode"]
	}

	writeJSON(w, http.StatusOK, dto)
}

// HandleSimilar serves GET /Items/{id}/Similar, /Movies/{id}/Similar, /Shows/{id}/Similar.
func (h *ItemsHandler) HandleSimilar(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}

	rawID := chi.URLParam(r, "id")
	contentID, err := h.codec.DecodeStringID(EncodedIDItem, rawID)
	if err != nil {
		writeJSON(w, http.StatusOK, queryResultDTO{Items: []baseItemDTO{}, TotalRecordCount: 0})
		return
	}

	qp := newCaseInsensitiveQuery(r.URL.Query())
	limit := 12
	if v := qp.Get("Limit"); v != "" {
		if n, parseErr := strconv.Atoi(v); parseErr == nil && n > 0 {
			limit = min(n, 24)
		}
	}

	// Tier 1: embedding-based recommendations, anchored only on an item the
	// viewer can see. A hidden anchor goes to the genre path, which answers
	// it as an unknown item, so the list cannot show what a hidden title
	// resembles.
	if h.recommender != nil && h.similarAnchorVisible(r.Context(), session, contentID) {
		scored, recErr := h.recommender.SimilarItems(r.Context(), session.StreamAppUserID, session.ProfileID, contentID, limit, h.resolveAccessFilter(r.Context(), session))
		if recErr != nil {
			slog.WarnContext(r.Context(), "jellycompat: similar items failed; falling back to genre", "component", "jellycompat",
				"user_id", session.StreamAppUserID, "profile_id", session.ProfileID, "content_id", contentID, "error", recErr)
		} else if len(scored) > 0 && h.writeSimilarFromScored(w, r, session, scored, limit) {
			return
		}
	}

	// Tier 2: genre-based fallback.
	h.writeSimilarFromGenre(w, r, session, contentID, limit)
}

// similarAnchorVisible reports whether the session's viewer can see the
// catalog item a Similar list is anchored on. A failed check counts as not
// visible.
func (h *ItemsHandler) similarAnchorVisible(ctx context.Context, session *Session, contentID string) bool {
	items, err := h.loadCompatItemsByContentIDs(ctx, session, []string{contentID}, nil)
	if err != nil {
		slog.WarnContext(ctx, "jellycompat: similar anchor access check failed", "component", "jellycompat",
			"user_id", session.StreamAppUserID, "profile_id", session.ProfileID, "content_id", contentID, "error", err)
		return false
	}
	for _, item := range items {
		if item.ContentID == contentID {
			return true
		}
	}
	return false
}

// writeSimilarFromScored converts recommender ScoredItem results into a Jellyfin query result.
// It returns false when all scored candidates are filtered out so the caller can
// fall back to the genre-based browse path.
func (h *ItemsHandler) writeSimilarFromScored(w http.ResponseWriter, r *http.Request, session *Session, scored []recommendations.ScoredItem, limit int) bool {
	contentIDs := make([]string, 0, len(scored))
	for _, s := range scored {
		contentIDs = append(contentIDs, s.MediaItemID)
	}

	itemsByID, err := h.fetchCompatItemsByContentIDs(r.Context(), session, contentIDs, nil)
	if err != nil {
		slog.WarnContext(r.Context(), "jellycompat: similar items lookup failed", "component", "jellycompat",
			"user_id", session.StreamAppUserID, "profile_id", session.ProfileID, "error", err)
		writeJSON(w, http.StatusOK, queryResultDTO{Items: []baseItemDTO{}, TotalRecordCount: 0})
		return true
	}

	favorites, progress, _ := resolveUserStateForContentIDs(r.Context(), session, h.userData, contentIDs)

	// Build DTOs preserving recommendation order.
	items := make([]baseItemDTO, 0, len(scored))
	listItems := make([]upstreamListItem, 0, len(scored))
	for _, s := range scored {
		li, ok := itemsByID[s.MediaItemID]
		if !ok {
			continue
		}
		dto := h.mapper.itemFromList(li, favorites[s.MediaItemID], progress[s.MediaItemID], nil)
		dto.MediaType = ""
		dto.LocationType = ""
		dto.VideoType = ""
		items = append(items, dto)
		listItems = append(listItems, li)
		if len(items) >= limit {
			break
		}
	}
	h.rememberListImages(listItems)

	if len(items) == 0 {
		return false
	}

	writeJSON(w, http.StatusOK, queryResultDTO{
		Items:            items,
		TotalRecordCount: len(items),
		StartIndex:       0,
	})
	return true
}

// writeSimilarFromGenre finds similar items by genre when the recommender is unavailable.
// similarGenreFallbackWindow is how many genre titles the Similar fallback
// first reads for a list of limit: three times the list and the anchor.
func similarGenreFallbackWindow(limit int) int {
	return 3*limit + 1
}

// similarGenreFallbackMaxRead bounds how deep the Similar fallback reads to
// fill its list past the profile's Not interested titles.
const similarGenreFallbackMaxRead = 400

// notInterestedLister is the optional part of UserDataService that reads a
// profile's Not interested marks. The direct service implements it.
type notInterestedLister interface {
	ListNotInterestedByMediaItems(ctx context.Context, session *Session, mediaItemIDs []string) (map[string]bool, error)
}

func (h *ItemsHandler) writeSimilarFromGenre(w http.ResponseWriter, r *http.Request, session *Session, contentID string, limit int) {
	empty := queryResultDTO{Items: []baseItemDTO{}, TotalRecordCount: 0}

	detail, err := h.content.GetItemDetail(r.Context(), session, contentID, nil)
	if err != nil || detail == nil {
		writeJSON(w, http.StatusOK, empty)
		return
	}

	genre := ""
	if len(detail.Genres) > 0 {
		genre = strings.TrimSpace(detail.Genres[0])
	}
	if genre == "" {
		writeJSON(w, http.StatusOK, empty)
		return
	}

	params := url.Values{}
	params.Set("type", detail.Type)
	params.Set("genre", genre)
	params.Set("sort", "rating_tmdb")
	params.Set("order", "desc")

	// The anchor and the profile's Not interested titles are dropped, so the
	// window starts deeper than the list and widens until the list fills,
	// the genre runs out, or similarGenreFallbackMaxRead titles were read.
	var items []baseItemDTO
	var listItems []upstreamListItem
	for window := similarGenreFallbackWindow(limit); ; window = min(window*4, similarGenreFallbackMaxRead) {
		params.Set("limit", strconv.Itoa(window))
		result, err := h.content.BrowseItems(r.Context(), session, params)
		if err != nil {
			writeJSON(w, http.StatusOK, empty)
			return
		}

		browseIDs := make([]string, len(result.Items))
		for i, li := range result.Items {
			browseIDs[i] = li.ContentID
		}
		// The list suggests titles, so the profile's Not interested marks
		// stay out, as they do from the recommender's list. A list whose
		// marks cannot be read is answered empty rather than showing them.
		var marked map[string]bool
		if lister, ok := h.userData.(notInterestedLister); ok {
			if marked, err = lister.ListNotInterestedByMediaItems(r.Context(), session, browseIDs); err != nil {
				slog.WarnContext(r.Context(), "jellycompat: similar fallback could not read Not interested marks", "component", "jellycompat",
					"user_id", session.StreamAppUserID, "profile_id", session.ProfileID, "content_id", contentID, "error", err)
				writeJSON(w, http.StatusOK, empty)
				return
			}
		}
		favorites, progress, _ := resolveUserStateForContentIDs(r.Context(), session, h.userData, browseIDs)

		items = make([]baseItemDTO, 0, limit)
		listItems = make([]upstreamListItem, 0, limit)
		for _, li := range result.Items {
			if li.ContentID == contentID || marked[li.ContentID] {
				continue
			}
			dto := h.mapper.itemFromList(li, favorites[li.ContentID], progress[li.ContentID], nil)
			dto.MediaType = ""
			dto.LocationType = ""
			dto.VideoType = ""
			items = append(items, dto)
			listItems = append(listItems, li)
			if len(items) >= limit {
				break
			}
		}
		if len(items) >= limit || len(result.Items) < window || window >= similarGenreFallbackMaxRead {
			break
		}
	}
	h.rememberListImages(listItems)

	writeJSON(w, http.StatusOK, queryResultDTO{
		Items:            items,
		TotalRecordCount: len(items),
		StartIndex:       0,
	})
}

// HandleItemStub serves stub responses for unimplemented sub-item endpoints
// like /Items/{id}/Intros and /Videos/{id}/AdditionalParts.
func (h *ItemsHandler) HandleItemStub(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}
	writeJSON(w, http.StatusOK, queryResultDTO{
		Items:            []baseItemDTO{},
		TotalRecordCount: 0,
		StartIndex:       0,
	})
}

// HandleThemeSongsStub serves an empty ThemeMediaResult for
// /Items/{id}/ThemeSongs. It cannot share HandleItemStub because this
// response shape additionally requires OwnerId (see themeMediaResultDTO).
func (h *ItemsHandler) HandleThemeSongsStub(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.validateThemeOwner(w, r); !ok {
		return
	}
	writeJSON(w, http.StatusOK, themeMediaResultDTO{
		Items:            []baseItemDTO{},
		TotalRecordCount: 0,
		StartIndex:       0,
		OwnerID:          chi.URLParam(r, "id"),
	})
}

// mediaSegmentDTO mirrors Jellyfin's MediaSegmentDto shape. Times are
// expressed in 100-nanosecond ticks (the convention shared with RunTimeTicks
// and chapter position fields).
type mediaSegmentDTO struct {
	Id         string `json:"Id"`
	ItemId     string `json:"ItemId"`
	Type       string `json:"Type"`
	StartTicks int64  `json:"StartTicks"`
	EndTicks   int64  `json:"EndTicks"`
}

// mediaSegmentsResultDTO is the paged envelope for /MediaSegments responses.
type mediaSegmentsResultDTO struct {
	Items            []mediaSegmentDTO `json:"Items"`
	TotalRecordCount int               `json:"TotalRecordCount"`
	StartIndex       int               `json:"StartIndex"`
}

// HandleMediaSegments returns the intro/credits/recap/preview ranges for an
// item as a Jellyfin MediaSegments payload. Used by Jellyfin clients
// (JellyCon, Findroid, Infuse) to render skip buttons.
func (h *ItemsHandler) HandleMediaSegments(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}
	raw := chiURLParam(r, "id")
	if raw == "" {
		writeError(w, http.StatusBadRequest, "BadRequest", "Missing item id")
		return
	}
	contentID, fileID, err := decodeItemOrMediaSourceID(r.Context(), h.codec, raw)
	if err != nil && !errors.Is(err, errMediaSourceOwnerNotFound) {
		writeItemIDError(w, r, err)
		return
	}
	if err != nil {
		slog.DebugContext(r.Context(), "jellycompat: media segments lookup with unresolvable id", "component", "jellycompat", "raw_id", raw, "error", err)
		writeJSON(w, http.StatusOK, mediaSegmentsResultDTO{Items: []mediaSegmentDTO{}})
		return
	}
	requestedFileID := int(fileID)

	detail, err := h.content.GetItemDetail(r.Context(), session, contentID, nil)
	if err != nil {
		slog.WarnContext(r.Context(), "jellycompat: media segments item lookup failed", "component", "jellycompat",
			"content_id", contentID,
			"error", err)
		writeJSON(w, http.StatusOK, mediaSegmentsResultDTO{Items: []mediaSegmentDTO{}})
		return
	}
	if detail == nil {
		writeJSON(w, http.StatusOK, mediaSegmentsResultDTO{Items: []mediaSegmentDTO{}})
		return
	}
	// Versions carry the same Intro/Credits/Recap/Preview that the native API
	// surfaces; the default-playback version owns the segments shown to clients.
	var version *catalog.FileVersion
	if requestedFileID > 0 {
		for i := range detail.Versions {
			if detail.Versions[i].FileID == requestedFileID {
				version = &detail.Versions[i]
				break
			}
		}
	}
	if requestedFileID == 0 {
		for i := range detail.Versions {
			if version == nil || (detail.Versions[i].FileID != 0 && version.FileID == 0) {
				version = &detail.Versions[i]
			}
		}
	}
	if version == nil {
		writeJSON(w, http.StatusOK, mediaSegmentsResultDTO{Items: []mediaSegmentDTO{}})
		return
	}
	if version.FileID > 0 && h.MarkerPopulation != nil && h.FileResolver != nil {
		lookupCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		file, err := h.FileResolver.GetByID(lookupCtx, version.FileID)
		if err == nil && file != nil {
			file, _, err = h.MarkerPopulation.Populate(lookupCtx, file)
			if file != nil {
				version.SetMarkers(file)
			}
		}
		if err != nil {
			slog.WarnContext(r.Context(), "jellycompat: marker lookup failed", "file_id", version.FileID, "error", err)
		}
	}

	segments := buildMediaSegmentDTOs(raw, version)
	writeJSON(w, http.StatusOK, mediaSegmentsResultDTO{
		Items:            segments,
		TotalRecordCount: len(segments),
		StartIndex:       0,
	})
}

// buildMediaSegmentDTOs keeps distinct occurrences as separate Jellyfin segments.
func buildMediaSegmentDTOs(itemUUID string, version *catalog.FileVersion) []mediaSegmentDTO {
	if version == nil {
		return nil
	}
	ranges := version.EffectiveMarkerSegments()
	// Jellyfin hangs its next-episode affordance on the Outro segment, so a
	// file with credits on both sides of a mid-credits scene exposes only the
	// end credits; with two Outro segments a Jellyfin client would open it at
	// the first. Jellyfin has no other credits type, so the earlier credits
	// occurrences are left out of this payload. The native API still serves
	// every occurrence through marker_segments.
	creditsIndex := endCreditsIndex(ranges, version.Duration)
	segments := make([]mediaSegmentDTO, 0, len(ranges))
	occurrences := map[string]int{}
	kinds := map[string]string{
		models.MarkerSegmentIntro:   "Intro",
		models.MarkerSegmentCredits: "Outro",
		models.MarkerSegmentRecap:   "Recap",
		models.MarkerSegmentPreview: "Preview",
	}
	for i, marker := range ranges {
		kind := kinds[marker.Kind]
		if kind == "" {
			continue
		}
		if marker.Kind == models.MarkerSegmentCredits && i != creditsIndex {
			continue
		}
		identity := kind
		if index := occurrences[kind]; index > 0 {
			identity = fmt.Sprintf("%s:%d", kind, index)
		}
		occurrences[kind]++
		segments = append(segments, mediaSegmentDTO{
			Id:         deriveSegmentID(itemUUID, identity),
			ItemId:     itemUUID,
			Type:       kind,
			StartTicks: secondsToTicks(marker.StartSeconds),
			EndTicks:   secondsToTicks(marker.EndSeconds),
		})
	}
	return segments
}

// endCreditsIndex returns the index in ranges of the end credits: the credits
// occurrence that starts last, skipping any that start at or past a known
// duration, since an Outro playback never reaches cannot fire. That is the
// occurrence the singular credits bounds name for rows written since they
// moved to the end credits (markers.BuildUpdatePayload), and it is the right
// one for older rows whose singular still names the first occurrence. It
// returns -1 when the version has no credits.
func endCreditsIndex(ranges []models.MarkerSegment, duration int) int {
	index := -1
	for i, marker := range ranges {
		if marker.Kind != models.MarkerSegmentCredits {
			continue
		}
		if duration > 0 && marker.StartSeconds >= float64(duration) {
			continue
		}
		// ranges arrive sorted by start, then end, so the last match wins ties.
		if index < 0 || marker.StartSeconds >= ranges[index].StartSeconds {
			index = i
		}
	}
	return index
}

// mediaSegmentIDNamespace is the fixed UUIDv5 namespace under which segment
// IDs are minted. A bespoke namespace ensures these IDs never collide with
// other UUIDs minted elsewhere in the codec, while remaining deterministic
// across processes and restarts.
var mediaSegmentIDNamespace = uuid.MustParse("9f1b2f4a-3c0d-5e16-9a87-2c4f8d0a1d9b")

// deriveSegmentID produces a stable UUID for a (item, kind) pair so repeated
// GETs return the same Id (Jellyfin clients cache by Id).
func deriveSegmentID(itemUUID, kind string) string {
	return uuid.NewSHA1(mediaSegmentIDNamespace, []byte(itemUUID+":"+kind)).String()
}

// HandleGroupingOptionsStub serves /UserViews/GroupingOptions and its legacy
// /Users/{userId}/GroupingOptions alias with an empty array.
// Jellyfin returns []SpecialViewOptionDto; Silo doesn't support library grouping.
func (h *ItemsHandler) HandleGroupingOptionsStub(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}
	if !validatePseudoUser(w, chi.URLParam(r, "userId"), session) {
		return
	}
	writeJSON(w, http.StatusOK, []struct{}{})
}

// enableRealtimeMonitor is a library's Jellyfin EnableRealtimeMonitor value:
// real-time monitoring is effective only while both the library's switch and
// the live server-wide switch are on. A nil server reader counts as on, the
// setting's default.
func enableRealtimeMonitor(server func() bool, library bool) bool {
	return library && (server == nil || server())
}

const compatMediaFoldersPath = "/Library/MediaFolders"

// HandleMediaFolders serves GET /Library/MediaFolders: the session's visible
// libraries as CollectionFolder items with the same Ids as /UserViews. Jellyfin
// SDK getMediaFolders() discovers libraries here (Maintainerr, for one). The
// synthetic Collections view is a view, not a media folder, so it is omitted.
// Silo has no hidden media folders, so isHidden=true lists none.
func (h *ItemsHandler) HandleMediaFolders(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}

	items := []baseItemDTO{}
	if !parseBool(newCaseInsensitiveQuery(r.URL.Query()).Get("isHidden"), false) {
		libraries, err := h.content.ListUserLibraries(r.Context(), session)
		if err != nil {
			writeCompatUpstreamError(w, err)
			return
		}
		items = h.libraryViews(libraries)
	}
	writeJSON(w, http.StatusOK, queryResultDTO{
		Items:            items,
		TotalRecordCount: len(items),
		StartIndex:       0,
	})
}

// HandleVirtualFolders serves GET /Library/VirtualFolders.
// Returns library metadata so clients like Infuse know library collection types.
func (h *ItemsHandler) HandleVirtualFolders(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}

	libraries, err := h.content.ListUserLibraries(r.Context(), session)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}

	folders := make([]virtualFolderDTO, 0, len(libraries))
	for _, lib := range libraries {
		folders = append(folders, virtualFolderDTO{
			Name:           lib.Name,
			Locations:      []string{},
			CollectionType: libraryCollectionType(lib.Type),
			ItemID:         h.codec.EncodeIntID(EncodedIDLibrary, int64(lib.ID)),
			LibraryOptions: virtualLibraryOptDTO{
				Enabled:                 true,
				EnableRealtimeMonitor:   enableRealtimeMonitor(h.realtimeMonitoring, lib.RealtimeMonitoring),
				EnableInternetProviders: true,
				SeasonZeroDisplayName:   "Specials",
				TypeOptions:             []string{},
			},
		})
	}
	writeJSON(w, http.StatusOK, folders)
}

// HandleFiltersStub serves the legacy facet shape from visible catalog items.
func (h *ItemsHandler) HandleFiltersStub(w http.ResponseWriter, r *http.Request) {
	if h.content == nil || h.codec == nil {
		writeError(w, 503, "Unavailable", "Catalog unavailable")
		return
	}
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, 401, "Unauthorized", "Missing authentication token")
		return
	}
	filters, err := h.content.ListItemFilters(r.Context(), session, buildBrowseParams(h.parseItemsQuery(r)))
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Genres          []string
		Tags            []string
		OfficialRatings []string
		Years           []int
	}{Genres: filters.Genres, Tags: []string{}, OfficialRatings: filters.OfficialRatings, Years: filters.Years})
}

// itemCountsDTO is Jellyfin's ItemCounts. Silo's compat surface has no music,
// trailers, books or Live TV, so those kinds always count zero.
type itemCountsDTO struct {
	MovieCount      int
	SeriesCount     int
	EpisodeCount    int
	ArtistCount     int
	ProgramCount    int
	TrailerCount    int
	SongCount       int
	AlbumCount      int
	MusicVideoCount int
	BoxSetCount     int
	BookCount       int
	ItemCount       int
}

// HandleItemCounts serves GET /Items/Counts: how many movies, series, episodes
// and box sets the caller can see, optionally only their favorites. Seasons are
// left out of ItemCount, which Jellyfin otherwise sums over every item type.
func (h *ItemsHandler) HandleItemCounts(w http.ResponseWriter, r *http.Request) {
	if h.content == nil {
		writeError(w, 503, "Unavailable", "Catalog unavailable")
		return
	}
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, 401, "Unauthorized", "Missing authentication token")
		return
	}
	q := newCaseInsensitiveQuery(r.URL.Query())
	if userID := q.Get("userId"); userID != "" && !validatePseudoUser(w, userID, session) {
		return
	}
	isFavorite := parseBool(q.Get("isFavorite"), false)

	count := func(itemType string) (int, error) {
		params := url.Values{}
		params.Set("type", itemType)
		params.Set("limit", "1")
		params.Set("count_only", "true")
		if isFavorite {
			params.Set("compose_state", "true")
			params.Set("is_favorite", "true")
		}
		result, err := h.content.BrowseItems(r.Context(), session, params)
		if err != nil {
			return 0, err
		}
		return result.Total, nil
	}
	var counts itemCountsDTO
	var err error
	if counts.MovieCount, err = count(compatMovieType); err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	if counts.SeriesCount, err = count(compatSeriesType); err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	// Episodes live outside the media_items browse, so they are counted with
	// the episode browse /Items uses for IncludeItemTypes=Episode.
	if repo, ok := h.episodeRepo.(episodeBrowser); ok {
		access, filters := h.episodeBrowseFilters(r.Context(), session, itemsQuery{isFavorite: isFavorite})
		_, total, err := h.browseEpisodes(r.Context(), session, repo, "", "", nil, "", filters, access, true)
		if err != nil {
			writeCompatUpstreamError(w, err)
			return
		}
		counts.EpisodeCount = total
	}
	// Favorites cover catalog items only, so no box set is ever a favorite.
	if h.collections != nil && !isFavorite {
		visible, err := h.visibleLibraryIDs(r.Context(), session)
		if err != nil {
			writeCompatUpstreamError(w, err)
			return
		}
		boxSets, err := h.listViewerCollections(r.Context(), session, visible, nil, nil)
		if err != nil {
			writeCompatUpstreamError(w, err)
			return
		}
		counts.BoxSetCount = len(boxSets)
	}
	counts.ItemCount = counts.MovieCount + counts.SeriesCount + counts.EpisodeCount + counts.BoxSetCount
	writeJSON(w, http.StatusOK, counts)
}

// HandleFilters2Stub serves current query-filter genres from visible items.
func (h *ItemsHandler) HandleFilters2Stub(w http.ResponseWriter, r *http.Request) {
	if h.content == nil || h.codec == nil {
		writeError(w, 503, "Unavailable", "Catalog unavailable")
		return
	}
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, 401, "Unauthorized", "Missing authentication token")
		return
	}
	params := buildBrowseParams(h.parseItemsQuery(r))
	if languageTypes := languageFacetTypes(newCaseInsensitiveQuery(r.URL.Query()).Values("IncludeItemTypes")); languageTypes != "" {
		params.Set("language_facet_types", languageTypes)
	}
	filters, err := h.content.ListItemFilters(r.Context(), session, params)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	result := queryFiltersDTO{Genres: []nameGuidPair{}, Tags: []string{}, AudioLanguages: languageFacetPairs(filters.AudioLanguages), SubtitleLanguages: languageFacetPairs(filters.SubtitleLanguages)}
	for _, genre := range filters.Genres {
		result.Genres = append(result.Genres, nameGuidPair{Name: genre, ID: h.codec.EncodeStringID(EncodedIDGenre, genre)})
	}
	writeJSON(w, http.StatusOK, result)
}

// Catalog item types as mapped from Jellyfin IncludeItemTypes.
const (
	compatCatalogTypeMovie   = "movie"
	compatCatalogTypeSeries  = "series"
	compatCatalogTypeSeason  = "season"
	compatCatalogTypeEpisode = "episode"
)

// languageFacetTypes returns the catalog types whose media files feed the
// Filters2 language facets. As in Jellyfin 12, the facets are populated only
// for Movie, Series, Season and Episode queries; season and episode streams
// are the series' files.
func languageFacetTypes(rawIncludeItemTypes []string) string {
	var types []string
	requested := mapIncludeItemTypes(rawIncludeItemTypes)
	if slices.Contains(requested, compatCatalogTypeMovie) {
		types = append(types, compatCatalogTypeMovie)
	}
	if slices.ContainsFunc(requested, func(itemType string) bool {
		return itemType == compatCatalogTypeSeries || itemType == compatCatalogTypeSeason || itemType == compatCatalogTypeEpisode
	}) {
		types = append(types, compatCatalogTypeSeries)
	}
	return strings.Join(types, ",")
}

// languageFacetPairs renders stored language codes as Jellyfin
// NameValuePairs: "<English name> (<code>)" sorted by name, with the raw code
// as the value clients send back in AudioLanguages/SubtitleLanguages.
func languageFacetPairs(codes []string) []nameValuePair {
	pairs := make([]nameValuePair, 0, len(codes))
	for _, code := range codes {
		name := code
		if tag, err := language.Parse(code); err == nil {
			if languageName := display.English.Languages().Name(tag); languageName != "" {
				name = languageName + " (" + code + ")"
			}
		}
		pairs = append(pairs, nameValuePair{Name: name, Value: code})
	}
	sort.SliceStable(pairs, func(i, j int) bool { return pairs[i].Name < pairs[j].Name })
	return pairs
}

// HandleStudios lists studios represented in the viewer's catalog.
func (h *ItemsHandler) HandleStudios(w http.ResponseWriter, r *http.Request) {
	if h.content == nil || h.codec == nil {
		writeError(w, 503, "Unavailable", "Catalog unavailable")
		return
	}
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, 401, "Unauthorized", "Missing authentication token")
		return
	}
	q := h.parseItemsQuery(r)
	filters, err := h.content.ListItemFilters(r.Context(), session, buildBrowseParams(q))
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	items := []baseItemDTO{}
	for _, studio := range filters.Studios {
		if q.searchTerm != "" && !strings.Contains(strings.ToLower(studio), strings.ToLower(q.searchTerm)) {
			continue
		}
		name := strings.ToLower(studio)
		if q.namePrefix != "" && !strings.HasPrefix(name, strings.ToLower(q.namePrefix)) {
			continue
		}
		if q.nameLessThan != "" && name >= strings.ToLower(q.nameLessThan) {
			continue
		}
		if q.nameStartsWithOrGreater != "" && name < strings.ToLower(q.nameStartsWithOrGreater) {
			continue
		}
		items = append(items, baseItemDTO{ID: h.codec.EncodeStringID(EncodedIDStudio, studio), Name: studio, Type: "Studio"})
	}
	total := len(items)
	// Jellyfin returns every studio when Limit is absent; parseItemsQuery's
	// default page size is for item browsing.
	if newCaseInsensitiveQuery(r.URL.Query()).Get("Limit") == "" {
		q.limit = total
	}
	items = slicePage(items, q.startIndex, q.limit)
	if q.limit == 0 {
		items = []baseItemDTO{}
	}
	if !q.enableTotalRecordCount {
		total = 0
	}
	writeJSON(w, http.StatusOK, queryResultDTO{Items: items, TotalRecordCount: total, StartIndex: q.startIndex})
}

// HandleLocalTrailers serves GET /Items/{id}/LocalTrailers (and the legacy
// /Users/{userId}/Items/{id}/LocalTrailers alias). Jellyfin returns a bare
// BaseItemDto array — not the {Items,TotalRecordCount,StartIndex} envelope, so
// this cannot reuse HandleItemStub. Returns the item's local extras of
// trailer/teaser kind as playable items; [] when it has none, which matches
// Jellyfin's contract and stops the chi 404 that clients (Infuse, Moonfin)
// otherwise hit on every item-detail load.
func (h *ItemsHandler) HandleLocalTrailers(w http.ResponseWriter, r *http.Request) {
	h.writeLocalExtras(w, r, true)
}

// HandleSpecialFeatures serves GET /Items/{id}/SpecialFeatures (and the
// /Users/{userId}/... alias): the item's non-trailer local extras
// (featurettes, deleted scenes, ...) as a bare BaseItemDto array.
func (h *ItemsHandler) HandleSpecialFeatures(w http.ResponseWriter, r *http.Request) {
	h.writeLocalExtras(w, r, false)
}

// writeLocalExtras is the shared body of LocalTrailers/SpecialFeatures:
// Jellyfin splits one extras concept across two endpoints by kind.
func (h *ItemsHandler) writeLocalExtras(w http.ResponseWriter, r *http.Request, trailersOnly bool) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}

	if h.codec == nil || h.content == nil {
		writeJSON(w, http.StatusOK, []baseItemDTO{})
		return
	}

	rawID := chi.URLParam(r, "id")
	contentID, err := h.codec.DecodeStringID(EncodedIDItem, rawID)
	if err != nil {
		writeJSON(w, http.StatusOK, []baseItemDTO{})
		return
	}

	detail, err := h.content.GetItemDetail(r.Context(), session, contentID, nil)
	if err != nil {
		writeJSON(w, http.StatusOK, []baseItemDTO{})
		return
	}

	items := []baseItemDTO{}
	for _, extra := range detail.Extras {
		if isLocalTrailerKind(extra.Kind) != trailersOnly {
			continue
		}
		items = append(items, h.extraToBaseItem(extra, rawID))
	}
	writeJSON(w, http.StatusOK, items)
}

// extraToBaseItem maps a local extra onto a minimal playable BaseItemDto. The
// extra's content_id is a first-class watch target (GetWatchDetail resolves
// it through the extras fallback tier), so PlaybackInfo and the stream
// endpoints work on the encoded id with no extra plumbing.
func (h *ItemsHandler) extraToBaseItem(extra catalog.ItemExtraInfo, parentEncodedID string) baseItemDTO {
	name := extra.Title
	if name == "" {
		name = extraKindDisplayName(extra.Kind)
	}
	itemType := "Video"
	if isLocalTrailerKind(extra.Kind) {
		itemType = "Trailer"
	}
	dto := baseItemDTO{
		ID:        h.codec.EncodeStringID(EncodedIDItem, extra.ContentID),
		Type:      itemType,
		IsFolder:  false,
		Name:      name,
		ServerID:  h.mapper.serverID,
		MediaType: "Video",
		ParentID:  parentEncodedID,
		ImageTags: map[string]string{},
	}
	if extra.DurationSeconds > 0 {
		dto.RunTimeTicks = secondsToTicks(float64(extra.DurationSeconds))
	}
	if tags := imageTagsWithSeed(h.mapper.imageTagSigner,
		imageTagSeed(extra.ContentID, "Primary", compatCardImageSize, extra.StillPath, extra.StillThumbhash, time.Time{}),
		extra.StillURL,
	); tags != nil {
		dto.ImageTags = tags
	}
	applyPlayableLocation(&dto, true)
	return dto
}

// extraKindDisplayName is the fallback item name for an untitled extra.
func extraKindDisplayName(kind string) string {
	switch models.ExtraKind(kind) {
	case models.ExtraKindTrailer:
		return "Trailer"
	case models.ExtraKindTeaser:
		return "Teaser"
	case models.ExtraKindFeaturette:
		return "Featurette"
	case models.ExtraKindClip:
		return "Clip"
	case models.ExtraKindBehindTheScenes:
		return "Behind the Scenes"
	case models.ExtraKindBloopers:
		return "Bloopers"
	case models.ExtraKindDeletedScene:
		return "Deleted Scene"
	default:
		return "Extra"
	}
}

// HandleLatest serves GET /Items/Latest.
func (h *ItemsHandler) HandleLatest(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}
	if userID := firstNonEmpty(chi.URLParam(r, "userId"), chi.URLParam(r, "id")); userID != "" && !validatePseudoUser(w, userID, session) {
		return
	}

	query := h.parseItemsQuery(r)
	// Latest returns a bare array with no total, so Limit=0 asks for nothing.
	if query.countOnly {
		writeJSON(w, http.StatusOK, []baseItemDTO{})
		return
	}

	// Jellyfin applies HidePlayedInLatest when the client doesn't send
	// IsPlayed; Jellyfin Web's home Latest rows never send it.
	if query.isPlayed == nil && h.hidePlayedInLatest(r.Context(), session) {
		query.isPlayed = new(false)
	}

	// Jellyfin's /Items/Latest auto-infers item types from the parent
	// library's collection type when no explicit IncludeItemTypes is given.
	// Without this, clients like Infuse may not display "Latest Movies"
	// sections because they rely on the library-type-appropriate item filter.
	// libraryItemType is "movie", "series", or "" (any other/mixed type) — it
	// also decides fast-path eligibility below, so it is resolved once here.
	var libraryItemType string
	if query.parentLibraryID > 0 {
		libraryItemType = h.inferLibraryItemType(r.Context(), session, query.parentLibraryID)
		if len(query.itemTypes) == 0 && libraryItemType != "" {
			query.itemTypes = []string{libraryItemType}
		}
	}

	// Build the fallback's browse params FIRST: fast-path eligibility is
	// decided off these actual params (see latestFastPathEligible), so a filter
	// later added to buildBrowseParams can never be silently ignored by the
	// cached path.
	params := buildLatestBrowseParams(query)

	// Fast path: a per-library Latest is the same user-agnostic list as the native
	// "recently added" library rail (both order by mil.first_seen_at DESC). When
	// eligible, serve it through the native section fetch so it reuses the shared
	// resolved-list cache instead of re-running BrowseItems; otherwise fall back.
	if h.sectionsFetcher != nil && latestFastPathEligible(params, libraryItemType) {
		items, err := h.loadLatestViaSections(r.Context(), session, query)
		if err == nil {
			h.applyListFileFields(r.Context(), session, items, query)
			applyItemsResponseOptions(items, query)
			writeJSON(w, http.StatusOK, items)
			return
		}
		// errLatestNotEligible is an expected "this request can't use the cached
		// path" signal (e.g. a client requesting a type other than the library's
		// own), not a failure — fall back quietly.
		if !errors.Is(err, errLatestNotEligible) {
			slog.WarnContext(r.Context(), "jellycompat: latest via sections failed, falling back to browse", "component", "jellycompat", "error", err)
		}
	}
	result, err := h.content.BrowseItems(r.Context(), session, params)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}

	items, err := h.buildLatestItemDTOs(r.Context(), session, query, result.Items)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	h.applyListFileFields(r.Context(), session, items, query)
	applyItemsResponseOptions(items, query)
	writeJSON(w, http.StatusOK, items)
}

// buildLatestItemDTOs maps a resolved list of upstream list items to the
// /Items/Latest wire response, applying the per-user overlay (favorites,
// progress, episode targets), the library ParentId, and the optional detail-
// field upgrade. It is the shared tail of both the native section fast path and
// the BrowseItems fallback so the overlay logic lives in exactly one place.
func (h *ItemsHandler) buildLatestItemDTOs(ctx context.Context, session *Session, query itemsQuery, listItems []upstreamListItem) ([]baseItemDTO, error) {
	h.rememberListImages(listItems)

	contentIDs := contentIDsFromListItems(listItems)
	favorites, progress, err := resolveUserStateForContentIDs(ctx, session, h.userData, contentIDs)
	if err != nil {
		return nil, err
	}
	episodeTargets, err := h.fetchCompatEpisodeTargetsByContentIDs(ctx, session, episodeContentIDsFromListItems(listItems), libraryIDPtr(query.parentLibraryID))
	if err != nil {
		return nil, err
	}

	// Encode library ID for the ParentId field on each item.
	var libraryParentID string
	if query.parentLibraryID > 0 {
		libraryParentID = h.codec.EncodeIntID(EncodedIDLibrary, int64(query.parentLibraryID))
	}

	var detailsByID map[string]*upstreamItemDetail
	if query.needsDetailFields {
		detailsByID = h.batchListItemDetails(ctx, session, contentIDs, libraryIDPtr(query.parentLibraryID), query.requestedFields)
	}

	items := make([]baseItemDTO, 0, len(listItems))
	for _, item := range listItems {
		if query.needsDetailFields {
			if detail, ok := detailsByID[item.ContentID]; ok && detail != nil {
				h.rememberDetailImages(*detail)
				dto := h.mapper.itemFromDetailWithFields(*detail, favorites[detail.ContentID], progress[detail.ContentID], query.requestedFields)
				if libraryParentID != "" {
					dto.ParentID = libraryParentID
				}
				if target, ok := episodeTargets[detail.ContentID]; ok {
					h.applyCompatEpisodeTarget(&dto, target)
				}
				items = append(items, dto)
				continue
			}
		}

		dto := h.mapper.itemFromList(item, favorites[item.ContentID], progress[item.ContentID], query.requestedFields)
		if libraryParentID != "" {
			dto.ParentID = libraryParentID
		}
		if target, ok := episodeTargets[item.ContentID]; ok {
			h.applyCompatEpisodeTarget(&dto, target)
		}
		items = append(items, dto)
	}
	return items, nil
}

// errLatestNotEligible signals that a /Items/Latest request cannot be served
// through the native section path without diverging from the BrowseItems
// fallback, so HandleLatest should fall back quietly rather than log a failure.
var errLatestNotEligible = errors.New("jellycompat: latest not eligible for native section path")

// latestFastPathReproducibleParams is the closed set of browse params the
// synthetic recently-added section reproduces exactly:
//   - limit / offset — offset must be 0 (checked below); limit is applied by
//     slicing the shared list;
//   - type / library_id — expressed by the section config + library scope;
//   - sort / order — buildLatestBrowseParams pins recently_added/desc on both
//     paths;
//   - include_total — Latest returns a bare array, so the total is unused;
//   - max_content_rating — folded into the access filter (and the cache key).
//
// Any OTHER param buildBrowseParams emits — today's filters (genre,
// name_prefix, person_id, is_played, require_backdrop) and any filter added in
// the future — disqualifies the fast path, because the shared cached list
// cannot honor it. Deciding off the actual params (not a hand-mirrored field
// list) is what keeps this gate and the fallback from silently drifting apart.
var latestFastPathReproducibleParams = map[string]struct{}{
	"limit":              {},
	"offset":             {},
	"type":               {},
	"library_id":         {},
	"sort":               {},
	"order":              {},
	"include_total":      {},
	"max_content_rating": {},
}

// latestFastPathEligible reports whether a /Items/Latest request can be served
// through the native recently-added section (and its shared cache) with results
// identical to the BrowseItems fallback. It inspects the browse params the
// fallback would actually receive: every param must be one the section path
// reproduces, the request must be for the first page of a movies/series
// library, the limit must fit the fixed shared fetch budget, and a client
// rating cap must resolve to an age.
//
// The cap is vetted with AgeForCeiling — the same question clampMaxContentRating
// asks before it will apply one — so this gate cannot drift from what the
// clamp on either path actually does with the value. (The cache key itself is
// already bounded: catalog.WriteAccessScopeCacheKey stores the ceiling's
// resolved age, not the free text a client sent, so every spelling of one age
// shares one entry.)
func latestFastPathEligible(params url.Values, libraryItemType string) bool {
	if libraryItemType != "movie" && libraryItemType != "series" {
		return false
	}
	for key := range params {
		if _, ok := latestFastPathReproducibleParams[key]; !ok {
			return false
		}
	}
	if params.Get("offset") != "0" {
		return false
	}
	if limit := catalog.ParseIntParam(params.Get("limit")); limit > compatLatestCacheFetchLimit {
		return false
	}
	if rating := params.Get("max_content_rating"); rating != "" {
		if _, usable := access.AgeForCeiling(rating); !usable {
			return false
		}
	}
	return true
}

// loadLatestViaSections serves a per-library /Items/Latest through the native
// recently-added section fetch. Jellyfin expects a flat list of parent series,
// so this compatibility path explicitly opts out of the native TV arrival-event
// grouping that may return episode cards or repeat a series across arrivals.
// The cached *models.MediaItem values are treated read-only;
// LocalizeItemModels deep-copies before any presign mutation.
func (h *ItemsHandler) loadLatestViaSections(ctx context.Context, session *Session, query itemsQuery) ([]baseItemDTO, error) {
	// The caller has already restricted this to movies/series libraries. Pin the
	// exact single type the BrowseItems fallback would use (movie or series) so
	// the two paths return byte-identical membership; if a client asked for some
	// other type against this library, fall back rather than risk a mismatch.
	cfg := latestRecentlyAddedConfig(query.itemTypes)
	if cfg == nil {
		return nil, errLatestNotEligible
	}

	filter := h.resolveAccessFilter(ctx, session)
	// Fold the client's clamped max content rating into the access filter so the
	// shared cached list respects the client's cap AND the cache key captures it
	// — identical to the clamp BrowseItems applies.
	filter.MaturityLimits = clampMaturityLimits(filter.MaturityLimits, query.maxOfficialRating)

	limit := query.limit
	if limit <= 0 {
		limit = compatDefaultBrowseLimit
	}
	// Eligibility already rejected limits beyond the shared fetch budget, but
	// this path must stay safe if called directly.
	if limit > compatLatestCacheFetchLimit {
		return nil, errLatestNotEligible
	}
	libraryID := query.parentLibraryID
	// Always fetch the FIXED compatLatestCacheFetchLimit budget and slice down
	// to the requested page below. ItemLimit is a cache-key component, so
	// echoing the raw client Limit would let one client mint a distinct
	// process-global cache entry per Limit value; with the fixed budget every
	// compat Latest request for a scope+library shares exactly one entry.
	resolved := sections.ResolvedSection{
		ID:                     "compat-latest",
		SectionType:            sections.SectionRecentlyAdded,
		Title:                  "Latest",
		ItemLimit:              compatLatestCacheFetchLimit,
		Config:                 cfg,
		DisableTVEventGrouping: true,
	}

	withItems, err := h.sectionsFetcher.FetchOne(ctx, resolved, &libraryID, nil, session.StreamAppUserID, session.ProfileID, filter)
	if err != nil {
		return nil, err
	}

	// The shared list is ordered by first_seen_at DESC, so its first N entries
	// are exactly what a direct limit-N fetch would return.
	sharedItems := withItems.Items
	if len(sharedItems) > limit {
		sharedItems = sharedItems[:limit]
	}

	listItems := h.compatListItemsFromModels(ctx, filter, sharedItems)
	// The BrowseItems fallback aggregates series watch state via
	// EnrichSeriesUserData; a series has no progress row of its own, so without
	// this its Latest rail would drop Played/UnplayedItemCount and diverge from
	// page 2. Enrich the freshly-built per-request list items (never the cached
	// models) before the DTOs are built so userDataDTO sees the populated
	// UserData. It runs under the request session, so counts are per-profile, and
	// only touches series rows (movies are left untouched).
	h.content.EnrichSeriesUserData(ctx, session, listItems)
	return h.buildLatestItemDTOs(ctx, session, query, listItems)
}

// compatLatestCacheFetchLimit is the fixed number of rows the Latest fast path
// asks the shared recently-added cache for, regardless of the client's Limit
// (the response is sliced down afterwards). Fixing the fetch size keeps the
// client's Limit out of the cache key — one entry per scope+library instead of
// one per distinct Limit value — and comfortably covers the Latest hot path
// (clients request ~16-50); larger limits fall back to BrowseItems.
const compatLatestCacheFetchLimit = 100

// latestRecentlyAddedConfig encodes the inferred item-type filter into the
// recently-added section Config (the filter_type field buildRecentlyAddedQuery
// reads). It normalizes through compatScopedTypes — the SAME helper BrowseItems
// uses — and only encodes a concrete single type (movie or series); an empty or
// mixed library yields a nil config (all types).
func latestRecentlyAddedConfig(itemTypes []string) json.RawMessage {
	scoped := compatScopedTypes(strings.Join(itemTypes, ","))
	var filterType string
	switch scoped {
	case "movie", "series":
		filterType = scoped
	default:
		return nil
	}
	cfg, err := json.Marshal(sections.SectionConfigFilters{FilterType: filterType})
	if err != nil {
		return nil
	}
	return cfg
}

// compatListItemsFromModels localizes cached media-item models, converts them to
// the compat list-item wire shape, and presigns their image URLs. The cached
// models are never mutated in place: LocalizeItemModels deep-copies, and the
// per-item presign operates on the freshly-built upstreamListItem values.
func (h *ItemsHandler) compatListItemsFromModels(ctx context.Context, filter catalog.AccessFilter, items []*models.MediaItem) []upstreamListItem {
	localized := items
	if h.detailSvc != nil {
		if loc, err := h.detailSvc.LocalizeItemModels(ctx, items, filter); err == nil && loc != nil {
			localized = loc
		}
	}
	listItems := make([]upstreamListItem, 0, len(localized))
	for _, mi := range localized {
		if mi == nil {
			continue
		}
		listItems = append(listItems, mediaItemToListItem(mi))
	}
	presignCompatListItems(ctx, h.detailSvc, listItems)
	fillListItemDurations(ctx, h.durationSrc, listItems)
	return listItems
}

// HandleSuggestions serves GET /Items/Suggestions.
func (h *ItemsHandler) HandleSuggestions(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}

	query := parseSuggestionsQuery(r, h.codec)
	params := buildBrowseParams(query)
	params.Set("sort", "rating_imdb")
	params.Set("order", "desc")
	result, err := h.content.BrowseItems(r.Context(), session, params)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	h.rememberListImages(result.Items)

	contentIDs := contentIDsFromListItems(result.Items)
	favorites, progress, err := resolveUserStateForContentIDs(r.Context(), session, h.userData, contentIDs)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	episodeTargets, err := h.fetchCompatEpisodeTargetsByContentIDs(r.Context(), session, episodeContentIDsFromListItems(result.Items), nil)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	items := make([]baseItemDTO, 0, len(result.Items))
	for _, item := range result.Items {
		dto := h.mapper.itemFromList(item, favorites[item.ContentID], progress[item.ContentID], nil)
		if target, ok := episodeTargets[item.ContentID]; ok {
			h.applyCompatEpisodeTarget(&dto, target)
		}
		items = append(items, dto)
	}
	writeJSON(w, http.StatusOK, queryResultDTO{
		Items:            items,
		TotalRecordCount: len(items),
		StartIndex:       0,
	})
}

// HandleGenres serves GET /Genres.
func (h *ItemsHandler) HandleGenres(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}
	if userID := r.URL.Query().Get("UserId"); userID != "" && !validatePseudoUser(w, userID, session) {
		return
	}

	query := h.parseItemsQuery(r)
	params := urlValuesFromItemsQuery(query)
	filters, err := h.content.ListItemFilters(r.Context(), session, params)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}

	items := make([]baseItemDTO, 0, len(filters.Genres))
	for _, genre := range filters.Genres {
		if strings.TrimSpace(genre) == "" || (query.searchTerm != "" && !strings.Contains(strings.ToLower(genre), strings.ToLower(query.searchTerm))) || (query.namePrefix != "" && !strings.HasPrefix(strings.ToLower(genre), strings.ToLower(query.namePrefix))) {
			continue
		}
		items = append(items, baseItemDTO{
			ID:   h.codec.EncodeStringID(EncodedIDGenre, genre),
			Type: "Genre",
			Name: genre,
		})
	}
	total := len(items)
	// Jellyfin returns every genre when Limit is absent and none for Limit=0;
	// parseItemsQuery's default page size is for item browsing.
	if query.limitDefaulted {
		query.limit = total
	}
	items = slicePage(items, query.startIndex, query.limit)
	if query.countOnly {
		items = []baseItemDTO{}
	}
	if !query.enableTotalRecordCount {
		total = 0
	}
	writeJSON(w, http.StatusOK, queryResultDTO{Items: items, TotalRecordCount: total, StartIndex: query.startIndex})
}

// HandleGenreByName serves GET /Genres/{name}. Jellyfin addresses genres by
// (URL-escaped) display name; clients use the returned Id for GenreIds= item
// queries.
func (h *ItemsHandler) HandleGenreByName(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}

	name := strings.TrimSpace(chi.URLParam(r, "name"))
	if decoded, err := url.PathUnescape(name); err == nil {
		name = strings.TrimSpace(decoded)
	}
	if name == "" {
		writeError(w, http.StatusNotFound, "NotFound", "Genre not found")
		return
	}

	// Confirm the genre exists within the caller's visible scope so the
	// response carries the canonical casing.
	filters, err := h.content.ListItemFilters(r.Context(), session, urlValuesFromItemsQuery(h.parseItemsQuery(r)))
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	for _, genre := range filters.Genres {
		if strings.EqualFold(strings.TrimSpace(genre), name) {
			writeJSON(w, http.StatusOK, baseItemDTO{
				ID:       h.codec.EncodeStringID(EncodedIDGenre, genre),
				Type:     "Genre",
				Name:     genre,
				ServerID: h.mapper.serverID,
			})
			return
		}
	}
	writeError(w, http.StatusNotFound, "NotFound", "Genre not found")
}

// HandleSeasons serves GET /Shows/{id}/Seasons.
func (h *ItemsHandler) HandleSeasons(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if rv := recover(); rv != nil {
			slog.ErrorContext(r.Context(), "jellycompat HandleSeasons panic", "component", "jellycompat",
				"error", fmt.Sprint(rv),
				"path", r.URL.Path,
				"query", logredact.SanitizeQuery(r.URL.RawQuery),
				"stack", string(debug.Stack()),
			)
			writeError(w, http.StatusInternalServerError, "ServerError", "Internal error")
		}
	}()

	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}
	query := h.parseItemsQuery(r)

	seriesID, err := h.codec.DecodeStringID(EncodedIDItem, chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, http.StatusNotFound, "NotFound", "Series not found")
		return
	}

	seasons, err := h.content.ListSeasons(r.Context(), session, seriesID, nil)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	h.writeSeasonItemsResponse(w, r, session, seriesID, seasons, query, false)
}

func (h *ItemsHandler) handleSeasonChildItems(w http.ResponseWriter, r *http.Request, session *Session, query itemsQuery) {
	seasons, err := h.content.ListSeasons(r.Context(), session, query.parentItemID, nil)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	h.writeSeasonItemsResponse(w, r, session, query.parentItemID, seasons, query, true)
}

func (h *ItemsHandler) writeSeasonItemsResponse(w http.ResponseWriter, r *http.Request, session *Session, seriesID string, seasons []upstreamSeason, query itemsQuery, page bool) {
	seasons = filterBrowsableSeasons(seasons)
	h.rememberSeasonImages(seasons, seriesID)

	favorites, err := resolveFavoritesForContentIDs(r.Context(), session, h.userData, seasonContentIDs(seasons))
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	if len(query.genres) > 0 || query.genreName != "" {
		series, err := h.content.GetItemDetail(r.Context(), session, seriesID, nil)
		if err != nil {
			writeCompatUpstreamError(w, err)
			return
		}
		wanted := query.genres
		if query.genreName != "" {
			wanted = append(slices.Clone(wanted), query.genreName)
		}
		matched := false
		for _, genre := range wanted {
			for _, actual := range series.Genres {
				if strings.EqualFold(genre, actual) {
					matched = true
				}
			}
		}
		if !matched {
			seasons = nil
		}
	}
	seasons = slices.DeleteFunc(seasons, func(season upstreamSeason) bool {
		if query.isFavorite && !favorites[season.ContentID] {
			return true
		}
		played := season.UserData != nil && season.UserData.Played
		if query.isPlayed != nil && played != *query.isPlayed {
			return true
		}
		if query.isResumable && (season.UserData == nil || !season.UserData.IsInProgress) {
			return true
		}
		if query.searchTerm != "" && !strings.Contains(strings.ToLower(season.Title), strings.ToLower(query.searchTerm)) {
			return true
		}
		if query.namePrefix != "" && !strings.HasPrefix(strings.ToLower(season.Title), strings.ToLower(query.namePrefix)) {
			return true
		}
		if len(query.years) > 0 {
			year := 0
			if len(season.AirDate) >= 4 {
				year, _ = strconv.Atoi(season.AirDate[:4])
			}
			if !slices.Contains(query.years, year) {
				return true
			}
		}
		return false
	})
	total := len(seasons)
	if page {
		seasons = slicePage(seasons, query.startIndex, query.limit)
	}

	items := make([]baseItemDTO, 0, len(seasons))
	for _, season := range seasons {
		if query.needsDetailFields {
			detail, detailErr := h.content.GetItemDetail(r.Context(), session, season.ContentID, nil)
			if detailErr == nil {
				h.rememberDetailImages(*detail)
				dto := h.mapper.itemFromDetailWithFields(*detail, favorites[season.ContentID], nil, query.requestedFields)
				dto.ParentID = h.codec.EncodeStringID(EncodedIDItem, seriesID)
				dto.SeriesID = h.codec.EncodeStringID(EncodedIDItem, seriesID)
				dto.IndexNumber = &season.SeasonNumber
				dto.ParentIndexNumber = nil
				items = append(items, dto)
				continue
			}
		}
		items = append(items, h.mapper.seasonFromUpstream(season, seriesID, favorites[season.ContentID]))
	}
	applyItemsResponseOptions(items, query)

	startIndex := 0
	if page {
		startIndex = query.startIndex
	}
	writeJSON(w, http.StatusOK, queryResultDTO{
		Items:            items,
		TotalRecordCount: total,
		StartIndex:       startIndex,
	})
}

func filterBrowsableSeasons(seasons []upstreamSeason) []upstreamSeason {
	filtered := make([]upstreamSeason, 0, len(seasons))
	for _, season := range seasons {
		if season.EpisodeCount <= 0 {
			continue
		}
		filtered = append(filtered, season)
	}
	return filtered
}

// HandleEpisodes serves GET /Shows/{id}/Episodes.
func (h *ItemsHandler) HandleEpisodes(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}
	query := h.parseItemsQuery(r)

	var seriesID string
	var requestedSeasonID string

	if rawSeasonID := strings.TrimSpace(newCaseInsensitiveQuery(r.URL.Query()).Get("SeasonId")); rawSeasonID != "" {
		decodedSeasonID, decodeErr := h.codec.DecodeStringID(EncodedIDSeason, rawSeasonID)
		if decodeErr != nil {
			writeError(w, http.StatusNotFound, "NotFound", "Season not found")
			return
		}
		requestedSeasonID = decodedSeasonID
		query.seasonNumber = nil
		if h.seasonRepo != nil {
			season, seasonErr := h.seasonRepo.GetByID(r.Context(), requestedSeasonID)
			if seasonErr != nil && !errors.Is(seasonErr, catalog.ErrSeasonNotFound) {
				writeError(w, http.StatusInternalServerError, "InternalServerError", "Database error")
				return
			}
			if season != nil {
				seriesID = season.SeriesID
			}
		}
		if seriesID == "" {
			writeError(w, http.StatusNotFound, "NotFound", "Season not found")
			return
		}
	} else {
		id, err := h.codec.DecodeStringID(EncodedIDItem, chi.URLParam(r, "id"))
		if err != nil {
			writeError(w, http.StatusNotFound, "NotFound", "Series not found")
			return
		}
		seriesID = id
	}

	// AdjacentTo (Wholphin autoplay/skip) only needs the requested episode plus
	// its immediate neighbors. Serve it from a bounded index seek instead of
	// materializing the whole series, which is multi-second for long soaps.
	if query.adjacentTo != "" {
		h.writeAdjacentEpisodesResponse(w, r, session, query, seriesID)
		return
	}

	h.writeSeriesEpisodesResponse(w, r, session, query, seriesID, requestedSeasonID, true)
}

// writeSeriesEpisodesResponse lists a series' episodes (optionally scoped to a
// single season via requestedSeasonID) and writes them as a Jellyfin /Items page.
// It is the shared core of GET /Shows/{id}/Episodes and the generic
// /Items?ParentId= series/season browse paths. page applies StartIndex/Limit to
// the result before detail hydration. Only the bounded AdjacentTo window
// bypasses paging.
func (h *ItemsHandler) writeSeriesEpisodesResponse(w http.ResponseWriter, r *http.Request, session *Session, query itemsQuery, seriesID, requestedSeasonID string, page bool) {
	// Jellyfin returns every episode when Limit is absent, and Infuse relies on
	// that to build its season list; parseItemsQuery's default page size is for
	// item browsing.
	if query.limitDefaulted {
		query.limit = catalog.MaxEpisodePageSize
	}
	seasons, err := h.content.ListSeasons(r.Context(), session, seriesID, nil)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}

	if repo, ok := h.episodeRepo.(episodeBrowser); ok && page {
		h.writeSeriesEpisodesPage(w, r, session, query, repo, seriesID, requestedSeasonID, seasons)
		return
	}
	episodeModels, err := h.listSeriesEpisodes(r.Context(), session, seriesID, seasons, requestedSeasonID)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	h.writeEpisodeModelsPage(w, r, session, query, seriesID, seasons, episodeModels, page)
}

// writeSeriesEpisodesPage pages a series' episodes in the catalog, which
// filters and counts them before the page is hydrated.
func (h *ItemsHandler) writeSeriesEpisodesPage(w http.ResponseWriter, r *http.Request, session *Session, query itemsQuery, repo episodeBrowser, seriesID, requestedSeasonID string, seasons []upstreamSeason) {
	startID := ""
	if query.startItemID != "" {
		var decodeErr error
		startID, decodeErr = decodeItemID(h.codec, query.startItemID)
		if decodeErr != nil {
			writeJSON(w, 200, emptyQueryResult(query.startIndex))
			return
		}
	}
	access, filters := h.episodeBrowseFilters(r.Context(), session, query)
	episodes, total, err := h.browseEpisodes(r.Context(), session, repo, seriesID, requestedSeasonID, query.seasonNumber, startID, filters, access, query.enableTotalRecordCount)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	query.totalOverride = new(total)
	query.startItemID = ""
	h.writeEpisodeModelsPage(w, r, session, query, seriesID, seasons, episodes, false)
}

// episodeBrowser is the catalog episode browse: one series' episodes, or every
// series' when seriesID is empty.
type episodeBrowser interface {
	BrowseEpisodes(ctx context.Context, seriesID, seasonID string, seasonNumber *int, startItemID string, filters catalog.BrowseFilters, access catalog.AccessFilter, includeTotal bool) ([]*models.Episode, int, error)
}

var errConfiguredUserStoreUnavailable = errors.New("configured user store unavailable")

// episodeSort returns the catalog sort an episode list applies for an explicit
// SortBy. An episode's Jellyfin SortName is built from its season and episode
// numbers, so SortName keeps the season and episode order, which is the
// browse's own (#5193). Name still sorts by episode title, as Jellyfin's
// NameComparer does.
func (q itemsQuery) episodeSort() string {
	if q.sort == catalog.BrowseSortTitle && q.sortByKey == sortKeySortName {
		return ""
	}
	return q.sort
}

// episodeBrowseFilters builds the access filter and catalog filters an episode
// browse applies for query.
func (h *ItemsHandler) episodeBrowseFilters(ctx context.Context, session *Session, query itemsQuery) (catalog.AccessFilter, catalog.BrowseFilters) {
	access := h.resolveAccessFilter(ctx, session)
	access.MaturityLimits = clampMaturityLimits(access.MaturityLimits, query.maxOfficialRating)
	sortKey, order := "", ""
	if query.sortExplicit {
		sortKey = query.episodeSort()
		order = query.order
	}
	return access, catalog.BrowseFilters{UserID: session.StreamAppUserID, MaturityLimits: access.MaturityLimits, ProfileID: session.ProfileID, IsFavorite: query.isFavorite, IsPlayed: query.isPlayed, IsResumable: query.isResumable, Genres: query.genres, Genre: query.genreName, Years: query.years, SearchTerm: query.searchTerm, NamePrefix: query.namePrefix, PersonID: query.personID, RequireBackdrop: query.requireBackdrop, AudioLanguages: query.audioLanguages, SubtitleLanguages: query.subtitleLanguages, ExcludeContentIDs: query.excludeIDs, Studios: query.studios, OfficialRatings: query.officialRatings, MinCommunityRating: query.minCommunityRating, MinCriticRating: query.minCriticRating, MinPremiereDate: query.minPremiereDate, MaxPremiereDate: query.maxPremiereDate, NameLessThan: query.nameLessThan, NameStartsWithOrGreater: query.nameStartsWithOrGreater, Limit: query.limit, Offset: query.startIndex, Sort: sortKey, Order: order}
}

// browseEpisodes pages repo.BrowseEpisodes. The catalog applies favorite and
// played filters itself unless the profile's state lives in the configured
// user store; then the episodes are matched against that store in batches.
func (h *ItemsHandler) browseEpisodes(ctx context.Context, session *Session, repo episodeBrowser, seriesID, seasonID string, seasonNumber *int, startID string, filters catalog.BrowseFilters, access catalog.AccessFilter, includeTotal bool) ([]*models.Episode, int, error) {
	if h.catalogUserState || (!filters.IsFavorite && filters.IsPlayed == nil && !filters.IsResumable) {
		return repo.BrowseEpisodes(ctx, seriesID, seasonID, seasonNumber, startID, filters, access, includeTotal)
	}
	content, ok := h.content.(interface {
		browseConfiguredUserState(context.Context, *Session, catalog.BrowseFilters, bool, func(catalog.BrowseFilters) ([]upstreamListItem, bool, error)) (*upstreamBrowseResponse, error)
	})
	if !ok {
		return nil, 0, errConfiguredUserStoreUnavailable
	}
	result, err := content.browseConfiguredUserState(ctx, session, filters, includeTotal, func(page catalog.BrowseFilters) ([]upstreamListItem, bool, error) {
		// The configured store counts state matches. One extra catalog row
		// determines whether another candidate batch exists without counting
		// the series again for each batch.
		lookahead := page
		lookahead.Limit++
		episodes, _, err := repo.BrowseEpisodes(ctx, seriesID, seasonID, seasonNumber, startID, lookahead, access, false)
		if err != nil {
			return nil, false, err
		}
		hasMore := len(episodes) > page.Limit
		if hasMore {
			episodes = episodes[:page.Limit]
		}
		items := make([]upstreamListItem, 0, len(episodes))
		for _, ep := range episodes {
			items = append(items, upstreamListItem{ContentID: ep.ContentID})
		}
		return items, hasMore, nil
	})
	if err != nil {
		return nil, 0, err
	}
	if len(result.Items) == 0 {
		return []*models.Episode{}, result.Total, nil
	}
	found, err := h.episodeRepo.GetByIDs(ctx, contentIDsFromListItems(result.Items))
	if err != nil {
		return nil, 0, err
	}
	selected := make(map[string]*models.Episode, len(found))
	for _, ep := range found {
		selected[ep.ContentID] = ep
	}
	episodes := make([]*models.Episode, 0, len(result.Items))
	for _, item := range result.Items {
		if ep := selected[item.ContentID]; ep != nil {
			episodes = append(episodes, ep)
		}
	}
	return episodes, result.Total, nil
}

// episodeOnlyBrowser returns the episode browse when query lists Episode alone,
// which the media_items browse and favorites cannot serve. Ids narrow it.
func (h *ItemsHandler) episodeOnlyBrowser(query itemsQuery) (episodeBrowser, bool) {
	if !slices.Equal(query.itemTypes, []string{compatEpisodeType}) || (query.mediaTypesExplicit && !query.mediaTypesSet["video"]) {
		return nil, false
	}
	repo, ok := h.episodeRepo.(episodeBrowser)
	return repo, ok
}

// handleEpisodeBrowse serves an /Items browse for Episode alone, such as
// IncludeItemTypes=Episode&Recursive=true. The media_items browse holds no
// episodes, so this pages the episodes of every series (or of the ParentId
// library, series, or season). An episode's Jellyfin SortName is its season
// and episode number, so a SortName sort keeps the series, season and episode
// order.
func (h *ItemsHandler) handleEpisodeBrowse(w http.ResponseWriter, r *http.Request, session *Session, query itemsQuery, repo episodeBrowser) {
	limit := query.limit
	if query.countOnly {
		limit = 0
	}
	listItems, targets, total, ok, err := h.browseEpisodeItems(r.Context(), session, query, repo, query.startIndex, limit)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	if !ok {
		writeJSON(w, http.StatusOK, emptyQueryResult(query.startIndex))
		return
	}
	h.writeListItemsPage(w, r, session, query, "", listItems, targets, total)
}

// browseEpisodeItems pages the episodes of every series (or of the ParentId
// library, series, or season) that match query, from offset for up to limit
// rows; a zero limit only counts them. Ids narrow it. ok is false when no
// episode can match: the ParentId library is outside the session's libraries,
// or ParentId names a collection.
func (h *ItemsHandler) browseEpisodeItems(ctx context.Context, session *Session, query itemsQuery, repo episodeBrowser, offset, limit int) ([]upstreamListItem, map[string]compatEpisodeTarget, int, bool, error) {
	episodes, total, ok, err := h.matchingEpisodes(ctx, session, query, repo, offset, limit)
	if err != nil || !ok {
		return nil, nil, 0, ok, err
	}
	contentIDs := contentIDsFromEpisodes(episodes)
	targets, err := h.fetchCompatEpisodeTargetsByContentIDsWithDurations(ctx, session, contentIDs, nil)
	if err != nil {
		return nil, nil, 0, false, err
	}
	listItems := make([]upstreamListItem, 0, len(contentIDs))
	for _, contentID := range contentIDs {
		if target, ok := targets[contentID]; ok {
			listItems = append(listItems, target.Item)
		}
	}
	return listItems, targets, total, true, nil
}

// matchingEpisodes pages the episodes browseEpisodeItems lists, without
// hydrating them. ok is false when no episode can match.
func (h *ItemsHandler) matchingEpisodes(ctx context.Context, session *Session, query itemsQuery, repo episodeBrowser, offset, limit int) ([]*models.Episode, int, bool, error) {
	// handleBrowseItems narrows Ids to a collection ParentId's members first,
	// so only an Ids list that also names a collection or the Collections view
	// reaches here with one.
	// The episode browse can't match a collection's members, so it lists no
	// episodes rather than named episodes outside the collection.
	if query.parentCollectionID != "" {
		return nil, 0, false, nil
	}
	access, filters := h.episodeBrowseFilters(ctx, session, query)
	// The access filter checks each episode's series, so a ParentId library is
	// intersected with the session's libraries before episodes are matched to it.
	if query.parentLibraryID > 0 && !narrowAccessToLibrary(&access, query.parentLibraryID) {
		return nil, 0, false, nil
	}
	filters.LibraryID = query.parentLibraryID
	// /Shows/{id}/Episodes shares episodeBrowseFilters but has no Ids filter in
	// Jellyfin, so only this browse applies them.
	filters.ContentIDs = query.specificIDs
	filters.Offset = offset
	filters.Limit = limit
	// Only an Ids lookup reaches here with a series or season ParentId, whose
	// episodes it keeps.
	episodes, total, err := h.browseEpisodes(ctx, session, repo, query.parentItemID, query.parentSeasonID, nil, "", filters, access, query.enableTotalRecordCount)
	if err != nil {
		return nil, 0, false, err
	}
	return episodes, total, true, nil
}

// withoutEpisodeType returns query for the media_items half of a mixed browse:
// its types less Episode. Without a type filter the media_items browse serves
// every other type.
func withoutEpisodeType(query itemsQuery) itemsQuery {
	query.itemTypes = slices.DeleteFunc(slices.Clone(query.itemTypes), func(t string) bool { return t == compatEpisodeType })
	if len(query.itemTypes) > 0 {
		query.itemType = query.itemTypes[0]
	}
	return query
}

// idsUnderParent keeps an Ids lookup to the descendants of a series, season,
// or collection ParentId, as Jellyfin does (#5332). Only an Ids lookup reaches
// handleBrowseItems with such a ParentId. A series or season holds no movies or
// series, so only the episode browse, which keeps to that parent, can match. A
// collection keeps the named members, and the browse then matches them like
// any other named items, member episodes of a smart collection included. A
// lookup that asks for the collection's leaves keeps the episodes of member
// series in place of the series. ok is false when no named item can match.
func (h *ItemsHandler) idsUnderParent(ctx context.Context, session *Session, query itemsQuery) (itemsQuery, bool, error) {
	switch {
	case len(query.specificIDs) == 0:
		return query, true, nil
	case query.parentItemID != "" || query.parentSeasonID != "":
		if query.hasItemTypeFilter && !slices.Contains(query.itemTypes, compatEpisodeType) {
			return query, false, nil
		}
		query.itemTypes, query.itemType = []string{compatEpisodeType}, compatEpisodeType
		return query, true, nil
	case query.parentCollectionID != "":
		collection, err := h.loadVisibleCollection(ctx, session, query.parentCollectionID)
		if err != nil || collection == nil {
			return query, false, err
		}
		members, err := h.collectionMemberIDs(ctx, session, collection)
		if err != nil {
			return query, false, err
		}
		isMember := make(map[string]bool, len(members))
		for _, id := range members {
			isMember[id] = true
		}
		if err := h.addMemberSeriesEpisodes(ctx, session, query, isMember); err != nil {
			return query, false, err
		}
		if err := h.dropFolderMembers(ctx, session, query, isMember); err != nil {
			return query, false, err
		}
		query.specificIDs = slices.DeleteFunc(slices.Clone(query.specificIDs), func(id string) bool { return !isMember[id] })
		query.parentCollectionID = ""
		return query, len(query.specificIDs) > 0, nil
	default:
		return query, true, nil
	}
}

// addMemberSeriesEpisodes marks the named episodes of member series as
// members when the same request without Ids would list the collection's
// leaves, which expand its series into their episodes (#5651). Like that
// expansion, it keeps only the episodes the viewer can see.
func (h *ItemsHandler) addMemberSeriesEpisodes(ctx context.Context, session *Session, query itemsQuery, isMember map[string]bool) error {
	if !query.wantsCollectionLeaves() || !query.allowsItemType(compatEpisodeType) || h.episodeRepo == nil {
		return nil
	}
	var named []string
	for _, id := range query.specificIDs {
		if !isMember[id] {
			named = append(named, id)
		}
	}
	if len(named) == 0 {
		return nil
	}
	episodes, err := h.episodeRepo.GetByIDs(ctx, named)
	if err != nil {
		return err
	}
	var candidates []string
	for _, episode := range episodes {
		if episode != nil && isMember[episode.SeriesID] {
			candidates = append(candidates, episode.ContentID)
		}
	}
	visible, err := h.visibleEpisodeIDs(ctx, session, candidates)
	if err != nil {
		return err
	}
	for _, id := range candidates {
		if visible[id] {
			isMember[id] = true
		}
	}
	return nil
}

// dropFolderMembers unmarks the named members that are not playable leaves,
// such as series, when the same request without Ids would list the
// collection's leaves, which never include them (#5670). Episodes are not in
// media_items, so the lookup finds only the movies and folders among them.
func (h *ItemsHandler) dropFolderMembers(ctx context.Context, session *Session, query itemsQuery, isMember map[string]bool) error {
	if !query.wantsCollectionLeaves() {
		return nil
	}
	named := slices.DeleteFunc(slices.Clone(query.specificIDs), func(id string) bool { return !isMember[id] })
	if len(named) == 0 {
		return nil
	}
	items, err := h.loadCompatItemsByContentIDs(ctx, session, named, nil)
	if err != nil {
		return err
	}
	for _, item := range items {
		if !isPlayableItemType(item.Type) {
			isMember[item.ContentID] = false
		}
	}
	return nil
}

// mixedEpisodeBrowser returns the episode browse when a search lists Episode
// beside other types, such as IncludeItemTypes=Episode,Movie; Ids narrow both
// parts. The media_items browse serves the other types but holds no episodes
// (#4257, #4546). Favorites or an Ids lookup without a type filter ask for
// every type, as in Jellyfin, so they list episodes too (#5331); a plain
// browse without a type filter keeps to the media_items types. As in Jellyfin,
// a type filter at the user root and an IncludeItemTypes that names Episode
// under a library ParentId search recursively even without Recursive. A
// non-recursive library browse whose Episode comes only from an
// ExcludeItemTypes filter, or from no type filter, lists the library's direct
// children, which are never episodes.
func (h *ItemsHandler) mixedEpisodeBrowser(query itemsQuery) (episodeBrowser, bool) {
	listsEpisode := (len(query.itemTypes) >= 2 && slices.Contains(query.itemTypes, compatEpisodeType)) ||
		(!query.hasItemTypeFilter && (query.isFavorite || len(query.specificIDs) > 0))
	if (!query.recursive && query.parentLibraryID > 0 && !query.includesEpisode) || !listsEpisode || !query.allowsVideo() {
		return nil, false
	}
	repo, ok := h.episodeRepo.(episodeBrowser)
	return repo, ok
}

// writeEpisodeModelsPage maps a resolved set of episode models to Jellyfin
// baseItemDTOs and writes them as an /Items page. It is the shared downstream
// half of the episode-listing paths: writeSeriesEpisodesResponse feeds it the
// whole series (or a single season), while writeAdjacentEpisodesResponse feeds
// it only the bounded prev/self/next window. seasons is used solely for season
// title/ID hydration; episodeModels carries the rows actually rendered.
func (h *ItemsHandler) writeEpisodeModelsPage(w http.ResponseWriter, r *http.Request, session *Session, query itemsQuery, seriesID string, seasons []upstreamSeason, episodeModels []*models.Episode, page bool) {
	h.rememberSeasonImages(seasons, seriesID)

	seasonTitleByID := make(map[string]string, len(seasons))
	seasonTitleByNumber := make(map[int]string, len(seasons))
	seasonIDByNumber := make(map[int]string, len(seasons))
	for _, season := range seasons {
		seasonTitleByID[season.ContentID] = season.Title
		seasonTitleByNumber[season.SeasonNumber] = season.Title
		seasonIDByNumber[season.SeasonNumber] = season.ContentID
	}

	if query.totalOverride == nil {
		sort.SliceStable(episodeModels, func(i, j int) bool {
			if episodeModels[i] == nil || episodeModels[j] == nil {
				return episodeModels[i] != nil
			}
			if episodeModels[i].SeasonNumber == episodeModels[j].SeasonNumber {
				return episodeModels[i].EpisodeNumber < episodeModels[j].EpisodeNumber
			}
			return episodeModels[i].SeasonNumber < episodeModels[j].SeasonNumber
		})
	}
	episodeModels = compactEpisodeModels(episodeModels)
	if query.seasonNumber != nil {
		episodeModels = slices.DeleteFunc(episodeModels, func(e *models.Episode) bool { return e.SeasonNumber != *query.seasonNumber })
	}
	if query.sortExplicit && query.totalOverride == nil {
		slices.SortStableFunc(episodeModels, func(a, b *models.Episode) int {
			switch query.episodeSort() {
			case catalog.BrowseSortTitle:
				return strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title))
			case catalog.BrowseSortCreatedAt:
				return a.CreatedAt.Compare(b.CreatedAt)
			case catalog.BrowseSortReleaseDate:
				if a.AirDate != nil && b.AirDate != nil {
					return a.AirDate.Compare(*b.AirDate)
				}
			}
			return 0
		})
		if query.order == catalog.BrowseOrderDescending {
			slices.Reverse(episodeModels)
		}
	}
	episodeModels = trimEpisodesFromStartItem(episodeModels, query.startItemID, h.codec)
	total := len(episodeModels)
	if page {
		episodeModels = slicePage(episodeModels, query.startIndex, query.limit)
		if query.limit == 0 {
			episodeModels = nil
		}
	}

	contentIDs := contentIDsFromEpisodes(episodeModels)
	favorites, progress, err := resolveUserStateForContentIDs(r.Context(), session, h.userData, contentIDs)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	episodeTargets, err := h.fetchCompatEpisodeTargetsByContentIDsWithDurations(r.Context(), session, contentIDs, nil)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}

	// When detail-level fields are requested (Fields=MediaSources, MediaStreams,
	// Chapters, People), fetch every episode's detail in a single batched call
	// via the catalog's hoisted path, instead of fanning out one
	// GetItemDetail per episode. This eliminates ~5×N redundant series-level
	// lookups (parent series row, localization, credits, version preference,
	// backdrop presign) for an N-episode series.
	var episodeDetails map[string]*upstreamItemDetail
	if query.needsDetailFields && h.detailSvc != nil {
		filter := h.resolveAccessFilter(r.Context(), session)
		details, detailErr := h.detailSvc.GetEpisodeDetailsForSeries(r.Context(), seriesID, contentIDs, filter)
		if detailErr != nil {
			writeCompatUpstreamError(w, detailErr)
			return
		}
		episodeDetails = make(map[string]*upstreamItemDetail, len(details))
		for contentID, detail := range details {
			upstream := itemDetailToUpstream(detail)
			episodeDetails[contentID] = &upstream
		}
	}

	items := make([]baseItemDTO, 0, len(episodeModels))
	for _, episode := range episodeModels {
		if query.needsDetailFields {
			if detail, ok := episodeDetails[episode.ContentID]; ok && detail != nil {
				h.rememberDetailImages(*detail)
				dto := h.mapper.itemFromDetailWithFields(*detail, favorites[episode.ContentID], progress[episode.ContentID], query.requestedFields)
				dto.SeasonName = firstNonEmpty(seasonTitleByID[episode.SeasonID], seasonTitleByNumber[episode.SeasonNumber])
				if dto.SeasonID == "" {
					if seasonID := firstNonEmpty(episode.SeasonID, seasonIDByNumber[episode.SeasonNumber]); seasonID != "" {
						dto.SeasonID = h.codec.EncodeStringID(EncodedIDSeason, seasonID)
					}
				}
				if dto.ParentID == "" {
					dto.ParentID = dto.SeasonID
				}
				if dto.SeriesID == "" {
					dto.SeriesID = h.codec.EncodeStringID(EncodedIDItem, seriesID)
				}
				if target, ok := episodeTargets[episode.ContentID]; ok {
					h.applyCompatEpisodeTarget(&dto, target)
				}
				items = append(items, dto)
				continue
			}
		}

		upstreamEpisode := modelEpisodeToUpstream(episode, seriesID)
		if target, ok := episodeTargets[episode.ContentID]; ok {
			upstreamEpisode.StillURL = firstNonEmpty(target.Item.StillURL, target.Item.PosterURL, upstreamEpisode.StillURL)
			upstreamEpisode.SeriesTitle = firstNonEmpty(target.Item.SeriesTitle, upstreamEpisode.SeriesTitle)
			upstreamEpisode.HasMediaFiles = target.Item.HasMediaFiles
			upstreamEpisode.DurationSeconds = target.Item.DurationSeconds
		}
		dto := h.mapper.episodeFromUpstream(upstreamEpisode, favorites[episode.ContentID], progress[episode.ContentID])
		dto.SeasonName = firstNonEmpty(seasonTitleByID[episode.SeasonID], seasonTitleByNumber[episode.SeasonNumber])
		if dto.SeasonID == "" {
			if seasonID := seasonIDByNumber[episode.SeasonNumber]; seasonID != "" {
				dto.SeasonID = h.codec.EncodeStringID(EncodedIDSeason, seasonID)
			}
		}
		dto.ParentID = dto.SeasonID
		dto.SeriesID = h.codec.EncodeStringID(EncodedIDItem, seriesID)
		if target, ok := episodeTargets[episode.ContentID]; ok {
			h.applyCompatEpisodeTarget(&dto, target)
		}
		items = append(items, dto)
	}

	startIndex := 0
	if page {
		startIndex = query.startIndex
	}
	h.applyListFileFields(r.Context(), session, items, query)
	applyItemsResponseOptions(items, query)
	if query.totalOverride != nil {
		total = *query.totalOverride
		startIndex = query.startIndex
	}
	if !query.enableTotalRecordCount {
		total = 0
	}
	writeJSON(w, http.StatusOK, queryResultDTO{
		Items:            items,
		TotalRecordCount: total,
		StartIndex:       startIndex,
	})
}

// writeAdjacentEpisodesResponse serves the AdjacentTo case of
// GET /Shows/{id}/Episodes: it resolves the referenced episode and returns it
// together with its immediate previous/next neighbors (at most three items,
// crossing season boundaries) via a bounded index seek. This intentionally
// returns a prev/self/next window rather than Jellyfin's exact AdjacentTo
// shape — it satisfies Wholphin's autoplay/skip use without paying the cost of
// loading and mapping every episode of the series.
//
// When the bounded repo path is unavailable (no direct episode repo) or the
// AdjacentTo id cannot be decoded/resolved, it falls back to the full-series
// listing so behavior is never worse than before AdjacentTo was honored.
func (h *ItemsHandler) writeAdjacentEpisodesResponse(w http.ResponseWriter, r *http.Request, session *Session, query itemsQuery, seriesID string) {
	if h.episodeRepo == nil {
		h.writeSeriesEpisodesResponse(w, r, session, query, seriesID, "", false)
		return
	}

	targetContentID, err := decodeItemID(h.codec, query.adjacentTo)
	if err != nil || targetContentID == "" {
		h.writeSeriesEpisodesResponse(w, r, session, query, seriesID, "", false)
		return
	}

	targets, err := h.episodeRepo.GetByIDs(r.Context(), []string{targetContentID})
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	var target *models.Episode
	for _, ep := range targets {
		if ep != nil && ep.ContentID == targetContentID {
			target = ep
			break
		}
	}
	if target == nil {
		// Unknown episode: return an empty page rather than the whole series.
		writeJSON(w, http.StatusOK, queryResultDTO{Items: []baseItemDTO{}, TotalRecordCount: 0, StartIndex: 0})
		return
	}
	if target.SeriesID != seriesID {
		// Malformed request: the AdjacentTo episode belongs to a different series
		// than the {id} path. Returning that other series' neighbors mislabeled
		// with this series' ID would be silently wrong, so return an empty page.
		writeJSON(w, http.StatusOK, queryResultDTO{Items: []baseItemDTO{}, TotalRecordCount: 0, StartIndex: 0})
		return
	}

	episodeModels, err := h.episodeRepo.ListAdjacentInSeriesFor(r.Context(), target.SeriesID, target.SeasonNumber, target.EpisodeNumber, h.resolveAccessFilter(r.Context(), session))
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}

	seasons, err := h.content.ListSeasons(r.Context(), session, seriesID, nil)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}

	h.writeEpisodeModelsPage(w, r, session, query, seriesID, seasons, episodeModels, false)
}

// HandleNextUp serves GET /Shows/NextUp.
func (h *ItemsHandler) HandleNextUp(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}
	qp := newCaseInsensitiveQuery(r.URL.Query())
	if userID := qp.Get("UserId"); userID != "" && !validatePseudoUser(w, userID, session) {
		return
	}

	query := h.parseItemsQuery(r)

	q := catalog.NextUpQuery{
		UserID:          session.StreamAppUserID,
		ProfileID:       session.ProfileID,
		AccessFilter:    h.resolveAccessFilter(r.Context(), session),
		Limit:           pageFetchLimit(query.startIndex, query.limit), // fetch enough to paginate
		EnableResumable: parseBool(qp.Get("enableResumable"), false),
	}

	// Parse SeriesId filter
	if rawSeriesID := strings.TrimSpace(qp.Get("SeriesId")); rawSeriesID != "" {
		seriesID, err := decodeItemID(h.codec, rawSeriesID)
		if err != nil {
			writeError(w, http.StatusNotFound, "NotFound", "Series not found")
			return
		}
		q.SeriesID = seriesID
	}

	// Parse date cutoff
	if rawCutoff := qp.Get("nextUpDateCutoff"); rawCutoff != "" {
		if t, err := time.Parse(time.RFC3339, rawCutoff); err == nil {
			q.DateCutoff = &t
		}
	}

	q.RankByRelease = h.nextUpNewReleasesFirst(r.Context(), session)

	results, err := h.nextUpRepo.ListNextUp(r.Context(), q)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}

	h.writeNextUpResponse(w, r, session, results, query)
}

// nextUpNewReleasesFirst reads the profile's ui.next_up_new_releases_first,
// so Jellyfin clients see Next Up in the order Silo's Home uses, including the
// administrator's default for a profile that has not chosen. Without a store,
// or when the read fails, it is the default, off.
func (h *ItemsHandler) nextUpNewReleasesFirst(ctx context.Context, session *Session) bool {
	if h.storeProvider == nil || session.ProfileID == "" {
		return false
	}
	store, err := h.storeProvider.ForUser(ctx, session.StreamAppUserID)
	if err != nil {
		return false
	}
	return access.ResolveViewerPreferences(ctx, store, h.adminDefaults, session.ProfileID).NextUpNewReleasesFirst
}

// hidePlayedInLatest reads the profile's home.hide_watched_items, which
// Jellyfin clients see as HidePlayedInLatest, so Latest hides watched items
// the way Silo's Home does. Without a store, or when the read fails, it is off.
func (h *ItemsHandler) hidePlayedInLatest(ctx context.Context, session *Session) bool {
	if h.storeProvider == nil || session.ProfileID == "" {
		return false
	}
	store, err := h.storeProvider.ForUser(ctx, session.StreamAppUserID)
	if err != nil {
		return false
	}
	return sections.HideWatchedItemsFromHome(ctx, store, session.ProfileID)
}

// writeNextUpResponse renders a slice of catalog.NextUpResult into the
// NextUp response shape. Upcoming has its own premiere-date query.
func (h *ItemsHandler) writeNextUpResponse(w http.ResponseWriter, r *http.Request, session *Session, results []catalog.NextUpResult, query itemsQuery) {
	contentIDs := contentIDsFromNextUpResults(results)
	favorites, progress, err := resolveUserStateForContentIDs(r.Context(), session, h.userData, contentIDs)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	episodeTargets, err := h.fetchCompatEpisodeTargetsByContentIDsWithDurations(r.Context(), session, contentIDs, nil)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}

	// The scan stays on list-level data (per-item GetItemDetail fanout over
	// the FULL next-up list was 5N DB roundtrips for users with long lists);
	// only the sliced page below is upgraded to detail when the client asked
	// for detail-level Fields — see upgradeProgressPageToDetail for why the
	// listing's MediaSources are load-bearing for Infuse/SenPlayer.
	pageIDs := make([]string, 0, len(results))
	items := make([]baseItemDTO, 0, len(results))
	for _, res := range results {
		target, ok := episodeTargets[res.ContentID]
		if !ok {
			continue
		}
		dto := h.mapper.itemFromList(target.Item, favorites[res.ContentID], progress[res.ContentID], query.requestedFields)
		h.applyCompatEpisodeTarget(&dto, target)
		pageIDs = append(pageIDs, res.ContentID)
		items = append(items, dto)
	}

	total := len(items)
	items = sliceBaseItems(items, query.startIndex, query.limit)
	pageIDs = slicePageIDs(pageIDs, query.startIndex, query.limit)
	if query.needsDetailFields {
		detailsByID := h.batchListItemDetails(r.Context(), session, pageIDs, nil, query.requestedFields)
		for i := range items {
			if i >= len(pageIDs) {
				break
			}
			detail := detailsByID[pageIDs[i]]
			if detail == nil {
				continue
			}
			h.rememberDetailImages(*detail)
			dto := h.mapper.itemFromDetailWithFields(*detail, favorites[pageIDs[i]], progress[pageIDs[i]], query.requestedFields)
			if target, ok := episodeTargets[pageIDs[i]]; ok {
				h.applyCompatEpisodeTarget(&dto, target)
			}
			items[i] = dto
		}
	}
	h.applyListFileFields(r.Context(), session, items, query)
	applyItemsResponseOptions(items, query)
	writeJSON(w, http.StatusOK, queryResultDTO{
		Items:            items,
		TotalRecordCount: total,
		StartIndex:       query.startIndex,
	})
}

// slicePageIDs applies sliceBaseItems' bounds to the parallel content-id
// slice so page positions stay aligned after StartIndex/Limit slicing.
func slicePageIDs(ids []string, startIndex, limit int) []string {
	return slicePage(ids, startIndex, limit)
}

// HandleUpcoming follows Jellyfin's UTC yesterday-and-later premiere window.
func (h *ItemsHandler) HandleUpcoming(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, 401, "Unauthorized", "Missing authentication token")
		return
	}
	query := h.parseItemsQuery(r)
	if userID := newCaseInsensitiveQuery(r.URL.Query()).Get("UserId"); userID != "" && !validatePseudoUser(w, userID, session) {
		return
	}
	repo, ok := h.episodeRepo.(interface {
		ListUpcoming(context.Context, time.Time, string, string, int, int, int, catalog.AccessFilter, bool) ([]*models.Episode, int, error)
	})
	if !ok {
		writeError(w, 503, "Unavailable", "Episode catalog unavailable")
		return
	}
	if raw := newCaseInsensitiveQuery(r.URL.Query()).Get("ParentId"); raw != "" && query.parentLibraryID == 0 && query.parentItemID == "" && query.parentSeasonID == "" {
		writeError(w, 404, "NotFound", "Parent not found")
		return
	}
	if raw := newCaseInsensitiveQuery(r.URL.Query()).Get("SeriesId"); raw != "" {
		seriesID, err := decodeItemID(h.codec, strings.TrimSpace(raw))
		if err != nil || seriesID == "" || (query.parentItemID != "" && query.parentItemID != seriesID) {
			writeError(w, 404, "NotFound", "Series not found")
			return
		}
		query.parentItemID = seriesID
	}
	since := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	episodes, total, err := repo.ListUpcoming(r.Context(), since, query.parentItemID, query.parentSeasonID, query.parentLibraryID, query.limit, query.startIndex, h.resolveAccessFilter(r.Context(), session), query.enableTotalRecordCount)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	ids := contentIDsFromEpisodes(episodes)
	hasFiles, err := h.episodeRepo.HasFilesByIDs(r.Context(), ids)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	favorites, progress, err := resolveUserStateForContentIDs(r.Context(), session, h.userData, ids)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	items := make([]baseItemDTO, 0, len(episodes))
	for _, ep := range episodes {
		items = append(items, h.mapper.episodeFromUpstream(modelEpisodeToUpstream(ep, ep.SeriesID), favorites[ep.ContentID], progress[ep.ContentID]))
	}
	if query.needsDetailFields {
		details := h.batchListItemDetails(r.Context(), session, ids, nil, query.requestedFields)
		for i, ep := range episodes {
			if detail := details[ep.ContentID]; detail != nil {
				items[i] = h.mapper.itemFromDetailWithFields(*detail, favorites[ep.ContentID], progress[ep.ContentID], query.requestedFields)
			}
		}
	}
	for i, ep := range episodes {
		applyPlayableLocation(&items[i], hasFiles[ep.ContentID])
	}
	h.applyListFileFields(r.Context(), session, items, query)
	applyItemsResponseOptions(items, query)
	writeJSON(w, 200, queryResultDTO{Items: items, TotalRecordCount: total, StartIndex: query.startIndex})
}

// HandleResume serves GET /UserItems/Resume.
func (h *ItemsHandler) HandleResume(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}
	query := h.parseItemsQuery(r)
	h.handleResumeResponse(w, r, session, query)
}

// HandleSearchHints serves GET /Search/Hints.
func (h *ItemsHandler) HandleSearchHints(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}

	q := newCaseInsensitiveQuery(r.URL.Query())
	query := strings.TrimSpace(q.Get("SearchTerm"))
	// Search hints are served by the catalog search provider (the same
	// Meilisearch-backed path as /Items media search), which does its own
	// short-term handling and result bounding, so the aux short-term gate is
	// intentionally NOT applied here — short titles ("Up", "It") stay
	// discoverable through type-ahead. The result cap is still clamped below.
	if query == "" {
		writeJSON(w, http.StatusOK, searchHintResultDTO{})
		return
	}

	limit := clampAuxSearchLimit(parsePositiveInt(q.Get("Limit"), auxSearchMaxResults))
	result, err := h.content.SearchItems(r.Context(), session, SearchItemsOptions{
		Query: query,
		Limit: limit,
	})
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	h.rememberListImages(result.Items)

	hints := make([]searchHintDTO, 0, len(result.Items))
	for _, item := range result.Items {
		id := h.mapper.itemFromList(item, false, nil, nil).ID
		hints = append(hints, searchHintDTO{
			ItemID:           id,
			ID:               id,
			Name:             item.Title,
			Type:             jellyfinItemType(item.Type),
			ProductionYear:   item.Year,
			RunTimeTicks:     runtimeTicks(item.DurationSeconds, item.Runtime),
			PrimaryImageTag:  tagValue(item.PosterURL),
			BackdropImageTag: tagValue(item.BackdropURL),
			Series:           item.SeriesTitle,
			Genres:           item.Genres,
		})
	}
	writeJSON(w, http.StatusOK, searchHintResultDTO{
		SearchHints:      hints,
		TotalRecordCount: result.Total,
	})
}

func (h *ItemsHandler) handleLibraryItem(w http.ResponseWriter, r *http.Request, session *Session, libraryID int) {
	libraries, err := h.content.ListUserLibraries(r.Context(), session)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	for _, library := range libraries {
		if library.ID == libraryID {
			dto := h.mapper.viewFromLibrary(library)
			h.rememberLibraryImages(library, dto.ID)
			writeJSON(w, http.StatusOK, dto)
			return
		}
	}
	writeError(w, http.StatusNotFound, "NotFound", "Item not found")
}

// batchListItemDetails resolves detail payloads for a page of content IDs using
// the batched content path, falling back to per-item GetItemDetail only if the
// batch call itself errors. The returned map is keyed by content ID; ids absent
// from it could not be resolved to a detail and must be rendered from list data
// by the caller — matching the historical per-item GetItemDetail error → list
// fallback behavior. Individually-unresolvable ids (e.g. season rows, which the
// item-detail batch path does not handle) are simply absent and likewise fall
// back to list rendering rather than a per-item detail fetch. fields is the
// request's Fields, which the caller must also map the details with: the batch
// leaves out members no mapping of those fields reads. Returns nil for an
// empty input, and when the batch fails after ctx is done, since each per-item
// lookup would fail on the same context.
func (h *ItemsHandler) batchListItemDetails(ctx context.Context, session *Session, contentIDs []string, libraryID *int, fields map[string]bool) map[string]*upstreamItemDetail {
	if len(contentIDs) == 0 {
		return nil
	}
	if details, err := h.content.GetItemDetailsByIDs(ctx, session, contentIDs, libraryID, detailBatchOptions{Fields: fields}); err == nil {
		return details
	}
	if ctx.Err() != nil {
		return nil
	}
	details := make(map[string]*upstreamItemDetail, len(contentIDs))
	for _, id := range contentIDs {
		detail, derr := h.content.GetItemDetail(ctx, session, id, libraryID)
		if derr != nil || detail == nil {
			continue
		}
		details[id] = detail
	}
	return details
}

// appendEpisodePage adds to result, the media_items page of the types beside
// Episode, the episodes that follow them on query's page, and sets result.Total
// to both parts. Episodes join the page only once the other types run out: a
// page that ends short while HasMore is set has more of them after it. It
// returns the episodes' targets, keyed by content ID.
func (h *ItemsHandler) appendEpisodePage(ctx context.Context, session *Session, query, browseQuery itemsQuery, repo episodeBrowser, result *upstreamBrowseResponse) (map[string]compatEpisodeTarget, error) {
	episodeLimit := 0
	if query.countOnly {
		result.Items = nil
	} else if !result.HasMore {
		// The page as a whole keeps the browse's 1,000-row cap.
		episodeLimit = max(min(query.limit, compatBrowseMaxLimit)-len(result.Items), 0)
	}
	if episodeLimit == 0 && !query.enableTotalRecordCount {
		result.Total = 0
		return nil, nil
	}
	otherTotal, err := h.otherTypesTotal(ctx, session, query, browseQuery, result)
	if err != nil {
		return nil, err
	}
	episodeItems, targets, episodeTotal, _, err := h.browseEpisodeItems(ctx, session, query, repo, max(query.startIndex-otherTotal, 0), episodeLimit)
	if err != nil {
		return nil, err
	}
	result.Items = append(slices.Clip(result.Items), episodeItems...)
	result.Total = 0
	if query.enableTotalRecordCount {
		result.Total = otherTotal + episodeTotal
	}
	return targets, nil
}

// otherTypesTotal returns how many items of the types beside Episode match
// query. result is their page, which already carries the count when the
// request asked for one. Otherwise a page that ran out of them ends at the
// count, and only an empty page past StartIndex 0 needs a separate count.
func (h *ItemsHandler) otherTypesTotal(ctx context.Context, session *Session, query, browseQuery itemsQuery, result *upstreamBrowseResponse) (int, error) {
	if query.enableTotalRecordCount {
		return result.Total, nil
	}
	if len(result.Items) > 0 || query.startIndex == 0 {
		return query.startIndex + len(result.Items), nil
	}
	countQuery := browseQuery
	countQuery.countOnly = true
	countQuery.limit = 1
	countQuery.enableTotalRecordCount = true
	counted, err := h.content.BrowseItems(ctx, session, buildBrowseParams(countQuery))
	if err != nil {
		return 0, err
	}
	return counted.Total, nil
}

func (h *ItemsHandler) handleBrowseItems(w http.ResponseWriter, r *http.Request, session *Session, query itemsQuery) {
	query, ok, err := h.idsUnderParent(r.Context(), session, query)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	if !ok {
		writeJSON(w, http.StatusOK, emptyQueryResult(query.startIndex))
		return
	}
	if repo, ok := h.episodeOnlyBrowser(query); ok {
		h.handleEpisodeBrowse(w, r, session, query, repo)
		return
	}
	// A list naming Episode beside other types browses the other types here and
	// pages the episodes after them, in the requested sort within each part.
	browseQuery := query
	episodeRepo, mixed := h.mixedEpisodeBrowser(query)
	if mixed {
		browseQuery = withoutEpisodeType(query)
	}
	// Limit=0 asks only for TotalRecordCount (Wholphin's letter jump); the
	// catalog treats a zero limit as its default page, so fetch one row.
	countOnly := query.countOnly
	if countOnly {
		browseQuery.limit = 1
	}
	result, err := h.content.BrowseItems(r.Context(), session, buildBrowseParams(browseQuery))
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	var mixedTargets map[string]compatEpisodeTarget
	if mixed {
		if mixedTargets, err = h.appendEpisodePage(r.Context(), session, query, browseQuery, episodeRepo, result); err != nil {
			writeCompatUpstreamError(w, err)
			return
		}
	}
	if countOnly {
		total := result.Total
		if !query.enableTotalRecordCount {
			total = 0
		}
		writeJSON(w, http.StatusOK, queryResultDTO{Items: []baseItemDTO{}, TotalRecordCount: total, StartIndex: query.startIndex})
		return
	}
	h.rememberListImages(result.Items)

	contentIDs := contentIDsFromListItems(result.Items)
	favorites, progress, err := resolveUserStateForContentIDs(r.Context(), session, h.userData, contentIDs)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	// A mixed browse's media_items page holds no episodes, so its episode
	// targets are the paged episodes' own.
	episodeTargets := mixedTargets
	if !mixed {
		episodeTargets, err = h.fetchCompatEpisodeTargetsByContentIDs(r.Context(), session, episodeContentIDsFromListItems(result.Items), libraryIDPtr(query.parentLibraryID))
		if err != nil {
			writeCompatUpstreamError(w, err)
			return
		}
	}

	// Encode library ID for the ParentId field on each item. A paged episode
	// keeps its season as parent, as the Episode-only browse returns it.
	var libraryParentID string
	if query.parentLibraryID > 0 {
		libraryParentID = h.codec.EncodeIntID(EncodedIDLibrary, int64(query.parentLibraryID))
	}

	var detailsByID map[string]*upstreamItemDetail
	if query.needsDetailFields {
		detailsByID = h.batchListItemDetails(r.Context(), session, contentIDs, libraryIDPtr(query.parentLibraryID), query.requestedFields)
	}

	items := make([]baseItemDTO, 0, len(result.Items))
	for _, item := range result.Items {
		if query.needsDetailFields {
			if detail, ok := detailsByID[item.ContentID]; ok && detail != nil {
				h.rememberDetailImages(*detail)
				dto := h.mapper.itemFromDetailWithFields(*detail, favorites[detail.ContentID], progress[detail.ContentID], query.requestedFields)
				if _, paged := mixedTargets[detail.ContentID]; libraryParentID != "" && !paged {
					dto.ParentID = libraryParentID
				}
				if target, ok := episodeTargets[detail.ContentID]; ok {
					h.applyCompatEpisodeTarget(&dto, target)
				}
				items = append(items, dto)
				continue
			}
		}
		dto := h.mapper.itemFromList(item, favorites[item.ContentID], progress[item.ContentID], query.requestedFields)
		if _, paged := mixedTargets[item.ContentID]; libraryParentID != "" && !paged {
			dto.ParentID = libraryParentID
		}
		if target, ok := episodeTargets[item.ContentID]; ok {
			h.applyCompatEpisodeTarget(&dto, target)
		}
		items = append(items, dto)
	}
	h.applyListFileFields(r.Context(), session, items, query)
	applyItemsResponseOptions(items, query)
	writeJSON(w, http.StatusOK, queryResultDTO{
		Items:            items,
		TotalRecordCount: result.Total,
		StartIndex:       query.startIndex,
	})
}

func (h *ItemsHandler) handleFavoriteItems(w http.ResponseWriter, r *http.Request, session *Session, query itemsQuery) {
	if repo, ok := h.episodeOnlyBrowser(query); ok {
		h.handleEpisodeBrowse(w, r, session, query, repo)
		return
	}
	// Favorites below come from media_items, which holds no episodes, so a list
	// naming Episode beside other types takes the mixed browse (#4546).
	if _, ok := h.mixedEpisodeBrowser(query); ok {
		h.handleBrowseItems(w, r, session, query)
		return
	}
	// Client requested specific types (e.g. Playlist, BoxSet, Video) that all
	// mapped to nothing — return empty rather than returning all favorites.
	if query.hasItemTypeFilter && len(query.itemTypes) == 0 {
		writeJSON(w, http.StatusOK, queryResultDTO{
			Items:            []baseItemDTO{},
			TotalRecordCount: 0,
			StartIndex:       query.startIndex,
		})
		return
	}

	// Push the supported browse filters (type, library, sort, genre, name
	// prefix, max content rating) into a single SQL query that JOINs
	// user_favorites with media_items. This replaces the legacy fetch-all-
	// then-filter path that pulled up to 10,000 favorites into memory before
	// applying browse filters (audit 2026-05-01 §3.6 / catalog SQL plan
	// task 4.2).
	if !h.catalogUserState && favoriteBrowseFiltersSupportedBySQL(query) {
		h.handleBrowseItems(w, r, session, query)
		return
	}
	if favoriteItemsNeedBrowseFilters(query) && h.browseRepo != nil && favoriteBrowseFiltersSupportedBySQL(query) {
		access := h.resolveAccessFilter(r.Context(), session)
		filters := catalog.BrowseFavoritesFilters{
			UserID:             session.StreamAppUserID,
			ProfileID:          session.ProfileID,
			ItemType:           strings.Join(query.itemTypes, ","),
			Genre:              query.genreName,
			NamePrefix:         query.namePrefix,
			LibraryID:          query.parentLibraryID,
			AllowedLibraryIDs:  access.AllowedLibraryIDs,
			DisabledLibraryIDs: access.DisabledLibraryIDs,
			MaturityLimits:     clampMaturityLimits(access.MaturityLimits, query.maxOfficialRating),
			ExcludedMediaTypes: access.ExcludedMediaTypes,
			SortField:          query.sort,
			SortOrder:          query.order,
			Limit:              query.limit,
			Offset:             query.startIndex,
		}
		result, err := h.browseRepo.BrowseFavorites(r.Context(), filters)
		if err != nil {
			writeCompatUpstreamError(w, err)
			return
		}

		listItems := make([]upstreamListItem, 0, len(result.Items))
		for _, mi := range result.Items {
			listItems = append(listItems, mediaItemToListItem(mi))
		}
		presignCompatListItems(r.Context(), h.detailSvc, listItems)
		fillListItemDurations(r.Context(), h.durationSrc, listItems)
		h.rememberListImages(listItems)

		progress, progressErr := resolveProgressForContentIDs(r.Context(), session, h.userData, contentIDsFromListItems(listItems))
		if progressErr != nil {
			writeCompatUpstreamError(w, progressErr)
			return
		}
		items := make([]baseItemDTO, 0, len(listItems))
		for _, item := range listItems {
			items = append(items, h.mapper.itemFromList(item, true, progress[item.ContentID], query.requestedFields))
		}
		h.applyListFileFields(r.Context(), session, items, query)
		applyItemsResponseOptions(items, query)
		writeJSON(w, http.StatusOK, queryResultDTO{
			Items:            items,
			TotalRecordCount: result.Total,
			StartIndex:       query.startIndex,
		})
		return
	}

	favoriteLimit := max(query.limit+query.startIndex, 200)
	if favoriteItemsNeedBrowseFilters(query) {
		favoriteLimit = 10000
	}
	favoriteItems, err := h.userData.ListFavorites(r.Context(), session, favoriteLimit, 0)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}

	if favoriteItemsNeedBrowseFilters(query) {
		contentIDs := contentIDsFromListItems(favoriteItems)
		if len(contentIDs) == 0 {
			writeJSON(w, http.StatusOK, queryResultDTO{
				Items:            []baseItemDTO{},
				TotalRecordCount: 0,
				StartIndex:       query.startIndex,
			})
			return
		}
		params := buildBrowseParams(query)
		params.Del("offset")
		params.Set("offset", strconv.Itoa(query.startIndex))
		params.Set("content_ids", strings.Join(contentIDs, ","))
		result, browseErr := h.content.BrowseItems(r.Context(), session, params)
		if browseErr != nil {
			writeCompatUpstreamError(w, browseErr)
			return
		}
		h.rememberListImages(result.Items)

		progress, progressErr := resolveProgressForContentIDs(r.Context(), session, h.userData, contentIDsFromListItems(result.Items))
		if progressErr != nil {
			writeCompatUpstreamError(w, progressErr)
			return
		}
		items := make([]baseItemDTO, 0, len(result.Items))
		for _, item := range result.Items {
			items = append(items, h.mapper.itemFromList(item, true, progress[item.ContentID], query.requestedFields))
		}
		h.applyListFileFields(r.Context(), session, items, query)
		applyItemsResponseOptions(items, query)
		writeJSON(w, http.StatusOK, queryResultDTO{
			Items:            items,
			TotalRecordCount: result.Total,
			StartIndex:       query.startIndex,
		})
		return
	}

	if len(query.itemTypes) > 0 {
		typeSet := make(map[string]bool, len(query.itemTypes))
		for _, t := range query.itemTypes {
			typeSet[strings.ToLower(t)] = true
		}
		filtered := favoriteItems[:0]
		for _, item := range favoriteItems {
			if typeSet[strings.ToLower(item.Type)] {
				filtered = append(filtered, item)
			}
		}
		favoriteItems = filtered
	}

	h.rememberListImages(favoriteItems)

	progress, err := resolveProgressForContentIDs(r.Context(), session, h.userData, contentIDsFromListItems(favoriteItems))
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	items := make([]baseItemDTO, 0, len(favoriteItems))
	for _, item := range favoriteItems {
		items = append(items, h.mapper.itemFromList(item, true, progress[item.ContentID], nil))
	}
	total := len(items)
	items = sliceBaseItems(items, query.startIndex, query.limit)
	h.applyListFileFields(r.Context(), session, items, query)
	applyItemsResponseOptions(items, query)
	writeJSON(w, http.StatusOK, queryResultDTO{
		Items:            items,
		TotalRecordCount: total,
		StartIndex:       query.startIndex,
	})
}

func (h *ItemsHandler) handleSearchItems(w http.ResponseWriter, r *http.Request, session *Session, query itemsQuery) {
	result, err := h.content.SearchItems(r.Context(), session, SearchItemsOptions{
		Query:     query.searchTerm,
		ItemTypes: searchItemTypesForQuery(query),
		Limit:     query.limit,
		Offset:    query.startIndex,
		LibraryID: libraryIDPtr(query.parentLibraryID),
		SkipTotal: !query.enableTotalRecordCount,
	})
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	h.rememberListImages(result.Items)

	contentIDs := contentIDsFromListItems(result.Items)
	favorites, progress, err := resolveUserStateForContentIDs(r.Context(), session, h.userData, contentIDs)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	episodeTargets, err := h.fetchCompatEpisodeTargetsByContentIDs(r.Context(), session, episodeContentIDsFromListItems(result.Items), nil)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	// Encode library ID for the ParentId field on each item (empty for global search).
	var libraryParentID string
	if query.parentLibraryID > 0 {
		libraryParentID = h.codec.EncodeIntID(EncodedIDLibrary, int64(query.parentLibraryID))
	}

	var detailsByID map[string]*upstreamItemDetail
	if query.needsDetailFields {
		detailsByID = h.batchListItemDetails(r.Context(), session, contentIDs, libraryIDPtr(query.parentLibraryID), query.requestedFields)
	}

	items := make([]baseItemDTO, 0, len(result.Items))
	for _, item := range result.Items {
		if query.needsDetailFields {
			if detail, ok := detailsByID[item.ContentID]; ok && detail != nil {
				h.rememberDetailImages(*detail)
				dto := h.mapper.itemFromDetailWithFields(*detail, favorites[detail.ContentID], progress[detail.ContentID], query.requestedFields)
				if libraryParentID != "" {
					dto.ParentID = libraryParentID
				}
				if target, ok := episodeTargets[detail.ContentID]; ok {
					h.applyCompatEpisodeTarget(&dto, target)
				}
				items = append(items, dto)
				continue
			}
		}

		dto := h.mapper.itemFromList(item, favorites[item.ContentID], progress[item.ContentID], query.requestedFields)
		if libraryParentID != "" {
			dto.ParentID = libraryParentID
		}
		if target, ok := episodeTargets[item.ContentID]; ok {
			h.applyCompatEpisodeTarget(&dto, target)
		}
		items = append(items, dto)
	}
	h.applyListFileFields(r.Context(), session, items, query)
	applyItemsResponseOptions(items, query)
	writeJSON(w, http.StatusOK, queryResultDTO{
		Items:            items,
		TotalRecordCount: result.Total,
		StartIndex:       query.startIndex,
	})
}

func (h *ItemsHandler) handleSpecificItems(w http.ResponseWriter, r *http.Request, session *Session, query itemsQuery) {
	// Jellyfin returns every named item when Limit is absent, so neither path
	// below applies parseItemsQuery's default page size, which is for item
	// browsing. The catalog browse still caps a page at compatBrowseMaxLimit.
	if len(query.specificCollectionIDs) == 0 && !idsRequestCollectionsView(r) && (query.hasIntersectingFilters() || query.hasItemTypeFilter || query.isFavorite || query.isPlayed != nil || query.isResumable || query.searchTerm != "" || query.sortExplicit) {
		if query.limitDefaulted {
			query.limit = len(query.specificIDs)
		}
		h.handleBrowseItems(w, r, session, query)
		return
	}
	if len(query.specificCollectionIDs) > 0 || idsRequestCollectionsView(r) {
		ids, err := h.filteredSpecificMediaIDs(r.Context(), session, query)
		if err != nil {
			writeCompatUpstreamError(w, err)
			return
		}
		query.specificIDs = ids
	}
	favorites, progress, err := resolveUserStateForContentIDs(r.Context(), session, h.userData, query.specificIDs)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}

	items := make([]baseItemDTO, 0, len(query.specificIDs))
	savedMode := savedCompatSubtitleMode(r.Context(), h.storeProvider, session)
	details, err := h.specificItemDetails(r.Context(), session, query.specificIDs, libraryIDPtr(query.parentLibraryID), query.requestedFields)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	for _, detail := range details {
		h.rememberDetailImages(*detail)
		dto := h.mapper.itemFromDetailWithFields(*detail, favorites[detail.ContentID], progress[detail.ContentID], query.requestedFields)
		if query.requestedFields == nil {
			// Without Fields the mapper fills every list field, as for item
			// detail; a list leaves out the empty ones nobody asked for.
			dropUnrequestedEmptyLists(&dto, func(string) bool { return false })
		}
		if query.mediaTypesExplicit && !query.mediaTypesSet[strings.ToLower(dto.MediaType)] {
			continue
		}
		h.populateDetailSubtitles(r.Context(), detail, &dto, savedMode)
		items = append(items, dto)
	}

	// Ids= may also reference collections (BoxSet route IDs handed out by the
	// collections listing); append their DTOs so clients can re-hydrate them.
	boxSets, err := h.boxSetsByIDs(r.Context(), session, query.specificCollectionIDs)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	for _, boxSet := range boxSets {
		if matchesSpecificCollection(boxSet, query) {
			items = append(items, boxSet)
		}
	}

	// Ids= may also reference the synthetic Collections view; prepend its DTO so
	// clients re-hydrate the CollectionFolder the same way as a real library.
	if idsRequestCollectionsView(r) && matchesSpecificCollection(h.collectionsView(), query) {
		libraries, err := h.content.ListUserLibraries(r.Context(), session)
		if err != nil {
			writeCompatUpstreamError(w, err)
			return
		}
		if h.collectionsViewVisible(r.Context(), libraries) {
			items = append([]baseItemDTO{h.collectionsView()}, items...)
		}
	}

	if query.sortExplicit && query.sort == catalog.BrowseSortTitle {
		sort.SliceStable(items, func(i, j int) bool {
			left := strings.ToLower(cmp.Or(items[i].SortName, items[i].Name))
			right := strings.ToLower(cmp.Or(items[j].SortName, items[j].Name))
			if query.order == catalog.BrowseOrderDescending {
				return left > right
			}
			return left < right
		})
	}
	total := len(items)
	if !query.enableTotalRecordCount {
		total = 0
	}
	if query.limitDefaulted {
		query.limit = len(items)
	}
	// Limit=0 asks only for TotalRecordCount; slicePage reads a zero limit as
	// no limit.
	if query.countOnly {
		items = items[:0]
	}
	items = slicePage(items, query.startIndex, query.limit)
	h.applyListFileFields(r.Context(), session, items, query)
	applyItemsResponseOptions(items, query)
	writeJSON(w, http.StatusOK, queryResultDTO{Items: items, TotalRecordCount: total, StartIndex: query.startIndex})
}

// specificItemDetails returns the details of an Ids list in its order. One
// batch serves the movies, series, and episodes; GetItemDetail serves what the
// batch leaves out, such as seasons, or every id when the batch fails. An id
// GetItemDetail answers 404 for is left out, and any other error fails the
// list. fields is the request's Fields, as for batchListItemDetails; the
// details keep their subtitle defaults, which the Ids list renders.
func (h *ItemsHandler) specificItemDetails(ctx context.Context, session *Session, contentIDs []string, libraryID *int, fields map[string]bool) ([]*upstreamItemDetail, error) {
	batch, batchErr := h.content.GetItemDetailsByIDs(ctx, session, contentIDs, libraryID, detailBatchOptions{Fields: fields, SubtitleDefaults: true})
	if batchErr != nil {
		batch = nil
	}
	details := make([]*upstreamItemDetail, 0, len(contentIDs))
	for _, contentID := range contentIDs {
		detail := batch[contentID]
		var err error
		if detail == nil {
			detail, err = h.content.GetItemDetail(ctx, session, contentID, libraryID)
		}
		switch {
		case isHTTPStatus(err, http.StatusNotFound):
			// Left out of the list.
		case err != nil:
			return nil, err
		case detail != nil:
			details = append(details, detail)
		}
	}
	return details, nil
}

// handlePlayedItems serves IsPlayed=True requests by querying completed
// progress entries directly, rather than browsing the entire catalog and
// post-filtering. This avoids the pathological 3+ second scan when few
// items match.
func (h *ItemsHandler) handlePlayedItems(w http.ResponseWriter, r *http.Request, session *Session, query itemsQuery) {
	if h.userData == nil {
		writeJSON(w, http.StatusOK, queryResultDTO{
			Items:            []baseItemDTO{},
			TotalRecordCount: 0,
			StartIndex:       query.startIndex,
		})
		return
	}
	if query.mediaTypesExplicit && !query.mediaTypesSet["video"] {
		writeJSON(w, http.StatusOK, queryResultDTO{
			Items:            []baseItemDTO{},
			TotalRecordCount: 0,
			StartIndex:       query.startIndex,
		})
		return
	}

	typeSet := make(map[string]bool, len(query.itemTypes))
	for _, t := range query.itemTypes {
		typeSet[strings.ToLower(t)] = true
	}

	libraryID := libraryIDPtr(query.parentLibraryID)
	items, total, err := h.loadProgressPage(r.Context(), session, "completed", query, typeSet, libraryID)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	h.applyListFileFields(r.Context(), session, items, query)
	applyItemsResponseOptions(items, query)

	writeJSON(w, http.StatusOK, queryResultDTO{
		Items:            items,
		TotalRecordCount: total,
		StartIndex:       query.startIndex,
	})
}

func (h *ItemsHandler) handleResumeResponse(w http.ResponseWriter, r *http.Request, session *Session, query itemsQuery) {
	if h.userData == nil {
		writeJSON(w, http.StatusOK, queryResultDTO{
			Items:            []baseItemDTO{},
			TotalRecordCount: 0,
			StartIndex:       query.startIndex,
		})
		return
	}
	if query.mediaTypesExplicit && !query.mediaTypesSet["video"] {
		writeJSON(w, http.StatusOK, queryResultDTO{
			Items:            []baseItemDTO{},
			TotalRecordCount: 0,
			StartIndex:       query.startIndex,
		})
		return
	}

	typeSet := make(map[string]bool, len(query.itemTypes))
	for _, t := range query.itemTypes {
		typeSet[strings.ToLower(t)] = true
	}

	// Fast path: when the native sections subsystem is wired, serve Continue
	// Watching through the hard-capped continue-watching fetcher instead of
	// loadProgressPage's unbounded scan. loadProgressPage re-paginates the
	// entire in-progress list (and re-derives superseded/completed history per
	// batch) whenever EnableTotalRecordCount=true or the visible count is under
	// the limit; the fetcher caps scanning at continueProgressMaxScanned and
	// filters via the indexed home-dismissal index. The native "watching" scope
	// returns movies+episodes, so we take the fast path whenever the request is
	// unconstrained OR asks for Movie/Episode (which covers the dominant traffic
	// — clients overwhelmingly send IncludeItemTypes including Movie+Episode);
	// loadResumeViaSections applies the IncludeItemTypes set as a post-filter so
	// narrower requests are still honored. Requests scoped only to types the
	// watching scope cannot serve (e.g. Series/Season-only) fall through to
	// loadProgressPage below.
	// A series or season ParentId reads that series' episodes, not the
	// profile's recent progress, so an episode watched long ago still resumes.
	if query.scopesProgressToParent() {
		items, total, err := h.loadParentResume(r.Context(), session, query, typeSet)
		if err != nil {
			writeCompatUpstreamError(w, err)
			return
		}
		h.applyListFileFields(r.Context(), session, items, query)
		applyItemsResponseOptions(items, query)
		writeJSON(w, http.StatusOK, queryResultDTO{
			Items:            items,
			TotalRecordCount: total,
			StartIndex:       query.startIndex,
		})
		return
	}

	if h.sectionsFetcher != nil && (len(typeSet) == 0 || typeSet["episode"] || typeSet["movie"]) {
		items, total, err := h.loadResumeViaSections(r.Context(), session, query, typeSet)
		if err == nil {
			h.applyListFileFields(r.Context(), session, items, query)
			applyItemsResponseOptions(items, query)
			writeJSON(w, http.StatusOK, queryResultDTO{
				Items:            items,
				TotalRecordCount: total,
				StartIndex:       query.startIndex,
			})
			return
		}
		slog.WarnContext(r.Context(), "jellycompat: resume via sections failed, falling back to progress scan", "component", "jellycompat", "error", err)
	}

	items, total, err := h.loadProgressPage(r.Context(), session, "in_progress", query, typeSet, libraryIDPtr(query.parentLibraryID))
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	h.applyListFileFields(r.Context(), session, items, query)
	applyItemsResponseOptions(items, query)
	writeJSON(w, http.StatusOK, queryResultDTO{
		Items:            items,
		TotalRecordCount: total,
		StartIndex:       query.startIndex,
	})
}

// maxResumeItems caps how many Continue Watching entries the sections fast path
// returns per request, regardless of the client's requested limit. Resume rows
// are display surfaces, not bulk exports; clamping keeps the capped fetcher's
// scan bounded and predictable under load.
const maxResumeItems = 50

// resumeScanMaxRows bounds how many progress rows loadProgressPage will scan in
// a single request. Without a cap, a client sending EnableTotalRecordCount=true
// (or a Series/Season-only request, which matches no leaf in-progress row) forces
// the in-progress loop to page through the profile's entire history — an
// O(history) scan that reached tens of seconds for heavy watchers.
//
// In the common case the loop exits far earlier (the page fills from the first
// batch or two), so this cap only engages for pathological/empty-match requests;
// its value just bounds that worst case. 300 gives ample headroom to fill a
// ~20-item Continue Watching page even when the great majority of recent rows are
// dismissed/superseded, while keeping the wasted scan on empty-match requests
// small. Progress rows are recency-ordered, so the first resumeScanMaxRows cover
// every realistically-visible entry; beyond the cap the returned total becomes a
// clamped lower bound (the "+" suffix behavior clients already tolerate).
const resumeScanMaxRows = 300

// loadResumeViaSections serves Continue Watching through the native
// continue-watching fetcher. The fetcher applies the same dismissal and
// superseded-episode filtering as FilterResumeProgress, so visible parity with
// loadProgressPage is preserved, but scanning is hard-capped. Next-up injection
// is suppressed (Resume must stay in-progress-only) and the resolved items are
// re-hydrated through the shared progress path so episode DTOs keep their
// SeriesId/IndexNumber/SeasonId targeting — metadata the section list mapping
// (which discards SectionItemMeta) would drop.
func (h *ItemsHandler) loadResumeViaSections(ctx context.Context, session *Session, query itemsQuery, typeSet map[string]bool) ([]baseItemDTO, int, error) {
	pageSize := query.limit
	if pageSize <= 0 {
		pageSize = maxResumeItems
	}
	if pageSize > maxResumeItems {
		pageSize = maxResumeItems
	}

	// FetchOne always scans from offset 0; over-fetch by StartIndex so a deep
	// page can be sliced out of the capped result (Resume is normally offset 0).
	// Clamp the fetch to maxResumeItems so a large client-supplied StartIndex
	// can't inflate the fetcher's scan past the cap; a StartIndex at or beyond
	// the cap can never land on a visible row, so return empty up front.
	if query.startIndex >= maxResumeItems {
		return []baseItemDTO{}, 0, nil
	}
	fetchLimit := pageSize + query.startIndex
	if fetchLimit > maxResumeItems {
		fetchLimit = maxResumeItems
	}

	filter := h.resolveAccessFilter(ctx, session)
	resolved := sections.ResolvedSection{
		ID:             "compat-resume",
		SectionType:    sections.SectionContinueWatching,
		Title:          "Continue Watching",
		ItemLimit:      fetchLimit,
		Config:         sections.ContinueTypeConfig(sections.ContinueTypeWatching),
		SuppressNextUp: true,
	}

	libraryID := libraryIDPtr(query.parentLibraryID)
	result, err := h.sectionsFetcher.FetchOne(ctx, resolved, libraryID, filter.AllowedLibraryIDs, session.StreamAppUserID, session.ProfileID, filter)
	if err != nil {
		return nil, 0, err
	}

	entries := make([]upstreamProgress, 0, len(result.Items))
	for _, mi := range result.Items {
		if mi == nil {
			continue
		}
		meta := result.ItemMeta[mi.ContentID]
		// Defensive: only in-progress resume points belong on the Resume row.
		// SuppressNextUp already prevents next-up injection upstream; this
		// guards against any other source slipping in.
		if meta.ItemSource != "" && meta.ItemSource != "in_progress" {
			continue
		}
		// Honor IncludeItemTypes the same way loadProgressPage does. The
		// watching scope only emits movies/episodes, so this trims to a narrower
		// request (e.g. Movie-only); applying it before the StartIndex slice and
		// the page cap keeps paging correct.
		if len(typeSet) > 0 && !typeSet[strings.ToLower(mi.Type)] {
			continue
		}
		entry := upstreamProgress{MediaItemID: mi.ContentID}
		if meta.PositionSeconds != nil {
			entry.PositionSeconds = *meta.PositionSeconds
		}
		if meta.DurationSeconds != nil {
			entry.DurationSeconds = *meta.DurationSeconds
		}
		if meta.ProgressUpdatedAt != nil {
			entry.UpdatedAt = *meta.ProgressUpdatedAt
		}
		entries = append(entries, entry)
	}

	// Slice out the requested page from the capped, ordered result.
	if query.startIndex > 0 {
		if query.startIndex >= len(entries) {
			entries = nil
		} else {
			entries = entries[query.startIndex:]
		}
	}
	if len(entries) > pageSize {
		entries = entries[:pageSize]
	}

	hydrated, err := h.hydrateProgressItems(ctx, session, entries, query.requestedFields, libraryID)
	if err != nil {
		return nil, 0, err
	}
	dtos := h.finishProgressPage(ctx, session, hydrated, query, libraryID)
	return dtos, len(dtos), nil
}

type progressHydratedItem struct {
	itemType   string
	contentID  string
	isFavorite bool
	entry      upstreamProgress
	target     *compatEpisodeTarget
	dto        baseItemDTO
}

// scopesProgressToParent reports whether ParentId names a series, season or
// item, which Resume serves from that parent's episodes. A library ParentId
// is applied through the libraryID argument instead.
func (q itemsQuery) scopesProgressToParent() bool {
	return q.parentItemID != "" || q.parentSeasonID != ""
}

// loadParentResume serves Resume for a series or season ParentId from the
// progress of that parent's episodes, so the lookup is bounded by the
// series' size rather than by how much else the profile has watched. Other
// item ids, such as a movie, have no episodes and list nothing, as in
// Jellyfin. Moonfin for Roku resumes a series by asking for one resumable item
// under it. Continue Watching's hiding rules still apply.
func (h *ItemsHandler) loadParentResume(ctx context.Context, session *Session, query itemsQuery, typeSet map[string]bool) ([]baseItemDTO, int, error) {
	if (len(typeSet) > 0 && !typeSet["episode"]) || h.episodeRepo == nil {
		return []baseItemDTO{}, 0, nil
	}
	listIDs, parentID := h.episodeRepo.ListIDsBySeriesIDs, query.parentItemID
	if query.parentSeasonID != "" {
		listIDs, parentID = h.episodeRepo.ListIDsBySeasonIDs, query.parentSeasonID
	}
	episodeIDs, err := listIDs(ctx, []string{parentID})
	if err != nil {
		return nil, 0, err
	}
	// Hydration checks access on the series only, and a series can span
	// libraries the viewer may and may not see.
	visible, err := h.visibleEpisodeIDs(ctx, session, episodeIDs[parentID])
	if err != nil {
		return nil, 0, err
	}
	visibleIDs := slices.DeleteFunc(episodeIDs[parentID], func(id string) bool { return !visible[id] })
	entries, err := h.userData.ListResumableProgress(ctx, session, visibleIDs)
	if err != nil {
		return nil, 0, err
	}
	if entries, err = h.userData.FilterResumeProgress(ctx, session, entries); err != nil {
		return nil, 0, err
	}
	hydrated, err := h.hydrateProgressItems(ctx, session, entries, query.requestedFields, nil)
	if err != nil {
		return nil, 0, err
	}
	total := len(hydrated)
	page := hydrated[min(query.startIndex, total):]
	if query.limit > 0 && len(page) > query.limit {
		page = page[:query.limit]
	}
	return h.finishProgressPage(ctx, session, page, query, nil), total, nil
}

// sortedTypeSet returns the (already lowercased) keys of a type set in a stable
// order so the SQL pre-filter binds a deterministic types array.
func sortedTypeSet(typeSet map[string]bool) []string {
	keys := make([]string, 0, len(typeSet))
	for k := range typeSet {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// progressPageCapacity bounds the capacity hint for a progress page. Limit
// comes straight from the request with no upper bound, while the page never
// holds more than the profile's progress rows, so preallocating by Limit would
// let one request ask the runtime for an arbitrarily large slice.
func progressPageCapacity(limit int) int {
	// An explicit bound check rather than min(): CodeQL's allocation-size
	// query recognizes comparisons as guards but not builtin calls.
	if limit < 0 {
		return 0
	}
	if limit > compatBrowseMaxLimit {
		return compatBrowseMaxLimit
	}
	return limit
}

// playedByDateLister is the user-data service's play-date listing; see
// directUserDataService.ListPlayedProgressByDate.
type playedByDateLister interface {
	ListPlayedProgressByDate(ctx context.Context, session *Session, types []string, libraryID *int, ascending bool, limit, offset int) ([]upstreamProgress, error)
}

// fetchProgressRows reads one batch of progress rows for loadProgressPage. A
// completed list sorted by DatePlayed reads in play-date order, in the
// requested direction, so paging stays in that order. Every other list, and a
// store that cannot order by play date, reads newest write first. filtered
// pushes the type and library pre-filter into the store.
func (h *ItemsHandler) fetchProgressRows(ctx context.Context, session *Session, status string, query itemsQuery, types []string, libraryID *int, filtered bool, limit, offset int) ([]upstreamProgress, error) {
	if status == progressStatusCompleted && query.sortByKey == sortKeyDatePlayed {
		if lister, ok := h.userData.(playedByDateLister); ok {
			rows, err := lister.ListPlayedProgressByDate(ctx, session, types, libraryID, query.order == sortOrderAscending, limit, offset)
			if !errors.Is(err, userstore.ErrJellycompatPlayedByDateUnsupported) {
				return rows, err
			}
		}
	}
	if filtered {
		return h.userData.ListProgressFiltered(ctx, session, status, types, libraryID, limit, offset)
	}
	return h.userData.ListProgress(ctx, session, status, limit, offset)
}

func (h *ItemsHandler) loadProgressPage(ctx context.Context, session *Session, status string, query itemsQuery, typeSet map[string]bool, libraryID *int) ([]baseItemDTO, int, error) {
	// Resume views hide dismissed and superseded entries, so the visible list
	// is sparser than the raw store list. The raw-offset fast path below is
	// only safe for the first page; deeper StartIndex values must go through
	// the scan-from-zero branch, which paginates over visible entries.
	resumeFiltered := status == "in_progress"
	if resumeFiltered {
		// Every batch's filter reads the profile's dropped series; read them
		// once for the request.
		ctx = catalog.WithDroppedSeriesMemo(ctx)
	}
	if len(typeSet) == 0 && libraryID == nil && !query.enableTotalRecordCount && (!resumeFiltered || query.startIndex == 0) {
		batchSize := min(max(query.limit*2, 48), 200)
		if batchSize <= 0 {
			batchSize = 48
		}

		result := make([]progressHydratedItem, 0, progressPageCapacity(query.limit))
		offset := query.startIndex
		for {
			progressEntries, err := h.fetchProgressRows(ctx, session, status, query, nil, nil, false, batchSize, offset)
			if err != nil {
				return nil, 0, err
			}
			if len(progressEntries) == 0 {
				break
			}
			rawCount := len(progressEntries)
			if resumeFiltered {
				progressEntries, err = h.userData.FilterResumeProgress(ctx, session, progressEntries)
				if err != nil {
					return nil, 0, err
				}
			}

			items, err := h.hydrateProgressItems(ctx, session, progressEntries, query.requestedFields, libraryID)
			if err != nil {
				return nil, 0, err
			}
			for _, item := range items {
				if len(result) >= query.limit {
					break
				}
				result = append(result, item)
			}
			if len(result) >= query.limit || rawCount < batchSize {
				break
			}
			// Same bound as the general loop below: the resume fast path filters in
			// memory via FilterResumeProgress, so a sparse visible set (heavy
			// watcher with mostly dismissed/superseded recent rows) would otherwise
			// page to the end of history without ever filling the page. This is the
			// default Continue Watching shape and the fallback hit when the sections
			// fetcher is unavailable, so it must be bounded too.
			if resumeFiltered && offset+rawCount >= resumeScanMaxRows {
				break
			}
			offset += rawCount
		}
		return h.finishProgressPage(ctx, session, result, query, libraryID), 0, nil
	}

	batchSize := min(max(query.limit*3, 48), 200)
	if batchSize <= 0 {
		batchSize = 48
	}

	// Push the type/library predicate into SQL for the completed (watched-items)
	// path: the store filters before paging, so the scan reads only matching
	// rows instead of the profile's entire completed history. The in-memory type
	// check below and the library-scoped hydration stay as a correctness
	// backstop (access/parental exclusions still apply). The in_progress path is
	// deliberately left on ListProgress — its FilterResumeProgress hiding makes
	// the visible set sparser than any SQL pre-filter could express.
	useFilteredFetch := status == "completed" && (len(typeSet) > 0 || libraryID != nil)
	var filteredTypes []string
	if useFilteredFetch {
		filteredTypes = sortedTypeSet(typeSet)
	}
	fetchProgress := func(off int) ([]upstreamProgress, error) {
		return h.fetchProgressRows(ctx, session, status, query, filteredTypes, libraryID, useFilteredFetch, batchSize, off)
	}

	items := make([]progressHydratedItem, 0, progressPageCapacity(query.limit))
	matchedCount := 0
	offset := 0
	// Clients paginate the watched list on an exact TotalRecordCount. Once the
	// page is full (at once for Limit=0, which asks only for the total), one
	// count statement supplies it instead of hydrating the rest of the history
	// only to count it; countTotal turns off when the count is unavailable and
	// the walk counts as before. The in-progress list hides rows in memory, so
	// only the walk can count it.
	countTotal := status == progressStatusCompleted && query.enableTotalRecordCount

	for {
		if countTotal && len(items) >= query.limit {
			count, ok, err := h.countVisiblePlayed(ctx, session, filteredTypes, typeSet, libraryID)
			if err != nil {
				return nil, 0, err
			}
			if ok {
				matchedCount = count
				break
			}
			countTotal = false
		}
		progressEntries, err := fetchProgress(offset)
		if err != nil {
			return nil, 0, err
		}
		if len(progressEntries) == 0 {
			break
		}
		rawCount := len(progressEntries)
		if resumeFiltered {
			progressEntries, err = h.userData.FilterResumeProgress(ctx, session, progressEntries)
			if err != nil {
				return nil, 0, err
			}
		}

		hydrated, err := h.hydrateProgressItems(ctx, session, progressEntries, query.requestedFields, libraryID)
		if err != nil {
			return nil, 0, err
		}
		items, matchedCount = collectProgressPage(items, hydrated, typeSet, query, matchedCount)

		offset += rawCount
		if rawCount < batchSize {
			break
		}
		if !query.enableTotalRecordCount && len(items) >= query.limit {
			break
		}
		// Bound the resume scan: never page through more than resumeScanMaxRows of
		// history in one request, even when the visible (post-filter) page stays
		// sparse. The in-progress path filters in memory via FilterResumeProgress,
		// so a heavy watcher whose recent rows are mostly dismissed/superseded
		// could otherwise keep paging to the end of history without ever filling
		// the page. Progress rows are recency-ordered, so the most recent
		// resumeScanMaxRows already cover every realistically-visible Continue
		// Watching entry; beyond the cap we stop and return what we have (and, for
		// EnableTotalRecordCount, a clamped lower-bound total).
		//
		// Gated on resumeFiltered so the completed (watched-items) path is exempt:
		// there the SQL pre-filter already bounds the scan and clients paginate on
		// an exact TotalRecordCount, so capping would underreport the total and
		// drop deep StartIndex pages.
		if resumeFiltered && offset >= resumeScanMaxRows {
			break
		}
	}

	total := 0
	if query.enableTotalRecordCount {
		total = matchedCount
	}
	return h.finishProgressPage(ctx, session, items, query, libraryID), total, nil
}

// collectProgressPage counts the hydrated rows typeSet admits onto
// matchedCount and appends those from query.startIndex on until the page
// holds query.limit.
func collectProgressPage(items, hydrated []progressHydratedItem, typeSet map[string]bool, query itemsQuery, matchedCount int) ([]progressHydratedItem, int) {
	for _, item := range hydrated {
		if len(typeSet) > 0 && !typeSet[item.itemType] {
			continue
		}
		if matchedCount >= query.startIndex && len(items) < query.limit {
			items = append(items, item)
		}
		matchedCount++
	}
	return items, matchedCount
}

// playedCounter is the user-data service's played count; see
// directUserDataService.CountPlayedProgress.
type playedCounter interface {
	CountPlayedProgress(ctx context.Context, session *Session, types []string, libraryID *int, visible userstore.ItemSQLPredicate) (int, bool, error)
}

// countVisiblePlayed counts, in one statement, the completed progress rows
// loadProgressPage's walk would count over the whole history: the rows the
// store lists for types and libraryID whose item hydrateProgressItems keeps
// for typeSet. Item visibility uses the batch loaders' own access conditions
// (applyCompatItemAccess), and follows hydration's lookup order: a media_items
// row the viewer can see decides the row by its type, and only without one
// does a visible episode count, when typeSet admits episodes. ok is false
// when the count is unavailable, without the catalog pool the loaders query or
// with a store that cannot count, and the caller keeps walking.
func (h *ItemsHandler) countVisiblePlayed(ctx context.Context, session *Session, types []string, typeSet map[string]bool, libraryID *int) (int, bool, error) {
	counter, ok := h.userData.(playedCounter)
	if !ok || h.compatPool() == nil {
		return 0, false, nil
	}
	access := h.resolveAccessFilter(ctx, session)
	visible := func(idExpr string, args []any) (string, []any) {
		argIdx := len(args) + 1
		// Access first: a scope that admits nothing binds no values, and the
		// condition must not leave the type list bound without a placeholder.
		itemConditions := []string{"mi.content_id = " + idExpr}
		if !applyCompatItemAccess(access, libraryID, "mi", &itemConditions, &args, &argIdx) {
			return "FALSE", args
		}
		itemMatch := "TRUE"
		if len(typeSet) > 0 {
			args = append(args, sortedTypeSet(typeSet))
			itemMatch = fmt.Sprintf("lower(mi.type) = ANY($%d)", argIdx)
			argIdx++
		}
		episode := "FALSE"
		if len(typeSet) == 0 || typeSet["episode"] {
			episodeConditions := []string{"e.content_id = " + idExpr}
			// The same access and library were accepted for the item above,
			// so this cannot report an empty scope.
			applyCompatItemAccess(access, libraryID, "si", &episodeConditions, &args, &argIdx)
			episode = "EXISTS (SELECT 1 FROM episodes e JOIN media_items si ON e.series_id = si.content_id WHERE " +
				strings.Join(episodeConditions, " AND ") + ")"
		}
		// media_items.content_id is the primary key, so the subquery yields
		// one row or none; none (NULL) falls through to the episode check.
		return fmt.Sprintf("COALESCE((SELECT %s FROM media_items mi WHERE %s), %s)",
			itemMatch, strings.Join(itemConditions, " AND "), episode), args
	}
	return counter.CountPlayedProgress(ctx, session, types, libraryID, visible)
}

// finishProgressPage upgrades the returned page to detail-mapped DTOs when
// the client asked for detail-level Fields, then unwraps to the DTO slice.
func (h *ItemsHandler) finishProgressPage(ctx context.Context, session *Session, page []progressHydratedItem, query itemsQuery, libraryID *int) []baseItemDTO {
	h.upgradeProgressPageToDetail(ctx, session, page, query, libraryID)
	dtos := make([]baseItemDTO, 0, len(page))
	for _, item := range page {
		dtos = append(dtos, item.dto)
	}
	return dtos
}

// upgradeProgressPageToDetail re-maps the returned page of progress rows
// through the detail path when the client requested detail-level Fields
// (e.g. MediaSources). The scan loop in loadProgressPage stays on list-level
// data so type filtering over long in-progress lists never fans out — the
// per-ENTRY fanout was the 38s timeout in error-report-2026-05-08.md §6 —
// but the returned page is bounded by the request limit, so this costs the
// same as HandleLatest's existing per-item detail path. The listing's
// MediaSources ARE load-bearing for some clients: Infuse and SenPlayer build
// their Continue Watching rows from them and discard entries served only the
// list-level stub.
func (h *ItemsHandler) upgradeProgressPageToDetail(ctx context.Context, session *Session, page []progressHydratedItem, query itemsQuery, libraryID *int) {
	if !query.needsDetailFields {
		return
	}
	limit := len(page)
	upgradeIDs := make([]string, 0, limit)
	for i := 0; i < limit; i++ {
		upgradeIDs = append(upgradeIDs, page[i].contentID)
	}
	detailsByID := h.batchListItemDetails(ctx, session, upgradeIDs, libraryID, query.requestedFields)
	for i := 0; i < limit; i++ {
		detail, ok := detailsByID[page[i].contentID]
		if !ok || detail == nil {
			continue
		}
		h.rememberDetailImages(*detail)
		dto := h.mapper.itemFromDetailWithFields(*detail, page[i].isFavorite, &page[i].entry, query.requestedFields)
		if page[i].target != nil {
			h.applyCompatEpisodeTarget(&dto, *page[i].target)
		}
		page[i].dto = dto
	}
}

func (h *ItemsHandler) hydrateProgressItems(ctx context.Context, session *Session, entries []upstreamProgress, fields map[string]bool, libraryID *int) ([]progressHydratedItem, error) {
	result := make([]progressHydratedItem, 0, len(entries))
	contentIDs := contentIDsFromProgressEntries(entries)
	if len(contentIDs) == 0 {
		return result, nil
	}

	favorites, err := resolveFavoritesForContentIDs(ctx, session, h.userData, contentIDs)
	if err != nil {
		return nil, err
	}
	itemsByID, err := h.fetchCompatItemsByContentIDs(ctx, session, contentIDs, libraryID)
	if err != nil {
		return nil, err
	}
	episodesByID, err := h.fetchCompatEpisodeTargetsByContentIDsWithDurations(ctx, session, contentIDs, libraryID)
	if err != nil {
		return nil, err
	}

	// Resume / progress views deliberately serve list-level data even when the
	// client requests Fields=People|Chapters|MediaStreams|MediaSources. The
	// per-entry GetItemDetail fanout this loop used to do scaled to ~5N DB
	// roundtrips for users with large in-progress lists and was the cause of
	// the 38s timeout in error-report-2026-05-08.md §6. Standard Jellyfin
	// clients (Streamyfin, Infuse, Wholphin, Jellyfin-web) refetch
	// MediaSources via /Items/{id}/PlaybackInfo on play, so the detail data
	// served here was never load-bearing for the Resume row UX.
	for _, entry := range entries {
		if item, ok := itemsByID[entry.MediaItemID]; ok {
			dto := h.mapper.itemFromList(item, favorites[entry.MediaItemID], &entry, fields)
			result = append(result, progressHydratedItem{
				itemType:   strings.ToLower(item.Type),
				contentID:  entry.MediaItemID,
				isFavorite: favorites[entry.MediaItemID],
				entry:      entry,
				dto:        dto,
			})
			continue
		}
		if target, ok := episodesByID[entry.MediaItemID]; ok {
			dto := h.mapper.itemFromList(target.Item, favorites[entry.MediaItemID], &entry, fields)
			h.applyCompatEpisodeTarget(&dto, target)
			result = append(result, progressHydratedItem{
				itemType:   "episode",
				contentID:  entry.MediaItemID,
				isFavorite: favorites[entry.MediaItemID],
				entry:      entry,
				target:     &target,
				dto:        dto,
			})
		}
	}

	return result, nil
}

// parseItemsQuery parses r with the CriticRating sort and MinCriticRating
// filter applied only while the administrator shows the Rotten Tomatoes
// critic score, the rule items carry CriticRating under.
func (h *ItemsHandler) parseItemsQuery(r *http.Request) itemsQuery {
	query := parseItemsQuery(r, h.codec)
	query.applyShownCriticRating(r, func() bool {
		return h.mapper != nil && h.mapper.ratings.shows(models.RatingSourceRTCritic)
	})
	return query
}

func (h *ItemsHandler) resolveAccessFilter(ctx context.Context, session *Session) catalog.AccessFilter {
	if h.accessFilter != nil {
		return withCompatAccessExclusions(h.accessFilter(ctx, session.StreamAppUserID, session.ProfileID))
	}
	return withCompatAccessExclusions(catalog.AccessFilter{})
}

func (h *ItemsHandler) rememberCompatEpisodeImages(dto baseItemDTO, stillURL string, series seriesImageSet) {
	if h.images == nil {
		return
	}
	h.images.RememberSized(dto.ID, "Primary", stillURL, compatCardImageSize)
	h.images.RememberSized(dto.ID, "Backdrop", series.BackdropURL, compatCardImageSize)
	if dto.SeriesID != "" {
		h.images.RememberSized(dto.SeriesID, "Primary", series.PosterURL, compatCardImageSize)
		h.images.RememberSized(dto.SeriesID, "Backdrop", series.BackdropURL, compatCardImageSize)
		h.images.RememberSized(dto.SeriesID, "Logo", series.LogoURL, compatCardImageSize)
	}
}

func (h *ItemsHandler) applyCompatEpisodeTarget(dto *baseItemDTO, target compatEpisodeTarget) {
	if target.SeasonID != "" && h.codec != nil {
		encodedSeasonID := h.codec.EncodeStringID(EncodedIDSeason, target.SeasonID)
		if dto.SeasonID == "" {
			dto.SeasonID = encodedSeasonID
		}
		if dto.ParentID == "" {
			dto.ParentID = encodedSeasonID
		}
	}
	if dto.SeasonName == "" && target.SeasonName != "" {
		dto.SeasonName = target.SeasonName
	}
	h.mapper.applySeriesImages(dto, target.SeriesImages)
	h.mapper.applySeasonPrimaryImage(dto, target.SeasonImages)
	h.rememberCompatEpisodeImages(*dto, firstNonEmpty(target.Item.StillURL, target.Item.PosterURL), target.SeriesImages)
	if h.images != nil && target.SeasonImages.PosterURL != "" && dto.ParentPrimaryImageItemID != "" {
		h.images.RememberSized(dto.ParentPrimaryImageItemID, "Primary", target.SeasonImages.PosterURL, compatCardImageSize)
	}
}

func (h *ItemsHandler) listSeriesEpisodes(ctx context.Context, session *Session, seriesID string, seasons []upstreamSeason, requestedSeasonID string) ([]*models.Episode, error) {
	if h.episodeRepo != nil {
		if requestedSeasonID != "" {
			for _, season := range seasons {
				if season.ContentID == requestedSeasonID {
					return h.episodeRepo.ListBySeason(ctx, seriesID, season.SeasonNumber)
				}
			}
			return []*models.Episode{}, nil
		}
		return h.episodeRepo.ListBySeries(ctx, seriesID)
	}

	episodes := make([]*models.Episode, 0)
	for _, season := range seasons {
		if requestedSeasonID != "" && season.ContentID != requestedSeasonID {
			continue
		}
		upstreamEpisodes, err := h.content.ListEpisodes(ctx, session, seriesID, season.SeasonNumber, nil)
		if err != nil {
			return nil, err
		}
		for _, episode := range upstreamEpisodes {
			episodes = append(episodes, &models.Episode{
				ContentID:     episode.ContentID,
				SeriesID:      seriesID,
				SeasonID:      firstNonEmpty(episode.SeasonID, season.ContentID),
				SeasonNumber:  episode.SeasonNumber,
				EpisodeNumber: episode.EpisodeNumber,
				Title:         episode.Title,
				Overview:      episode.Overview,
				Runtime:       episode.Runtime,
				StillPath:     episode.StillURL,
			})
		}
	}
	return episodes, nil
}

func compactEpisodeModels(episodes []*models.Episode) []*models.Episode {
	write := 0
	for _, episode := range episodes {
		if episode == nil {
			continue
		}
		episodes[write] = episode
		write++
	}
	return episodes[:write]
}

func trimEpisodesFromStartItem(episodes []*models.Episode, rawStartItemID string, codec *ResourceIDCodec) []*models.Episode {
	rawStartItemID = strings.TrimSpace(rawStartItemID)
	if rawStartItemID == "" {
		return episodes
	}
	if codec == nil {
		return []*models.Episode{}
	}
	startContentID, err := decodeItemID(codec, rawStartItemID)
	if err != nil || startContentID == "" {
		return []*models.Episode{}
	}
	for i, episode := range episodes {
		if episode != nil && episode.ContentID == startContentID {
			return episodes[i:]
		}
	}
	return []*models.Episode{}
}

func intPtr(value int) *int {
	return &value
}

func contentIDsFromListItems(items []upstreamListItem) []string {
	contentIDs := make([]string, 0, len(items))
	for _, item := range items {
		contentIDs = append(contentIDs, item.ContentID)
	}
	return normalizeContentIDs(contentIDs)
}

func episodeContentIDsFromListItems(items []upstreamListItem) []string {
	contentIDs := make([]string, 0, len(items))
	for _, item := range items {
		if strings.EqualFold(item.Type, "episode") {
			contentIDs = append(contentIDs, item.ContentID)
		}
	}
	return normalizeContentIDs(contentIDs)
}

func seasonContentIDs(seasons []upstreamSeason) []string {
	contentIDs := make([]string, 0, len(seasons))
	for _, season := range seasons {
		contentIDs = append(contentIDs, season.ContentID)
	}
	return normalizeContentIDs(contentIDs)
}

func contentIDsFromEpisodes(episodes []*models.Episode) []string {
	contentIDs := make([]string, 0, len(episodes))
	for _, episode := range episodes {
		if episode != nil {
			contentIDs = append(contentIDs, episode.ContentID)
		}
	}
	return normalizeContentIDs(contentIDs)
}

func contentIDsFromNextUpResults(results []catalog.NextUpResult) []string {
	contentIDs := make([]string, 0, len(results))
	for _, result := range results {
		contentIDs = append(contentIDs, result.ContentID)
	}
	return normalizeContentIDs(contentIDs)
}

func contentIDsFromProgressEntries(entries []upstreamProgress) []string {
	contentIDs := make([]string, 0, len(entries))
	for _, entry := range entries {
		contentIDs = append(contentIDs, entry.MediaItemID)
	}
	return normalizeContentIDs(contentIDs)
}

func libraryIDPtr(libraryID int) *int {
	if libraryID <= 0 {
		return nil
	}
	return &libraryID
}

func urlValuesFromItemsQuery(query itemsQuery) url.Values {
	return buildBrowseParams(query)
}

func progressMap(entries []upstreamProgress) map[string]*upstreamProgress {
	result := make(map[string]*upstreamProgress, len(entries))
	for i := range entries {
		entry := entries[i]
		result[entry.MediaItemID] = &entry
	}
	return result
}

func decodeContentID(codec *ResourceIDCodec, raw string) (string, error) {
	if id, err := decodeItemID(codec, raw); err == nil {
		return id, nil
	}
	return codec.DecodeStringID(EncodedIDSeason, raw)
}

func decodeItemID(codec *ResourceIDCodec, raw string) (string, error) {
	return codec.DecodeStringID(EncodedIDItem, raw)
}

// decodeItemOrMediaSourceID decodes an id a client sent where an item id
// belongs. Real Jellyfin gives a media source the same id as its item, so
// clients such as Moonfin send MediaSources[i].Id there. A media-source id
// resolves to the item that owns its file, and fileID names that file so the
// caller can select its version; fileID is 0 for an item id. An id that names
// no item or media source returns errMediaSourceOwnerNotFound.
func decodeItemOrMediaSourceID(ctx context.Context, codec *ResourceIDCodec, raw string) (contentID string, fileID int64, err error) {
	if contentID, err := decodeItemID(codec, raw); err == nil {
		return contentID, 0, nil
	}
	fileID, err = codec.DecodeIntID(EncodedIDMediaSource, raw)
	if err != nil {
		return "", 0, errMediaSourceOwnerNotFound
	}
	contentID, err = codec.ResolveMediaSourceOwner(ctx, fileID)
	if err != nil {
		return "", 0, err
	}
	return contentID, fileID, nil
}

// decodeContentOrMediaSourceID is decodeContentID that also accepts a
// media-source id, as decodeItemOrMediaSourceID describes.
func decodeContentOrMediaSourceID(ctx context.Context, codec *ResourceIDCodec, raw string) (contentID string, fileID int64, err error) {
	if seasonID, err := codec.DecodeStringID(EncodedIDSeason, raw); err == nil {
		return seasonID, 0, nil
	}
	return decodeItemOrMediaSourceID(ctx, codec, raw)
}

// writeItemIDError answers an item-position id that failed to decode: 404 when
// it names nothing, 500 when the media-source lookup itself failed.
func writeItemIDError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errMediaSourceOwnerNotFound) {
		writeError(w, http.StatusNotFound, "NotFound", "Item not found")
		return
	}
	slog.ErrorContext(r.Context(), "jellycompat: resolving media source owner failed", "component", "jellycompat", "error", err)
	writeError(w, http.StatusInternalServerError, "ServerError", "Failed to resolve media source")
}

func validatePseudoUser(w http.ResponseWriter, userID string, session *Session) bool {
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return false
	}
	if userID == "" || isPseudoUser(userID, session.PseudoUserID) {
		return true
	}
	writeError(w, http.StatusNotFound, "NotFound", "User not found")
	return false
}

func sliceBaseItems(items []baseItemDTO, startIndex, limit int) []baseItemDTO {
	return slicePage(items, startIndex, limit)
}

func (h *ItemsHandler) rememberLibraryImages(library upstreamUserLibrary, routeID string) {
	if h.images == nil || library.PosterURL == "" {
		return
	}
	h.images.RememberSized(routeID, "Primary", library.PosterURL, compatCardImageSize)
}

func (h *ItemsHandler) rememberListImages(items []upstreamListItem) {
	if h.images == nil {
		return
	}
	for _, item := range items {
		routeID := h.codec.EncodeStringID(EncodedIDItem, item.ContentID)
		h.images.RememberSized(routeID, "Primary", firstNonEmpty(item.StillURL, item.PosterURL), compatCardImageSize)
		h.images.RememberSized(routeID, "Backdrop", item.BackdropURL, compatCardImageSize)
		h.images.RememberSized(routeID, "Logo", item.LogoURL, compatCardImageSize)
	}
}

func (h *ItemsHandler) rememberDetailImages(detail upstreamItemDetail) {
	if h.images == nil {
		return
	}
	// Detail payloads carry featured-sized artwork: catalog/detail.go presigns
	// at size="" which maps to w500 for poster/logo and w1920 for backdrop in
	// cachedImageVariantKey. Both match the "medium" compat bucket — seeding at
	// compatCardImageSize would mislabel the route bucket and pollute card-size
	// entries learned from list paths; seeding at "original" would shadow the
	// genuine original asset.
	const detailImageSize = "medium"
	routeIDs := []string{h.codec.EncodeStringID(EncodedIDItem, detail.ContentID)}
	if strings.EqualFold(detail.Type, "season") {
		routeIDs = append(routeIDs, h.codec.EncodeStringID(EncodedIDSeason, detail.ContentID))
	}
	primaryURL := firstNonEmpty(detail.PosterURL, detail.BackdropURL)
	for _, routeID := range routeIDs {
		if primaryURL != "" {
			h.images.RememberSized(routeID, "Primary", primaryURL, detailImageSize)
		}
		if detail.BackdropURL != "" {
			h.images.RememberSized(routeID, "Backdrop", detail.BackdropURL, detailImageSize)
		}
		if detail.LogoURL != "" {
			h.images.RememberSized(routeID, "Logo", detail.LogoURL, detailImageSize)
		}
	}
}

func (h *ItemsHandler) rememberSeasonImages(seasons []upstreamSeason, seriesID string) {
	if h.images == nil {
		return
	}
	for _, season := range seasons {
		h.images.RememberSized(h.codec.EncodeStringID(EncodedIDSeason, season.ContentID), "Primary", season.PosterURL, compatCardImageSize)
		h.images.RememberSized(h.codec.EncodeStringID(EncodedIDItem, season.ContentID), "Primary", season.PosterURL, compatCardImageSize)
		if seriesID != "" {
			h.images.RememberSized(h.codec.EncodeStringID(EncodedIDItem, seriesID), "Primary", season.PosterURL, compatCardImageSize)
		}
	}
}

func (h *ItemsHandler) rememberEpisodeImages(episodes []upstreamEpisode) {
	if h.images == nil {
		return
	}
	for _, episode := range episodes {
		h.images.RememberSized(h.codec.EncodeStringID(EncodedIDItem, episode.ContentID), "Primary", episode.StillURL, compatCardImageSize)
	}
}

// enrichEpisodeSeriesImages looks up the parent series poster/backdrop and
// applies them to an episode DTO. The cache avoids repeated lookups when
// multiple episodes belong to the same series.
func (h *ItemsHandler) enrichEpisodeSeriesImages(ctx context.Context, session *Session, dto *baseItemDTO, seriesContentID string, cache map[string]seriesImageSet) {
	if seriesContentID == "" || dto.SeriesID == "" {
		return
	}
	imgs, ok := cache[seriesContentID]
	if !ok {
		detail, err := h.content.GetItemDetail(ctx, session, seriesContentID, nil)
		if err == nil {
			imgs = seriesImageSet{
				ContentID:         detail.ContentID,
				PosterURL:         detail.PosterURL,
				PosterPath:        detail.PosterPath,
				PosterThumbhash:   detail.PosterThumbhash,
				BackdropURL:       detail.BackdropURL,
				BackdropPath:      detail.BackdropPath,
				BackdropThumbhash: detail.BackdropThumbhash,
				LogoURL:           detail.LogoURL,
				LogoPath:          detail.LogoPath,
				UpdatedAt:         detail.UpdatedAt,
			}
			h.rememberDetailImages(*detail)
		}
		cache[seriesContentID] = imgs
	}
	h.mapper.applySeriesImages(dto, imgs)
}

func max(value, fallback int) int {
	if value > 0 {
		return value
	}
	return fallback
}

func writeCompatUpstreamError(w http.ResponseWriter, err error) {
	if errors.Is(err, errConfiguredUserStoreUnavailable) {
		writeError(w, http.StatusServiceUnavailable, "Unavailable", "Configured user store unavailable")
		return
	}
	if errors.Is(err, errUpstreamReplaced) {
		writeError(w, http.StatusConflict, "Conflict", "Playback session changed concurrently; retry the request")
		return
	}
	if errors.Is(err, playback.ErrTooManyStreams) {
		writeError(w, http.StatusTooManyRequests, "TooManyStreams", "Too many concurrent streams")
		return
	}
	if errors.Is(err, playback.ErrTooManyTranscodes) {
		writeError(w, http.StatusTooManyRequests, "TooManyTranscodes", "Too many concurrent transcodes")
		return
	}
	if errors.Is(err, playback.ErrTranscodingDisabled) {
		writeError(w, http.StatusForbidden, "TranscodingDisabled", "Transcoding is disabled for your user")
		return
	}
	if errors.Is(err, playback.ErrAudioTranscodingDisabled) {
		writeError(w, http.StatusForbidden, "AudioTranscodingDisabled", "Audio transcoding is disabled for your user")
		return
	}
	if errors.Is(err, playback.ErrPlaybackNotAllowed) {
		writeError(w, http.StatusForbidden, "PlaybackNotAllowed", "Playback denied by server policy")
		return
	}

	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		switch httpErr.StatusCode {
		case http.StatusNotFound:
			writeError(w, http.StatusNotFound, "NotFound", "Resource not found")
		case http.StatusUnauthorized:
			writeError(w, http.StatusUnauthorized, "Unauthorized", "Authentication failed")
		default:
			writeError(w, http.StatusBadGateway, "UpstreamError", httpErr.Error())
		}
		return
	}
	writeError(w, http.StatusInternalServerError, "ServerError", "Unexpected compat error")
}

// inferLibraryItemType looks up the collection type for a library and returns
// the matching browse item type. Jellyfin's /Items/Latest uses this to return
// Movie items for movies libraries and Series items for tvshows libraries.
func (h *ItemsHandler) inferLibraryItemType(ctx context.Context, session *Session, libraryID int) string {
	libraries, err := h.content.ListUserLibraries(ctx, session)
	if err != nil {
		return ""
	}
	for _, lib := range libraries {
		if lib.ID == libraryID {
			switch lib.Type {
			case "movies":
				return "movie"
			case "series":
				return "series"
			default:
				return ""
			}
		}
	}
	return ""
}

func isHTTPStatus(err error, status int) bool {
	var httpErr *HTTPError
	return errors.As(err, &httpErr) && httpErr.StatusCode == status
}

// applyImageTypeLimit clears image tags from DTOs when ImageTypeLimit=0.
func applyImageTypeLimit(items []baseItemDTO, limit *int) {
	if limit == nil || *limit > 0 {
		return
	}
	for i := range items {
		items[i].ImageTags = map[string]string{}
		items[i].BackdropImageTags = nil
		items[i].PrimaryImageAspectRatio = nil
	}
}

// applyItemsResponseOptions applies presentation controls after detail hydration.
func applyItemsResponseOptions(items []baseItemDTO, query itemsQuery) {
	applyImageTypeLimit(items, query.imageTypeLimit)
	for i := range items {
		dto := &items[i]
		if query.disableUserData {
			dto.UserData = nil
		}
		imagesOff := query.disableImages || (query.imageTypeLimit != nil && *query.imageTypeLimit <= 0)
		allowed := func(kind string) bool {
			return !imagesOff && (query.enableImageTypes == nil || query.enableImageTypes[kind])
		}
		for kind := range dto.ImageTags {
			if !allowed(strings.ToLower(kind)) {
				delete(dto.ImageTags, kind)
			}
		}
		if !allowed("primary") {
			dto.PrimaryImageItemID = ""
			dto.PrimaryImageAspectRatio = nil
			dto.SeriesPrimaryImageTag = ""
			dto.ParentPrimaryImageItemID = ""
			dto.ParentPrimaryImageTag = ""
		}
		if !allowed("backdrop") {
			dto.BackdropImageTags = nil
			dto.ParentBackdropImageTags = nil
			dto.ParentBackdropItemID = ""
		}
		if !allowed("thumb") {
			dto.ParentThumbImageTag = ""
			dto.ParentThumbItemID = ""
		}
		if !allowed("logo") {
			dto.ParentLogoImageTag = ""
			dto.ParentLogoItemID = ""
		}
		if imagesOff {
			dto.ImageBlurHashes = nil
		}
		if query.imageTypeLimit != nil && *query.imageTypeLimit > 0 {
			dto.BackdropImageTags = dto.BackdropImageTags[:min(len(dto.BackdropImageTags), *query.imageTypeLimit)]
			dto.ParentBackdropImageTags = dto.ParentBackdropImageTags[:min(len(dto.ParentBackdropImageTags), *query.imageTypeLimit)]
		}
	}
}

// HandleAncestors returns nearest parents first, applying ordinary detail access
// checks to each ancestor and choosing a visible owning library.
func (h *ItemsHandler) HandleAncestors(w http.ResponseWriter, r *http.Request) {
	if h.content == nil || h.codec == nil {
		writeError(w, 503, "Unavailable", "Catalog unavailable")
		return
	}
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, 401, "Unauthorized", "Missing authentication token")
		return
	}
	raw := chi.URLParam(r, "id")
	contentID, err := decodeItemID(h.codec, raw)
	if err != nil {
		if seasonID, seasonErr := h.codec.DecodeStringID(EncodedIDSeason, raw); seasonErr == nil {
			contentID = seasonID
		} else {
			writeError(w, 404, "NotFound", "Item not found")
			return
		}
	}
	detail, err := h.content.GetItemDetail(r.Context(), session, contentID, nil)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	items := []baseItemDTO{}
	libraryItemID := contentID
	if detail.SeriesID != "" {
		libraryItemID = detail.SeriesID
		if detail.Type == "episode" && detail.SeasonNumber != nil {
			season, err := h.content.GetSeason(r.Context(), session, detail.SeriesID, *detail.SeasonNumber, nil)
			if err != nil {
				writeCompatUpstreamError(w, err)
				return
			}
			if season != nil {
				items = append(items, h.mapper.seasonFromUpstream(*season, detail.SeriesID, false))
			}
		}
		series, err := h.content.GetItemDetail(r.Context(), session, detail.SeriesID, nil)
		if err != nil {
			writeCompatUpstreamError(w, err)
			return
		}
		items = append(items, h.mapper.itemFromDetail(*series, false, nil))
	}
	libraries, err := h.content.ListUserLibraries(r.Context(), session)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	for _, library := range libraries {
		if h.itemRepo == nil {
			break
		}
		membership, err := h.itemRepo.GetItemsInLibrary(r.Context(), []string{libraryItemID}, library.ID)
		if err != nil {
			writeCompatUpstreamError(w, err)
			return
		}
		if membership[libraryItemID] {
			items = append(items, h.mapper.viewFromLibrary(library))
			break
		}
	}
	applyItemsResponseOptions(items, h.parseItemsQuery(r))
	writeJSON(w, 200, items)
}

// HandleThemeMedia serves Jellyfin's outer theme collection envelope.
func (h *ItemsHandler) HandleThemeMedia(w http.ResponseWriter, r *http.Request) {
	result, ok := h.themeSongsResult(w, r)
	if !ok {
		return
	}
	empty := themeMediaResultDTO{Items: []baseItemDTO{}, OwnerID: chi.URLParam(r, "id")}
	writeJSON(w, 200, map[string]themeMediaResultDTO{"ThemeSongsResult": result, "ThemeVideosResult": empty, "SoundtrackSongsResult": empty})
}
func (h *ItemsHandler) validateThemeOwner(w http.ResponseWriter, r *http.Request) (string, bool) {
	if h.content == nil || h.codec == nil {
		writeError(w, 503, "Unavailable", "Catalog unavailable")
		return "", false
	}
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, 401, "Unauthorized", "Missing authentication token")
		return "", false
	}
	id, err := decodeContentID(h.codec, chi.URLParam(r, "id"))
	if err != nil {
		writeError(w, 404, "NotFound", "Item not found")
		return "", false
	}
	if _, err = h.content.GetItemDetail(r.Context(), session, id, nil); err != nil {
		writeCompatUpstreamError(w, err)
		return "", false
	}
	return id, true
}

// Mixed Ids requests retain the catalog's composed predicates for ordinary
// media. Read only the selected-ID set before merging collection rows and paging.
// The media_items browse holds no episodes, so named episodes are matched
// through the episode browse whenever the query lists them, as
// handleBrowseItems does (#5342).
func (h *ItemsHandler) filteredSpecificMediaIDs(ctx context.Context, session *Session, query itemsQuery) ([]string, error) {
	if len(query.specificIDs) == 0 || query.hasItemTypeFilter && len(query.itemTypes) == 0 {
		return nil, nil
	}
	if !query.hasIntersectingFilters() && !query.hasItemTypeFilter && !query.isFavorite && query.isPlayed == nil && !query.isResumable && query.searchTerm == "" {
		return query.specificIDs, nil
	}
	selected := query.specificIDs
	query.limit = min(len(selected), 1000)
	query.startIndex = 0
	query.enableTotalRecordCount = false
	// Membership needs the matching rows even when the response only counts
	// them (Limit=0).
	query.countOnly = false
	// This query determines membership. Stable catalog ordering prevents repeat
	// or omitted IDs across pages even when the response asks for random order.
	query.sort, query.order = catalog.BrowseSortTitle, "asc"
	allowed := make(map[string]bool, len(selected))
	// Episodes alone take only the episode browse; Episode beside other types
	// takes both halves; anything else only the media_items browse.
	browseQuery, episodeRepo, browseOthers := query, episodeBrowser(nil), true
	if repo, ok := h.episodeOnlyBrowser(query); ok {
		episodeRepo, browseOthers = repo, false
	} else if repo, ok := h.mixedEpisodeBrowser(query); ok {
		browseQuery, episodeRepo = withoutEpisodeType(query), repo
	}
	if browseOthers {
		if err := h.addBrowsedIDs(ctx, session, browseQuery, len(selected), allowed); err != nil {
			return nil, err
		}
	}
	if episodeRepo != nil {
		if err := h.addMatchedEpisodeIDs(ctx, session, query, episodeRepo, len(selected), allowed); err != nil {
			return nil, err
		}
	}
	result := make([]string, 0, len(allowed))
	for _, id := range selected {
		if allowed[id] {
			result = append(result, id)
		}
	}
	return result, nil
}

// addBrowsedIDs marks in allowed every item the media_items browse for query
// returns, paging through up to selected rows.
func (h *ItemsHandler) addBrowsedIDs(ctx context.Context, session *Session, query itemsQuery, selected int, allowed map[string]bool) error {
	for query.startIndex < selected {
		result, err := h.content.BrowseItems(ctx, session, buildBrowseParams(query))
		if err != nil {
			return err
		}
		if result == nil {
			return errors.New("selected item browse returned no response")
		}
		for _, item := range result.Items {
			allowed[item.ContentID] = true
		}
		if !result.HasMore || len(result.Items) == 0 {
			return nil
		}
		query.startIndex += len(result.Items)
	}
	return nil
}

// addMatchedEpisodeIDs marks in allowed every episode the episode browse for
// query matches, paging through up to selected rows. The Ids allowlist bounds
// the matches, so a short page is the last one.
func (h *ItemsHandler) addMatchedEpisodeIDs(ctx context.Context, session *Session, query itemsQuery, repo episodeBrowser, selected int, allowed map[string]bool) error {
	for offset := 0; offset < selected; {
		limit := min(selected-offset, catalog.MaxEpisodePageSize)
		episodes, _, ok, err := h.matchingEpisodes(ctx, session, query, repo, offset, limit)
		if err != nil || !ok {
			return err
		}
		for _, ep := range episodes {
			allowed[ep.ContentID] = true
		}
		if len(episodes) < limit {
			return nil
		}
		offset += len(episodes)
	}
	return nil
}

const (
	itemTypeBoxSet           = "BoxSet"
	itemTypeCollectionFolder = "CollectionFolder"
)

// Collections expose no per-viewer played, favorite, resume, genre, year, or
// person metadata. Match their actual DTO facts instead of bypassing the query.
func matchesSpecificCollection(item baseItemDTO, query itemsQuery) bool {
	if query.hasItemTypeFilter && (item.Type == itemTypeBoxSet && !query.wantsBoxSets || item.Type == itemTypeCollectionFolder && !query.wantsViews) {
		return false
	}
	if query.mediaTypesExplicit && !query.mediaTypesSet[strings.ToLower(item.MediaType)] {
		return false
	}
	if query.isFavorite || query.isResumable || query.isPlayed != nil && *query.isPlayed || len(query.genres) > 0 || query.genreName != "" || len(query.years) > 0 || query.personID > 0 {
		return false
	}
	if query.requireBackdrop && len(item.BackdropImageTags) == 0 {
		return false
	}
	title := strings.ToLower(item.Name)
	return (query.searchTerm == "" || strings.Contains(title, strings.ToLower(query.searchTerm))) && (query.namePrefix == "" || strings.HasPrefix(title, strings.ToLower(query.namePrefix)))
}

package handlers

import (
	"context"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// CatalogResourceHandler serves canonical catalog resource read routes.
type CatalogResourceHandler struct {
	DefaultEpisodeProvider func([]catalog.EpisodeProvider) (string, error)
	items                  *ItemsHandler
	watchlistPromoter      WatchlistItemPromoter
}

// WatchlistItemPromoter moves the profile's watchlist entry for a title the
// library did not have onto the library watchlist once the item carries the
// title's IDs. *watchlist.Titles implements it; a failure is its to log.
// QueuePromotable queues, on a batch sent to the catalog database, whether
// the profile has any entry PromoteWatchlistItem could move.
type WatchlistItemPromoter interface {
	PromoteWatchlistItem(ctx context.Context, access catalog.AccessFilter, contentID string)
	PromoteWatchlistItems(ctx context.Context, access catalog.AccessFilter, contentIDs []string)
	QueuePromotable(b *pgx.Batch, access catalog.AccessFilter, promotable *bool)
}

// SetWatchlistPromoter makes item detail promote the viewer's matching
// watchlist entry before it reports user_state.in_watchlist.
func (h *CatalogResourceHandler) SetWatchlistPromoter(p WatchlistItemPromoter) {
	h.watchlistPromoter = p
}

// promotesWatchlist reports whether item detail promotes the viewer's
// watchlist title entry for detail before reading in_watchlist: only for a
// movie or series, and never on a read that opts out
// (ItemViewer.SkipWatchlistPromotion).
func (h *CatalogResourceHandler) promotesWatchlist(v ItemViewer, detail *catalog.ItemDetail) bool {
	return h.watchlistPromoter != nil && !v.SkipWatchlistPromotion &&
		(detail.Type == itemTypeMovie || detail.Type == itemTypeSeries)
}

// NewCatalogResourceHandler creates a new canonical catalog resource handler.
func NewCatalogResourceHandler(items *ItemsHandler) *CatalogResourceHandler {
	return &CatalogResourceHandler{items: items}
}

func (h *CatalogResourceHandler) syntheticSeasonDetail(ctx context.Context, v ItemViewer, seasonID string) (*catalog.ItemDetail, error) {
	seriesID, seasonNum, ok := parseSyntheticSeasonID(seasonID)
	if !ok {
		return nil, catalog.ErrItemNotFound
	}
	if h.items.detailSvc == nil || h.items.episodeRepo == nil {
		return nil, catalog.ErrItemNotFound
	}

	filter := v.Access

	seriesDetail, err := h.items.detailSvc.GetItemDetail(ctx, seriesID, filter)
	if err != nil {
		return nil, err
	}

	episodes, err := h.items.episodeRepo.ListBySeason(ctx, seriesID, seasonNum)
	if err != nil {
		return nil, fmt.Errorf("listing season episodes: %w", err)
	}
	if len(episodes) == 0 {
		return nil, catalog.ErrItemNotFound
	}

	episodes, err = h.items.episodeRepo.WithinQualityCeiling(ctx, episodes, filter)
	if err != nil {
		return nil, err
	}

	userData := h.items.getAggregateUserData(ctx, v, episodes)
	if len(episodes) == 0 {
		// Every episode is above the ceiling: nothing is watched, which is
		// not the same as progress that could not be read (nil).
		userData = &catalog.SeasonUserData{}
	}

	season := &models.Season{
		ContentID:    seasonID,
		SeriesID:     seriesID,
		SeasonNumber: seasonNum,
	}
	if seasonNum == 0 {
		season.Title = "Specials"
	} else {
		season.Title = "Season " + strconv.Itoa(seasonNum)
	}
	seasonResp := h.items.toSeasonResponseFromEpisodes(
		ctx,
		v,
		seriesID,
		season,
		episodes,
		userData,
		filter.ImageSizeFor(imagesize.SlotPoster),
	)
	return &catalog.ItemDetail{
		ContentID:         seasonID,
		Type:              "season",
		Title:             seasonResp.Title,
		Overview:          seasonResp.Overview,
		SeriesID:          seriesID,
		SeriesTitle:       seriesDetail.Title,
		EpisodeLabels:     seriesDetail.EpisodeLabels,
		SeasonNumber:      &seasonNum,
		EpisodeCount:      &seasonResp.EpisodeCount,
		IsSpecials:        seasonNum == 0,
		SeasonUserData:    seasonResp.UserData,
		Cast:              seriesDetail.Cast,
		Crew:              seriesDetail.Crew,
		BackdropURL:       seriesDetail.BackdropURL,
		BackdropThumbhash: seriesDetail.BackdropThumbhash,
		PosterThumbhash:   seasonResp.PosterThumbhash,
		Versions:          []catalog.FileVersion{},
		Subtitles:         []catalog.SubtitleInfo{},
	}, nil
}

func parseSyntheticSeasonID(contentID string) (string, int, bool) {
	return catalog.ParseSyntheticSeasonID(contentID)
}

// seasonDetailUserData is a stored season's watch state for the viewer, nil
// when it has none or its episodes cannot be read.
func (h *CatalogResourceHandler) seasonDetailUserData(ctx context.Context, v ItemViewer, seasonID string) *catalog.SeasonUserData {
	if h.items.episodeRepo == nil {
		return nil
	}
	if userData, ok := h.items.parentRollupUserData(ctx, v, itemTypeSeason, seasonID); ok {
		return userData
	}
	episodes, err := h.items.episodeRepo.ListBySeasonID(ctx, seasonID)
	if err != nil {
		return nil
	}
	if episodes, err = h.items.episodeRepo.WithinQualityCeiling(ctx, episodes, v.Access); err != nil {
		return nil
	}
	return h.items.getAggregateUserData(ctx, v, episodes)
}

// enrichItemDetail adds the viewer's state to detail. curates is
// CanViewFilePaths for the request; file paths and names are stripped
// without it.
func (h *CatalogResourceHandler) enrichItemDetail(ctx context.Context, v ItemViewer, detail *catalog.ItemDetail, curates bool) {
	if detail == nil {
		return
	}
	{
		input := catalog.PlayableTargetInput{
			ContentID:    detail.ContentID,
			Type:         detail.Type,
			SeriesID:     detail.SeriesID,
			SeasonNumber: detail.SeasonNumber,
		}
		target := h.items.resolvePlayableTargets(ctx, v, []catalog.PlayableTargetInput{input}, nil, v.Access)[input.Key()]
		detail.PlayContentID = target.ContentID
		detail.PlaySeasonNumber = target.SeasonNumber
	}

	state, batched := h.batchedViewerState(ctx, v, detail)
	switch detail.Type {
	case "season":
		// A synthetic season arrives with its watch state. Its ID links no
		// episodes, so reading them again by it would drop that state.
		if detail.SeasonUserData == nil {
			detail.SeasonUserData = h.seasonDetailUserData(ctx, v, detail.ContentID)
		}
	case "series":
		if h.items.episodeRepo != nil {
			if v.Access.HasQualityCeiling() {
				detail.SeasonUserData = h.items.listedSeasonsUserData(ctx, v, detail.ContentID)
			} else if userData, ok := h.items.parentRollupUserData(ctx, v, detail.Type, detail.ContentID); ok {
				detail.SeasonUserData = userData
			} else if episodes, err := h.items.episodeRepo.ListBySeries(ctx, detail.ContentID); err == nil {
				detail.SeasonUserData = h.items.getAggregateUserData(ctx, v, episodes)
			}
		}
	case "movie", "episode", "audiobook", "ebook":
		if batched && detail.Type != itemTypeEbook {
			detail.SeasonUserData = state.leaf
		} else {
			detail.SeasonUserData = h.items.getLeafUserData(ctx, v, detail.ContentID, detail.Type)
		}
		applyEffectiveEditionPreference(detail.SeasonUserData, &detail.EffectiveVersionEditionKey)
		projectEditionPreference(detail.EditionAliases, detail.SeasonUserData, &detail.EffectiveVersionEditionKey)
		catalog.OrderPlaybackVariants(detail.PlaybackVariants, v.Access.SelectedFileID, detail.EffectiveVersionEditionKey, detail.SeasonUserData)
		detail.Intro, detail.Credits, detail.Recap, detail.Preview = catalog.SelectPlaybackMarkers(
			detail.Versions, detail.PlaybackVariants, v.Access.SelectedFileID,
			detail.Intro, detail.Credits, detail.Recap, detail.Preview,
		)
	}

	detail.ViewerCurates = curates
	if !detail.ViewerCurates {
		detail.HideFileIdentity()
	}

	if batched {
		state.applyTo(detail)
		return
	}
	h.enrichViewerState(ctx, v, detail)
}

// detailViewerState is the viewer's own state for one item detail, as
// batchedViewerState reads it.
type detailViewerState struct {
	// read is false when the batch failed; the detail then shows no viewer
	// state, as it shows none when a one-at-a-time read fails.
	read      bool
	leaf      *catalog.SeasonUserData
	userState catalog.ItemUserState
	rating    *int
}

// applyTo sets the detail's user state and rating. Played comes from the
// detail's user data, which the caller has already set.
func (s detailViewerState) applyTo(detail *catalog.ItemDetail) {
	if !s.read {
		return
	}
	userState := s.userState
	userState.Played = detail.SeasonUserData != nil && detail.SeasonUserData.Played
	detail.UserState = &userState
	if s.rating != nil {
		detail.UserRating = s.rating
	}
}

// batchedViewerState reads in one round trip what enrichItemDetail and
// enrichViewerState otherwise read one query at a time: a leaf item's
// progress (and a movie's version choice), the favorite, watchlist and
// not-interested marks, the rating, and whether the profile has a watchlist
// title entry that promotion could move onto the library watchlist. It
// needs a store whose state lives beside the catalog; batched is false
// otherwise, and the caller reads one at a time.
func (h *CatalogResourceHandler) batchedViewerState(ctx context.Context, v ItemViewer, detail *catalog.ItemDetail) (state detailViewerState, batched bool) {
	store, profileID, ok := h.items.viewerUserStore(ctx, v)
	if !ok || h.items.browseRepo == nil || h.items.browseRepo.Pool() == nil {
		return state, false
	}
	leaf := detail.Type == itemTypeMovie || detail.Type == itemTypeEpisode || detail.Type == itemTypeAudiobook
	var batch pgx.Batch
	var viewer userstore.ItemViewerState
	if !userstore.QueueItemViewerState(store, &batch, userstore.ItemViewerStateQuery{
		ProfileID:     profileID,
		MediaItemID:   detail.ContentID,
		Progress:      leaf,
		VersionChoice: detail.Type == itemTypeMovie,
		Marks:         true,
	}, &viewer) {
		return state, false
	}
	userID := v.accountID(ctx)
	var rating *catalog.UserRating
	if h.items.ratingsRepo != nil {
		catalog.QueueUserRating(&batch, userID, profileID, detail.ContentID, &rating)
	}
	promoteAccess := v.Access
	promoteAccess.UserID, promoteAccess.ProfileID = userID, profileID
	var promotable bool
	if h.promotesWatchlist(v, detail) {
		h.watchlistPromoter.QueuePromotable(&batch, promoteAccess, &promotable)
	}
	if err := h.items.browseRepo.Pool().SendBatch(ctx, &batch).Close(); err != nil {
		return state, true
	}
	if promotable {
		// The batch read the watchlist before promotion could add the item.
		h.watchlistPromoter.PromoteWatchlistItem(ctx, promoteAccess, detail.ContentID)
		inWatchlist, err := store.InWatchlist(ctx, profileID, detail.ContentID)
		if err != nil {
			return state, true
		}
		viewer.InWatchlist = inWatchlist
	}

	state.read = true
	if leaf {
		state.leaf = leafUserDataFromProgress(viewer.Progress)
		if detail.Type == itemTypeMovie {
			state.leaf = applyVersionChoice(state.leaf, viewer.VersionChoice)
		}
	}
	state.userState = catalog.ItemUserState{
		IsFavorite:    viewer.IsFavorite,
		InWatchlist:   viewer.InWatchlist,
		NotInterested: viewer.NotInterested,
	}
	if rating != nil {
		state.rating = &rating.Score
	}
	return state, true
}

func (h *CatalogResourceHandler) enrichViewerState(ctx context.Context, v ItemViewer, detail *catalog.ItemDetail) {
	store, profileID, ok := h.items.viewerUserStore(ctx, v)
	if !ok || detail == nil {
		return
	}

	isFavorite, err := store.IsFavorite(ctx, profileID, detail.ContentID)
	if err != nil {
		return
	}
	if h.promotesWatchlist(v, detail) {
		promoteAccess := v.Access
		promoteAccess.UserID, promoteAccess.ProfileID = v.accountID(ctx), profileID
		h.watchlistPromoter.PromoteWatchlistItem(ctx, promoteAccess, detail.ContentID)
	}
	inWatchlist, err := store.InWatchlist(ctx, profileID, detail.ContentID)
	if err != nil {
		return
	}
	notInterested, err := store.GetNotInterested(ctx, profileID, detail.ContentID)
	if err != nil {
		return
	}

	detail.UserState = &catalog.ItemUserState{
		Played:        detail.SeasonUserData != nil && detail.SeasonUserData.Played,
		IsFavorite:    isFavorite,
		InWatchlist:   inWatchlist,
		NotInterested: notInterested != nil,
	}

	if h.items.ratingsRepo == nil {
		return
	}

	userID := v.accountID(ctx)
	if userID == 0 {
		return
	}

	rating, err := h.items.ratingsRepo.Get(ctx, userID, profileID, detail.ContentID)
	if err != nil || rating == nil {
		return
	}

	detail.UserRating = &rating.Score
}

// seasonListArtworkParam is the series-seasons query parameter advertised by
// the images capability; false omits all poster preparation.
const seasonListArtworkParam = "include_artwork"

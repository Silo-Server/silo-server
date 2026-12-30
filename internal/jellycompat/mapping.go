package jellycompat

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/lang"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/ratingsources"
)

// allDetailFields is a sentinel passed to itemFromList so detail views include all fields.
var allDetailFields = map[string]bool{
	"*": true, "overview": true, "genres": true, "premieredate": true,
	"studios": true, "tags": true, "taglines": true, "etag": true,
	"sortname": true, "productionlocations": true, "criticrating": true,
	"providerids": true, "externalurls": true, "remotetrailers": true,
	"datecreated": true, "mediastreams": true, "path": true,
}

type mapper struct {
	codec          *ResourceIDCodec
	serverID       string
	imageTagSigner *imageTagSigner
	// ratings decides which external ratings items carry beyond IMDb and
	// TMDB, as on native title pages. Nil shows only those two.
	ratings *shownRatings
}

// shownRatingsTTL is how long the compat mappers keep one read of the shown
// rating sources, failed or not.
const shownRatingsTTL = time.Second

// shownRatings reads which rating sources the administrator shows, for the
// compat mappers. A mapper has no request to read once for, and the policy
// caches nothing while its reads fail, so a response would otherwise retry
// the database once per item. Keeping each read for shownRatingsTTL bounds
// that to one read per second.
type shownRatings struct {
	policy *ratingsources.Policy
	now    func() time.Time

	mu    sync.Mutex
	sel   ratingsources.Selection
	until time.Time
}

func newShownRatings(policy *ratingsources.Policy) *shownRatings {
	return &shownRatings{policy: policy, now: time.Now}
}

// shows reports whether items carry ratings from source.
func (s *shownRatings) shows(source string) bool {
	if s == nil || s.policy == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.now().Before(s.until) {
		s.sel = s.policy.Selection(context.Background())
		// From when the read ended: a failed read can take the policy's
		// whole timeout, and must not come back already expired.
		s.until = s.now().Add(shownRatingsTTL)
	}
	return s.sel.Shows(source)
}

func newMapper(codec *ResourceIDCodec, cfg *config.Config) *mapper {
	serverID := ""
	imageTagSecret := ""
	if cfg != nil {
		serverID = cfg.JellyfinCompat.ServerID
		imageTagSecret = cfg.Auth.JWTSecret
	}
	return &mapper{codec: codec, serverID: serverID, imageTagSigner: newImageTagSigner(imageTagSecret)}
}

// displayPreferencesID is Jellyfin's DisplayPreferencesId for a view: the
// view's GUID in "N" format (no hyphens).
func displayPreferencesID(viewID string) string {
	return strings.ReplaceAll(viewID, "-", "")
}

func (m *mapper) viewFromLibrary(library upstreamUserLibrary) baseItemDTO {
	imgTags := map[string]string{}
	routeID := m.codec.EncodeIntID(EncodedIDLibrary, int64(library.ID))
	if library.PosterPath != "" {
		imgTags["Primary"] = m.imageTagSigner.Tag(
			imageTagSeed(routeID, "Primary", library.PosterPath),
		)
	}

	return baseItemDTO{
		ID:             routeID,
		Type:           "CollectionFolder",
		MediaType:      "Unknown",
		IsFolder:       true,
		Name:           library.Name,
		ServerID:       m.serverID,
		CollectionType: libraryCollectionType(library.Type),
		SortName:       strings.ToLower(library.Name),
		// Jellyfin clients key per-library view settings on this; Jellyfin
		// for Android TV crashes reopening a library without it.
		DisplayPreferencesID: displayPreferencesID(routeID),
		ImageTags:            imgTags,
		UserData: &itemUserDataDTO{
			Key:    routeID,
			ItemID: routeID,
		},
	}
}

// applyPlayableLocation stamps location fields for a movie/episode based on
// whether any media file backs it. Fileless (provider-metadata-only) items are
// Jellyfin "Virtual" and carry no VideoType, so clients exclude them from
// playback queues. Items whose file went missing are currently also reported
// as Virtual rather than Jellyfin's "Offline".
func applyPlayableLocation(dto *baseItemDTO, hasFile bool) {
	if hasFile {
		dto.LocationType = "FileSystem"
		dto.VideoType = "VideoFile"
	} else {
		dto.LocationType = "Virtual"
		dto.VideoType = ""
	}
}

func (m *mapper) itemFromList(item upstreamListItem, isFavorite bool, progress *upstreamProgress, fields map[string]bool) baseItemDTO {
	_, allFields := fields["*"] // detail views pass allDetailFields sentinel

	dto := baseItemDTO{
		ID:              m.codec.EncodeStringID(EncodedIDItem, item.ContentID),
		Type:            jellyfinItemType(item.Type),
		IsFolder:        jellyfinIsFolder(item.Type),
		Name:            item.Title,
		ServerID:        m.serverID,
		ProductionYear:  item.Year,
		OfficialRating:  item.ContentRating,
		CommunityRating: item.RatingIMDB,
		CriticRating:    m.criticRating(item.RatingRTCritic),
		// Jellyfin 12 reports the item's own original language, uninherited.
		OriginalLanguage: item.OriginalLanguage,
		ImageTags:        map[string]string{},
		UserData:         userDataDTO(m.codec.EncodeStringID(EncodedIDItem, item.ContentID), jellyfinIsFolder(item.Type), item.UserData, isFavorite, progress),
	}

	if mt := jellyfinMediaType(item.Type); mt != "" {
		dto.MediaType = mt
	}
	if ticks := runtimeTicks(item.DurationSeconds, item.Runtime); ticks > 0 {
		dto.RunTimeTicks = ticks
	}
	if item.Type == "movie" || item.Type == "episode" {
		applyPlayableLocation(&dto, item.HasMediaFiles == nil || *item.HasMediaFiles)
	}
	if item.SeriesID != "" {
		dto.SeriesID = m.codec.EncodeStringID(EncodedIDItem, item.SeriesID)
		dto.SeriesName = item.SeriesTitle
	}
	if item.SeasonNumber != nil {
		dto.ParentIndexNumber = item.SeasonNumber
	}
	if item.EpisodeNumber != nil {
		dto.IndexNumber = item.EpisodeNumber
	}
	if item.EpisodeCount != nil {
		dto.ChildCount = *item.EpisodeCount
		dto.RecursiveItemCount = *item.EpisodeCount
	}
	if item.SeasonCount != nil {
		seasonCount := *item.SeasonCount
		dto.ChildCount = seasonCount
		if item.EpisodeCount == nil {
			dto.RecursiveItemCount = seasonCount
		}
		dto.SeasonCount = seasonCount
	}
	// Each tag names the stored path of the image it offers (itemImageTag), so
	// it is the same in every response that offers that image. An image with a
	// URL but no stored path (a provider URL) gets no tag.
	if item.PosterURL != "" {
		if tag := itemImageTag(m.imageTagSigner, item.ContentID, "Primary", listItemPrimaryImagePath(item)); tag != "" {
			dto.ImageTags["Primary"] = tag
		}
	}
	if item.BackdropURL != "" {
		if tag := itemImageTag(m.imageTagSigner, item.ContentID, "Backdrop", item.BackdropPath); tag != "" {
			dto.BackdropImageTags = []string{tag}
		}
	}
	// Advertise the logo as Jellyfin does, so clients that check ImageTags
	// know it exists. Episodes carry no logo of their own; applySeriesImages
	// points their ParentLogoItemId at the series instead.
	if item.LogoURL != "" && item.Type != "episode" {
		if tag := itemImageTag(m.imageTagSigner, item.ContentID, "Logo", item.LogoPath); tag != "" {
			dto.ImageTags["Logo"] = tag
		}
	}
	m.applyExtraImageTags(&dto, item)
	if ratio := primaryAspectRatio(item.Type); ratio != nil {
		dto.PrimaryImageAspectRatio = ratio
	}

	// Optional fields — only included when explicitly requested via Fields param.
	if allFields || fields["overview"] {
		dto.Overview = item.Overview
	}
	if allFields || fields["genres"] {
		dto.Genres = nonNilStrings(item.Genres)
		dto.GenreItems = m.genreItems(item.Genres)
	}
	// PremiereDate is always included (part of Jellyfin's minimal default set).
	if item.AirDate != "" {
		dto.PremiereDate = ensureRFC3339(item.AirDate)
	}
	if allFields || fields["etag"] {
		dto.Etag = itemEtag(item)
	}
	if allFields || fields["sortname"] {
		dto.SortName = firstNonEmpty(item.SortTitle, item.Title)
	}
	if allFields || fields["studios"] {
		dto.Studios = m.namePairs(item.Studios, EncodedIDStudio)
	}
	if allFields || fields["taglines"] {
		dto.Taglines = []string{}
		if item.Tagline != "" {
			dto.Taglines = []string{item.Tagline}
		}
	}
	if allFields || fields["tags"] {
		dto.Tags = []string{}
	}
	if allFields || fields["productionlocations"] {
		dto.ProductionLocations = append([]string{}, lang.UniqueCountries(item.Countries)...)
	}
	if allFields || fields["mediasourcecount"] {
		// The list path has no version data, so assume matched playable items
		// have exactly one source. Unmatched/file-missing items leave this
		// unset so clients fall back to the detail path (which reports the
		// real count via len(item.Versions)).
		if isPlayableItemType(item.Type) && item.Status == "matched" {
			dto.MediaSourceCount = 1
		}
	}
	if allFields || fields["providerids"] {
		dto.ProviderIDs = providerIDMap(item.ImdbID, item.TmdbID, item.TvdbID)
	}
	// Fields that are never populated in list view — only include in detail.
	if allFields {
		dto.PlayAccess = "Full"
		dto.EnableMediaSourceDisplay = true
		dto.DisplayPreferencesID = m.codec.EncodeStringID(EncodedIDItem, item.ContentID)
		dto.ExternalURLs = []map[string]any{}
		dto.RemoteTrailers = []map[string]any{}
		dto.ImageBlurHashes = map[string]map[string]string{}
		dto.LockedFields = []string{}
		dto.Chapters = []map[string]any{}
		dto.MediaStreams = []mediaStreamDTO{}
	}

	return dto
}

// criticRating is Jellyfin's CriticRating, which clients render as the Rotten
// Tomatoes percentage: the stored critic score, when the administrator shows
// that source on title pages.
func (m *mapper) criticRating(score *int) *float64 {
	if score == nil || *score < 0 || *score > 100 {
		return nil
	}
	if !m.ratings.shows(models.RatingSourceRTCritic) {
		return nil
	}
	v := float64(*score)
	return &v
}

// itemFromDetail maps a detail payload into a full baseItemDTO, including every
// heavy field (People, MediaSources, MediaStreams, Chapters). Use this from
// single-item detail endpoints where the client expects the full payload.
func (m *mapper) itemFromDetail(item upstreamItemDetail, isFavorite bool, progress *upstreamProgress) baseItemDTO {
	return m.itemFromDetailWithFields(item, isFavorite, progress, nil)
}

// itemFromDetailWithFields is the field-aware variant used by list endpoints
// that fall into the detail path. A nil requestedFields map means "all fields"
// (legacy detail-endpoint behavior). When non-nil, heavy nested arrays are only
// populated if the client explicitly requested them via the Fields query
// parameter — matching Jellyfin's opt-in semantics for People, MediaSources,
// MediaStreams, and Chapters.
func (m *mapper) itemFromDetailWithFields(item upstreamItemDetail, isFavorite bool, progress *upstreamProgress, requestedFields map[string]bool) baseItemDTO {
	allFields := requestedFields == nil
	wantField := func(name string) bool {
		return allFields || requestedFields[name]
	}

	// An episode detail's poster is its still (buildEpisodeDetail), the image
	// the episode's Primary route shows, so its Primary tag names the still.
	stillPath := ""
	if item.Type == compatEpisodeType {
		stillPath = item.PosterPath
	}
	listFields := requestedFields
	if allFields {
		listFields = allDetailFields
	}
	dto := m.itemFromList(upstreamListItem{
		ContentID:        item.ContentID,
		Type:             item.Type,
		Title:            item.Title,
		SortTitle:        item.SortTitle,
		OriginalLanguage: item.OriginalLanguage,
		Year:             item.Year,
		Genres:           item.Genres,
		ContentRating:    item.ContentRating,
		RatingIMDB:       item.RatingIMDB,
		RatingRTCritic:   item.RatingRTCritic,
		Overview:         item.Overview,
		PosterURL:        item.PosterURL,
		BackdropURL:      item.BackdropURL,
		PosterPath:       item.PosterPath,
		StillPath:        stillPath,
		BackdropPath:     item.BackdropPath,
		LogoURL:          item.LogoURL,
		LogoPath:         item.LogoPath,
		UpdatedAt:        item.UpdatedAt,
		SeasonCount:      item.SeasonCount,
		SeriesID:         item.SeriesID,
		SeriesTitle:      item.SeriesTitle,
		SeasonNumber:     item.SeasonNumber,
		EpisodeNumber:    item.EpisodeNumber,
		EpisodeCount:     item.EpisodeCount,
		Runtime:          item.Runtime,
		AirDate:          derefString(item.AirDate),
		Studios:          item.Studios,
		Countries:        item.Countries,
		Tagline:          item.Tagline,
		ImdbID:           item.ImdbID,
		TmdbID:           item.TmdbID,
		TvdbID:           item.TvdbID,
		UserData:         item.UserData,
		// Cached artwork paths that seed the image tags.
		BannerPath:         item.BannerPath,
		ThumbPath:          item.ThumbPath,
		ClearArtPath:       item.ClearArtPath,
		DiscPath:           item.DiscPath,
		ExtraBackdropPaths: item.ExtraBackdropPaths,
	}, isFavorite, progress, listFields)

	if wantField("people") {
		dto.People = make([]personDTO, 0, len(item.Cast)+len(item.Crew))
		for _, cast := range item.Cast {
			personID, _ := strconv.ParseInt(cast.PersonID, 10, 64)
			routeID := m.codec.EncodeIntID(EncodedIDPerson, personID)
			var primaryTag string
			if cast.PhotoURL != "" {
				primaryTag = personPrimaryImageTag(m.imageTagSigner, routeID, cast.PhotoPath, cast.PhotoThumbhash)
			}
			dto.People = append(dto.People, personDTO{
				ID:              routeID,
				Name:            cast.Name,
				Role:            cast.Character,
				Type:            "Actor",
				PrimaryImageTag: primaryTag,
			})
		}
		for _, crew := range item.Crew {
			personID, _ := strconv.ParseInt(crew.PersonID, 10, 64)
			routeID := m.codec.EncodeIntID(EncodedIDPerson, personID)
			var primaryTag string
			if crew.PhotoURL != "" {
				primaryTag = personPrimaryImageTag(m.imageTagSigner, routeID, crew.PhotoPath, crew.PhotoThumbhash)
			}
			dto.People = append(dto.People, personDTO{
				ID:              routeID,
				Name:            crew.Name,
				Role:            crew.Job,
				Type:            crew.Job,
				PrimaryImageTag: primaryTag,
			})
		}
	}
	// Remote provider trailers and local extras counts. Gate optional detail
	// fields on wantField so list callers asking for a single detail field (for
	// example Fields=MediaSources) do not receive unrequested metadata.
	if wantField("remotetrailers") {
		dto.RemoteTrailers = remoteTrailerDTOs(item.Videos)
	}
	if wantField("externalurls") && dto.ExternalURLs == nil {
		dto.ExternalURLs = []map[string]any{}
	}
	if wantField("settings") && dto.LockedFields == nil {
		dto.LockedFields = []string{}
	}
	if wantField("displaypreferencesid") {
		dto.DisplayPreferencesID = m.codec.EncodeStringID(EncodedIDItem, item.ContentID)
	}
	if wantField("playaccess") {
		dto.PlayAccess = "Full"
	}
	if wantField("enablemediasourcedisplay") {
		dto.EnableMediaSourceDisplay = true
	}
	if wantField("imageblurhashes") && dto.ImageBlurHashes == nil {
		dto.ImageBlurHashes = map[string]map[string]string{}
	}
	localTrailers, specialFeatures := countLocalExtras(item.Extras)
	dto.LocalTrailerCount = localTrailers
	dto.SpecialFeatureCount = specialFeatures

	if item.SeriesID != "" {
		dto.SeriesID = m.codec.EncodeStringID(EncodedIDItem, item.SeriesID)
	}
	if item.Type == "season" {
		dto.ID = m.codec.EncodeStringID(EncodedIDSeason, item.ContentID)
	}
	dto.ServerID = m.serverID
	dto.CanDelete = false
	if wantField("originaltitle") {
		dto.OriginalTitle = firstNonEmpty(item.OriginalTitle, item.Title)
	}
	if wantField("sortname") {
		dto.SortName = detailSortName(&item)
		dto.ForcedSortName = dto.SortName
	}
	if item.AirDate != nil {
		dto.PremiereDate = ensureRFC3339(*item.AirDate)
	} else if item.Year > 0 {
		dto.PremiereDate = syntheticPremiereDate(item.Year)
	}
	if isPlayableItemType(item.Type) && len(item.Versions) > 0 {
		dto.MediaSourceCount = len(item.Versions)
		firstVersion := item.Versions[0]
		if firstVersion.Duration > 0 {
			dto.RunTimeTicks = secondsToTicks(float64(firstVersion.Duration))
		}
		if wantField("datecreated") {
			dto.DateCreated = formatCompatTime(firstVersion.AddedAt)
		}
		// CanDownload is load-bearing for Infuse: it refuses Direct Play
		// (Static=true streaming) of items it believes it cannot download.
		// The flag is backed by the /Items/{id}/Download route (streams.go).
		dto.CanDownload = true
		dto.HasSubtitles = versionsHaveSubtitles(item.Versions)
		dto.SupportsSync = false
		dto.Container = strings.ToLower(firstVersion.Container)
		applyPlayableLocation(&dto, true)
		if wantField("path") {
			dto.Path = item.mediaPath(firstVersion)
		}
		if len(firstVersion.VideoTracks) > 0 {
			dto.Width = firstVersion.VideoTracks[0].Width
			dto.Height = firstVersion.VideoTracks[0].Height
			dto.IsHD = isHDVideo(firstVersion.VideoTracks[0])
		}
		routeItemID := m.codec.EncodeStringID(EncodedIDItem, item.ContentID)
		wantMediaSources := wantField("mediasources")
		wantMediaStreams := wantField("mediastreams")
		if wantMediaSources {
			dto.MediaSources = make([]mediaSourceDTO, 0, len(item.Versions))
		}
		if wantMediaSources || wantMediaStreams {
			for _, version := range item.Versions {
				sourceID := m.codec.EncodeIntID(EncodedIDMediaSource, int64(version.FileID))
				streams := buildMediaStreams(routeItemID, sourceID, version)
				if wantMediaStreams {
					dto.MediaStreams = append(dto.MediaStreams, streams...)
				}
				if wantMediaSources {
					dto.MediaSources = append(dto.MediaSources, detailMediaSourceDTO(sourceID, item.mediaPath(version), version, streams))
				}
			}
		}
		if wantField("chapters") {
			dto.Chapters = compatChapters(firstVersion.Chapters, firstVersion.AddedAt)
		}
		if wantField("trickplay") {
			dto.Trickplay = m.compatTrickplay(item.Versions)
		}
	} else if isPlayableItemType(item.Type) {
		// Provider-metadata-only (unaired/missing) item: version data is
		// authoritative here, so override the FileSystem default set by
		// itemFromList with Jellyfin's Virtual contract.
		applyPlayableLocation(&dto, false)
	}
	// A requested MediaSources/MediaStreams/Chapters on a playable item without
	// a present version is [], as in Jellyfin; series and seasons have none.
	if isPlayableItemType(item.Type) {
		if wantField("mediasources") && dto.MediaSources == nil {
			dto.MediaSources = []mediaSourceDTO{}
		}
		if wantField("mediastreams") && dto.MediaStreams == nil {
			dto.MediaStreams = []mediaStreamDTO{}
		}
		if wantField("chapters") && dto.Chapters == nil {
			dto.Chapters = []map[string]any{}
		}
	}
	return dto
}

// detailSortName is an item's Jellyfin SortName.
func detailSortName(item *upstreamItemDetail) string {
	return firstNonEmpty(item.SortTitle, item.OriginalTitle, item.Title)
}

func (m *mapper) seasonFromUpstream(season upstreamSeason, seriesID string, isFavorite bool) baseItemDTO {
	dto := baseItemDTO{
		ID:                 m.codec.EncodeStringID(EncodedIDSeason, season.ContentID),
		Type:               "Season",
		Name:               season.Title,
		IsFolder:           true,
		ServerID:           m.serverID,
		ImageTags:          map[string]string{},
		SeriesID:           m.codec.EncodeStringID(EncodedIDItem, seriesID),
		ParentID:           m.codec.EncodeStringID(EncodedIDItem, seriesID),
		UserData:           userDataDTO(m.codec.EncodeStringID(EncodedIDSeason, season.ContentID), true, season.UserData, isFavorite, nil),
		ChildCount:         season.EpisodeCount,
		RecursiveItemCount: season.EpisodeCount,
	}
	dto.IndexNumber = &season.SeasonNumber
	if season.PosterURL != "" {
		if tag := itemImageTag(m.imageTagSigner, season.ContentID, "Primary", season.PosterPath); tag != "" {
			dto.ImageTags["Primary"] = tag
		}
	}
	return dto
}

// seasonListItem maps a season list item, such as a collection's season
// member, to the Season DTO the series' season list gives, with its series'
// name.
func (m *mapper) seasonListItem(item upstreamListItem, isFavorite bool, userData *catalog.SeasonUserData) baseItemDTO {
	season := upstreamSeason{
		UserData:   userData,
		ContentID:  item.ContentID,
		Title:      item.Title,
		PosterURL:  item.PosterURL,
		PosterPath: item.PosterPath,
	}
	if item.SeasonNumber != nil {
		season.SeasonNumber = *item.SeasonNumber
	}
	if item.EpisodeCount != nil {
		season.EpisodeCount = *item.EpisodeCount
	}
	dto := m.seasonFromUpstream(season, item.SeriesID, isFavorite)
	dto.SeriesName = item.SeriesTitle
	return dto
}

func (m *mapper) episodeFromUpstream(ep upstreamEpisode, isFavorite bool, progress *upstreamProgress, fields map[string]bool) baseItemDTO {
	_, allFields := fields["*"]
	dto := baseItemDTO{
		ID:           m.codec.EncodeStringID(EncodedIDItem, ep.ContentID),
		Type:         "Episode",
		MediaType:    "Video",
		Name:         ep.Title,
		ServerID:     m.serverID,
		RunTimeTicks: runtimeTicks(ep.DurationSeconds, ep.Runtime),
		ImageTags:    map[string]string{},
		SeriesName:   ep.SeriesTitle,
		UserData:     userDataDTO(m.codec.EncodeStringID(EncodedIDItem, ep.ContentID), false, ep.UserData, isFavorite, progress),
	}
	applyPlayableLocation(&dto, ep.HasMediaFiles == nil || *ep.HasMediaFiles)
	if allFields || fields["overview"] {
		dto.Overview = ep.Overview
	}
	if allFields || fields["providerids"] {
		dto.ProviderIDs = providerIDMap(ep.ImdbID, ep.TmdbID, ep.TvdbID)
	}
	dto.IndexNumber = &ep.EpisodeNumber
	dto.ParentIndexNumber = &ep.SeasonNumber
	if ep.SeriesID != "" {
		dto.SeriesID = m.codec.EncodeStringID(EncodedIDItem, ep.SeriesID)
	}
	if ep.SeasonID != "" {
		dto.SeasonID = m.codec.EncodeStringID(EncodedIDSeason, ep.SeasonID)
		dto.ParentID = m.codec.EncodeStringID(EncodedIDSeason, ep.SeasonID)
	}
	if ep.StillURL != "" {
		if tag := itemImageTag(m.imageTagSigner, ep.ContentID, "Primary", ep.StillPath); tag != "" {
			dto.ImageTags["Primary"] = tag
		}
	}
	return dto
}

type seriesImageSet struct {
	ContentID    string
	PosterURL    string
	PosterPath   string
	BackdropURL  string
	BackdropPath string
	LogoURL      string
	LogoPath     string
	// ThumbPath is the series' own thumb. The series' Thumb image is this
	// path, else its backdrop (see imageSlotChain's Thumb row in the route).
	ThumbPath string
}

// applySeriesImages sets series/parent image tags on an episode DTO so clients
// can display the series poster, backdrop and logo in Continue Watching / Next
// Up and the player. Jellyfin points an episode's ParentLogoItemId at its
// series; clients read the show logo from there, never from the episode.
func (m *mapper) applySeriesImages(dto *baseItemDTO, series seriesImageSet) {
	if dto.SeriesID == "" {
		return
	}
	// Each tag is the series' own tag for the same image, so the parent fields
	// and the series' ImageTags name one cached image.
	if series.PosterURL != "" {
		if tag := itemImageTag(m.imageTagSigner, series.ContentID, "Primary", series.PosterPath); tag != "" {
			dto.SeriesPrimaryImageTag = tag
			if dto.ParentPrimaryImageItemID == "" {
				dto.ParentPrimaryImageItemID = dto.SeriesID
				dto.ParentPrimaryImageTag = tag
			}
		}
	}
	if series.BackdropURL != "" {
		if tag := itemImageTag(m.imageTagSigner, series.ContentID, "Backdrop", series.BackdropPath); tag != "" {
			dto.ParentBackdropImageTags = []string{tag}
			dto.ParentBackdropItemID = dto.SeriesID
		}
	}
	// The series' Thumb route serves its thumb, else its backdrop, so the tag
	// names that image under the Thumb type. A backdrop stands in only when it
	// resolved, as for the backdrop tags above.
	thumbPath := series.ThumbPath
	if thumbPath == "" && series.BackdropURL != "" {
		thumbPath = series.BackdropPath
	}
	if tag := itemImageTag(m.imageTagSigner, series.ContentID, compatImageThumb, thumbPath); tag != "" {
		dto.ParentThumbImageTag = tag
		dto.ParentThumbItemID = dto.SeriesID
	}
	if series.LogoURL != "" {
		if tag := itemImageTag(m.imageTagSigner, series.ContentID, "Logo", series.LogoPath); tag != "" {
			dto.ParentLogoItemID = dto.SeriesID
			dto.ParentLogoImageTag = tag
		}
	}
}

// applySeasonPrimaryImage points an episode's parent poster at its season,
// as Jellyfin 12 does, when the season has a poster of its own. Otherwise the
// series poster set by applySeriesImages stays the parent poster. The tag seed
// matches seasonFromUpstream so the season image route accepts it.
func (m *mapper) applySeasonPrimaryImage(dto *baseItemDTO, season seriesImageSet) {
	if season.ContentID == "" || season.PosterURL == "" {
		return
	}
	tag := itemImageTag(m.imageTagSigner, season.ContentID, "Primary", season.PosterPath)
	if tag == "" {
		return
	}
	dto.ParentPrimaryImageItemID = m.codec.EncodeStringID(EncodedIDSeason, season.ContentID)
	dto.ParentPrimaryImageTag = tag
}

func userDataDTO(itemID string, isFolder bool, data *catalog.SeasonUserData, isFavorite bool, progress *upstreamProgress) *itemUserDataDTO {
	dto := &itemUserDataDTO{IsFavorite: isFavorite, ItemID: itemID, Key: itemID}

	if data != nil {
		pos := clampResumeSeconds(data.PositionSeconds, data.DurationSeconds)
		dto.PlaybackPositionTicks = resumeTicks(pos, data.FilePositionSeconds)
		dto.PlayedPercentage = playedPercentage(pos, data.DurationSeconds)
		dto.Played = data.Played
		dto.UnplayedItemCount = data.UnplayedCount
		if data.Played {
			dto.PlayCount = 1
		}
	}

	if progress != nil {
		pos := clampResumeSeconds(progress.PositionSeconds, progress.DurationSeconds)
		played := dto.Played || progress.Completed
		inFile := progress.FilePositionSeconds
		if data != nil && data.FilePositionSeconds != nil {
			// The item's own data already names the part its versions open with.
			inFile = data.FilePositionSeconds
		}
		dto.PlaybackPositionTicks = resumeTicks(pos, inFile)
		dto.PlayedPercentage = playedPercentage(pos, progress.DurationSeconds)
		dto.Played = played
		if played {
			dto.PlayCount = 1
		}
		dto.LastPlayedDate = progress.UpdatedAt
	}

	// Jellyfin folders report the share of children played, so a played
	// series or season reports 100.
	if isFolder && dto.Played {
		dto.PlayedPercentage = 100
	}

	return dto
}

// resumeTicks is where a client resumes. A part of a multipart item plays on its
// own clock, so its position is the one inside the file. PlayedPercentage stays
// the share of the whole item. A later part opens one second in at the earliest,
// because apps take 0 as no resume point and start the first part.
func resumeTicks(pos float64, inFile *float64) int64 {
	if pos > 0 && inFile != nil {
		pos = math.Max(*inFile, 1)
	}
	return secondsToTicks(pos)
}

// playedPercentage derives PlayedPercentage from the same clamped position
// used for PlaybackPositionTicks so the two fields can never disagree. Like
// Jellyfin, a video with no resume point reports 0, which omits the field,
// even when it is played: clients that draw a bar for any positive value
// would otherwise show a full bar on every watched item. A rewatch in flight
// reports its live fraction.
func playedPercentage(clampedPos, duration float64) float64 {
	if duration <= 0 {
		return 0
	}
	return (clampedPos / duration) * 100
}

func jellyfinItemType(native string) string {
	switch strings.ToLower(native) {
	case "movie":
		return "Movie"
	case "series":
		return "Series"
	case "episode":
		return "Episode"
	case "season":
		return "Season"
	case "extra":
		// Local extras have no dedicated BaseItemKind; plain Video is what
		// Jellyfin uses for special features.
		return "Video"
	default:
		if native == "" {
			return ""
		}
		return strings.ToUpper(native[:1]) + strings.ToLower(native[1:])
	}
}

func libraryCollectionType(native string) string {
	switch native {
	case "movies":
		return "movies"
	case "series":
		return "tvshows"
	default:
		return native
	}
}

func jellyfinMediaType(native string) string {
	switch strings.ToLower(native) {
	case "movie", "episode":
		return "Video"
	default:
		return ""
	}
}

func jellyfinIsFolder(native string) bool {
	switch strings.ToLower(native) {
	case "series", "season":
		return true
	default:
		return false
	}
}

func isPlayableItemType(native string) bool {
	switch strings.ToLower(native) {
	case "movie", "episode":
		return true
	default:
		return false
	}
}

func (m *mapper) genreItems(genres []string) []namePairDTO {
	return m.namePairs(genres, EncodedIDGenre)
}

func (m *mapper) namePairs(values []string, kind EncodedIDType) []namePairDTO {
	items := make([]namePairDTO, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		items = append(items, namePairDTO{
			Name: trimmed,
			ID:   m.codec.EncodeStringID(kind, trimmed),
		})
	}
	return items
}

func primaryAspectRatio(native string) *float64 {
	switch strings.ToLower(native) {
	case "movie", "series":
		value := 2.0 / 3.0 // portrait poster
		return &value
	case "episode":
		value := 16.0 / 9.0 // landscape still
		return &value
	default:
		return nil
	}
}

// isHDVideo reports Jellyfin's IsHD for a video track: 720 lines and up, as
// Jellyfin 12 reports it (a 1280x536 scope encode is not HD there).
func isHDVideo(track models.VideoTrack) bool {
	return track.Height >= 720
}

func versionsHaveSubtitles(versions []catalog.FileVersion) bool {
	for _, version := range versions {
		if len(version.SubtitleTracks) > 0 {
			return true
		}
	}
	return false
}

func compatChapters(chapters []catalog.VersionChapter, addedAt time.Time) []map[string]any {
	if len(chapters) == 0 {
		return []map[string]any{}
	}

	imageDateModified := formatCompatTime(addedAt)
	if imageDateModified == "" {
		imageDateModified = formatCompatTime(time.Unix(0, 0))
	}

	items := make([]map[string]any, 0, len(chapters))
	for _, chapter := range chapters {
		item := map[string]any{
			"StartPositionTicks": secondsToTicks(chapter.StartSeconds),
			"EndPositionTicks":   secondsToTicks(chapter.EndSeconds),
			"Name":               chapter.Title,
			"ImageDateModified":  imageDateModified,
		}
		if chapter.ThumbnailURL != "" {
			item["ImagePath"] = chapter.ThumbnailURL
		}
		if chapter.ThumbnailThumbhash != "" {
			item["ImageTag"] = chapter.ThumbnailThumbhash
		}
		items = append(items, item)
	}
	return items
}

// remoteTrailerDTOs maps remote provider videos of trailer kinds onto
// Jellyfin's RemoteTrailers MediaUrl shape ({Url, Name}). Non-trailer kinds
// (featurettes, clips, ...) have no Jellyfin remote surface and are omitted.
func remoteTrailerDTOs(videos []catalog.ItemVideoInfo) []map[string]any {
	trailers := []map[string]any{}
	for _, v := range videos {
		if v.Kind != string(models.ExtraKindTrailer) && v.Kind != string(models.ExtraKindTeaser) {
			continue
		}
		var url string
		switch v.Site {
		case "youtube":
			url = "https://www.youtube.com/watch?v=" + v.SiteKey
		case "vimeo":
			url = "https://vimeo.com/" + v.SiteKey
		default:
			continue
		}
		trailers = append(trailers, map[string]any{
			"Url":  url,
			"Name": v.Name,
		})
	}
	return trailers
}

// countLocalExtras splits local extras into Jellyfin's LocalTrailerCount
// (trailer/teaser kinds, surfaced via /LocalTrailers) and SpecialFeatureCount
// (everything else, surfaced via /SpecialFeatures).
func countLocalExtras(extras []catalog.ItemExtraInfo) (localTrailers, specialFeatures int) {
	for _, e := range extras {
		if isLocalTrailerKind(e.Kind) {
			localTrailers++
		} else {
			specialFeatures++
		}
	}
	return localTrailers, specialFeatures
}

func isLocalTrailerKind(kind string) bool {
	return kind == string(models.ExtraKindTrailer) || kind == string(models.ExtraKindTeaser)
}

func minutesToTicks(minutes int) int64 {
	return int64(minutes) * 600_000_000
}

func secondsToTicks(seconds float64) int64 {
	return int64(seconds * 10_000_000)
}

// runtimeTicks resolves RunTimeTicks probed-duration-first with the catalog
// runtime as fallback, matching the v1 API's contentDurationSeconds. Returns
// 0 when neither is known; RunTimeTicks is omitempty, so the field stays
// absent rather than being emitted as a bogus 0.
func runtimeTicks(durationSeconds, runtimeMinutes int) int64 {
	if durationSeconds > 0 {
		return secondsToTicks(float64(durationSeconds))
	}
	if runtimeMinutes > 0 {
		return minutesToTicks(runtimeMinutes)
	}
	return 0
}

// clampResumeSeconds normalizes a stored resume position for client-facing
// user data. Completed rows store position 0, so fully watched items report 0
// (clients start fresh) while a rewatch in flight reports its live resume
// point alongside Played=true — matching real Jellyfin. The position is
// clamped to the item duration so a stale/overflowed stored position cannot
// drive the player past end-of-file (which stalls the HLS transcoder on
// resume).
func clampResumeSeconds(position, duration float64) float64 {
	if duration > 0 && position > duration {
		position = duration
	}
	if position < 0 {
		position = 0
	}
	return position
}

// listItemPrimaryImagePath is the stored path of the image a list row offers
// as its Primary. For an episode it is the image the episode's Primary route
// shows, its own still and else its series' backdrop, never the season or
// series poster the catalog gives an episode row; for anything else, the row's
// poster, else its still.
func listItemPrimaryImagePath(item upstreamListItem) string {
	if item.Type == compatEpisodeType {
		return firstNonEmpty(item.StillPath, item.BackdropPath)
	}
	return firstNonEmpty(item.PosterPath, item.StillPath)
}

// imageTagSeed is the signed-tag seed of a library tile, a BoxSet image, a
// collage or the Collections tile: the route, the image type and the stored
// path, or the name of the generated image. The card size and the empty field
// after the path stay from when the seed also named a size and a thumbhash, so
// the tags clients already hold keep verifying.
func imageTagSeed(routeID, imageType, rawPath string) string {
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" {
		return ""
	}
	return strings.Join([]string{
		strings.TrimSpace(routeID),
		strings.ToLower(strings.TrimSpace(imageType)),
		compatCardImageSize,
		rawPath,
		"",
	}, "\x00")
}

// personImageTagSeed is the signed-tag seed for a person headshot. Tags built
// from it are minted only in responses that already passed a visible-credit
// check, so a matching tag lets anonymous <img> requests (Jellyfin Web sends no
// auth on image GETs) load the photo without a session. The photo path and
// thumbhash change with the photo, so a replaced photo gets a new tag and the
// old one stops authorizing it.
func personImageTagSeed(routeID, photoPath, thumbhash string) string {
	normalize := func(v string) string {
		if v = strings.TrimSpace(v); v == "-" {
			return ""
		}
		return v
	}
	return strings.Join([]string{"person", strings.TrimSpace(routeID), "primary", normalize(photoPath), normalize(thumbhash)}, "\x00")
}

func personPrimaryImageTag(signer *imageTagSigner, routeID, photoPath, thumbhash string) string {
	return signer.Tag(personImageTagSeed(routeID, photoPath, thumbhash))
}

func tagValue(raw string) string {
	if raw == "" {
		return ""
	}
	sum := sha1.Sum([]byte(raw))
	return hex.EncodeToString(sum[:8])
}

func itemEtag(item upstreamListItem) string {
	return tagValue(strings.Join([]string{
		item.ContentID,
		item.Title,
		strconv.Itoa(item.Year),
		item.AirDate,
		firstNonEmpty(item.PosterPath, item.PosterURL),
		firstNonEmpty(item.BackdropPath, item.BackdropURL),
		item.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}, ":"))
}

func derefString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func detailMediaSourceDTO(sourceID, path string, version catalog.FileVersion, streams []mediaStreamDTO) mediaSourceDTO {
	return mediaSourceDTO{
		Protocol:                            "File",
		ID:                                  sourceID,
		Path:                                path,
		Type:                                "Default",
		Container:                           strings.ToLower(version.Container),
		Size:                                version.FileSize,
		Name:                                mediaSourceName(version),
		IsRemote:                            false,
		ETag:                                mediaSourceETag(version),
		RunTimeTicks:                        secondsToTicks(float64(version.Duration)),
		ReadAtNativeFramerate:               false,
		IgnoreDts:                           false,
		IgnoreIndex:                         false,
		GenPtsInput:                         false,
		SupportsTranscoding:                 true,
		SupportsDirectStream:                true,
		SupportsDirectPlay:                  true,
		IsInfiniteStream:                    false,
		UseMostCompatibleTranscodingProfile: false,
		RequiresOpening:                     false,
		RequiresClosing:                     false,
		RequiresLooping:                     false,
		SupportsProbing:                     true,
		VideoType:                           "VideoFile",
		HasSegments:                         false,
		Formats:                             []string{strings.ToLower(version.Container)},
		RequiredHTTPHeaders:                 map[string]string{},
		MediaAttachments:                    []map[string]any{},
		TranscodingSubProtocol:              compatStreamProtocolHTTP,
		Bitrate:                             version.Bitrate * 1000,
		DefaultAudioStreamIndex:             defaultAudioStreamIndex(version),
		DefaultSubtitleStreamIndex:          defaultSubtitleStreamIndex(version),
		MediaStreams:                        streams,
	}
}

// mediaSourceName names a version for a client's version picker: its edition,
// then its resolution, video codec and dynamic range ("Extended - 2160p HEVC
// HDR").
func mediaSourceName(version catalog.FileVersion) string {
	var quality []string
	for _, part := range []string{strings.TrimSpace(version.Resolution), strings.ToUpper(strings.TrimSpace(version.CodecVideo))} {
		if part != "" {
			quality = append(quality, part)
		}
	}
	if version.HDR {
		quality = append(quality, "HDR")
	}
	parts := make([]string, 0, 2)
	if edition := strings.TrimSpace(version.EditionRaw); edition != "" {
		parts = append(parts, edition)
	}
	if len(quality) > 0 {
		parts = append(parts, strings.Join(quality, " "))
	}
	return strings.Join(parts, " - ")
}

// Compat viewers cannot see storage paths or filenames. Clients such as Plezy
// display the last path component, so give episodes a catalog name and keep
// the file ID in the directory to distinguish versions.
func (item *upstreamItemDetail) mediaPath(version catalog.FileVersion) string {
	if version.FileID <= 0 {
		return ""
	}
	name := strconv.Itoa(version.FileID)
	if item.Type == compatEpisodeType {
		var parts []string
		if series := strings.TrimSpace(item.SeriesTitle); series != "" {
			parts = append(parts, series)
		}
		if item.SeasonNumber != nil && item.EpisodeNumber != nil {
			parts = append(parts, fmt.Sprintf("S%02dE%02d", *item.SeasonNumber, *item.EpisodeNumber))
		}
		if title := strings.TrimSpace(item.Title); title != "" {
			parts = append(parts, title)
		}
		label := strings.Map(func(r rune) rune {
			if unicode.IsControl(r) || strings.ContainsRune(`/\:"<>|?*`, r) {
				return '_'
			}
			return r
		}, strings.Join(parts, " - "))
		if label = strings.Trim(label, " ."); label != "" {
			name += "/" + label
		}
	}
	if ext := strings.ToLower(strings.TrimSpace(version.Container)); ext != "" {
		name += "." + ext
	}
	return "/silo/" + name
}

func formatCompatTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339)
}

func syntheticPremiereDate(year int) string {
	if year <= 0 {
		return ""
	}
	return time.Date(year, time.January, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
}

func ensureRFC3339(value string) string {
	if strings.Contains(value, "T") {
		return value
	}
	t, err := time.Parse("2006-01-02", value)
	if err != nil {
		return value
	}
	return t.UTC().Format(time.RFC3339)
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// compatTrickplay is Jellyfin's Trickplay member: for each media source with
// published seek-bar previews, its one width. Nil when no version has any.
func (m *mapper) compatTrickplay(versions []catalog.FileVersion) map[string]map[string]trickplayInfoDTO {
	var out map[string]map[string]trickplayInfoDTO
	for _, version := range versions {
		grid := version.Trickplay
		if grid == nil {
			continue
		}
		if out == nil {
			out = map[string]map[string]trickplayInfoDTO{}
		}
		sourceID := m.codec.EncodeIntID(EncodedIDMediaSource, int64(version.FileID))
		out[sourceID] = map[string]trickplayInfoDTO{strconv.Itoa(grid.Width): {
			Width: grid.Width, Height: grid.Height, TileWidth: grid.TileColumns, TileHeight: grid.TileRows,
			ThumbnailCount: grid.ThumbnailCount, Interval: grid.IntervalMS, Bandwidth: grid.Bandwidth,
		}}
	}
	return out
}

// applyExtraImageTags advertises a movie's or series' banner, thumb, clear art
// (Jellyfin's Art) and disc art in ImageTags, and its backdrops after the
// primary in BackdropImageTags, so BackdropImageTags[i] names
// /Items/{id}/Images/Backdrop/{i}. The tags are seeded by cached path, so they
// change with the image, not with each presigned URL. Jellyfin clients fall
// back to the backdrop for a thumb they are not offered.
func (m *mapper) applyExtraImageTags(dto *baseItemDTO, item upstreamListItem) {
	if item.Type != "movie" && item.Type != "series" {
		return
	}
	for _, art := range []struct{ imageType, path string }{
		{compatImageBanner, item.BannerPath},
		{compatImageThumb, item.ThumbPath},
		{compatImageArt, item.ClearArtPath},
		{compatImageDisc, item.DiscPath},
	} {
		if art.path == "" {
			continue
		}
		dto.ImageTags[art.imageType] = itemImageTag(m.imageTagSigner, item.ContentID, art.imageType, art.path)
	}
	// Without a primary there is no Backdrop/0, so the extra indexes would
	// name the wrong images.
	if len(dto.BackdropImageTags) == 0 {
		return
	}
	for i, path := range item.ExtraBackdropPaths {
		dto.BackdropImageTags = append(dto.BackdropImageTags,
			itemImageTag(m.imageTagSigner, item.ContentID, compatBackdropImageType+"/"+strconv.Itoa(i+1), path))
	}
}

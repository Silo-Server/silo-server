package apiv2

import (
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/ratingsources"
)

// The catalog card. CatalogItem is the one summary of a media item every
// listing surface answers with: library sections, collection listings, and
// (in their sections) the catalog-items and catalog-home operations. A
// surface that knows less leaves the optional members absent; none of them
// invents a member of its own.

// CatalogItem is a media item as a browsing card shows it.
type CatalogItem struct {
	ContentID              string                     `json:"content_id" doc:"Deterministic catalog identifier" example:"movie:heat-1995"`
	PlayContentID          string                     `json:"play_content_id,omitempty" doc:"The item to play when the card is a series, season or book: an episode, or the audiobook or ebook edition the profile used last, else the one the book's text is from. Absent when the item plays itself, and on a book without a file the viewer may have"`
	Type                   string                     `json:"type" doc:"movie, series, season, episode, book, audiobook, ebook, podcast, podcast_episode" example:"movie"`
	Title                  string                     `json:"title" example:"Heat"`
	SeriesID               string                     `json:"series_id,omitempty" doc:"Owning series of an episode or season"`
	SeriesTitle            string                     `json:"series_title,omitempty"`
	SeasonNumber           *int                       `json:"season_number,omitempty"`
	EpisodeNumber          *int                       `json:"episode_number,omitempty"`
	AirDate                *string                    `json:"air_date,omitempty" format:"date" doc:"An episode's air date, YYYY-MM-DD. An episode card carries it when episode_labels is air_date"`
	EpisodeLabels          string                     `json:"episode_labels,omitempty" enum:"air_date" doc:"How to label the episodes of this series, or of the series an episode belongs to; a season's detail carries its series' value, a season card does not. air_date: the numbers are synthetic (a sports league numbered S2026E296), so show the episode's air date where the season and episode numbers would go; the numbers still order episodes. Absent, or a value the client does not know: show the numbers" example:"air_date"`
	Year                   int                        `json:"year,omitempty" example:"1995"`
	Runtime                int                        `json:"runtime,omitempty" doc:"Minutes" example:"170"`
	Genres                 []string                   `json:"genres" doc:"Empty, never null"`
	Studios                []string                   `json:"studios,omitempty"`
	Networks               []string                   `json:"networks,omitempty"`
	ContentRating          string                     `json:"content_rating,omitempty" example:"R"`
	AdvisoryAge            *int                       `json:"advisory_age,omitempty" doc:"Recommended minimum viewer age from an advisory service. A profile with max_advisory_age hides titles whose advisory age is above it; the age never changes the content-rating ceiling" example:"13"`
	AdvisorySource         string                     `json:"advisory_source,omitempty" doc:"Who recommended advisory_age" enum:"commonsense,mdblist" example:"commonsense"`
	Status                 string                     `json:"status" doc:"Metadata match state of the item" example:"matched"`
	ShowStatus             string                     `json:"show_status,omitempty" doc:"Airing state of a series"`
	RatingIMDB             *float64                   `json:"rating_imdb,omitempty"`
	RatingTMDB             *float64                   `json:"rating_tmdb,omitempty"`
	RatingRTCritic         *int                       `json:"rating_rt_critic,omitempty" doc:"Rotten Tomatoes critic score, 0-100. Absent unless an administrator shows rt_critic (see getRatingsCapability); a viewer who curates the item's metadata gets it on item detail regardless"`
	RatingRTAudience       *int                       `json:"rating_rt_audience,omitempty" doc:"Rotten Tomatoes audience score, 0-100. Absent unless an administrator shows rt_audience (see getRatingsCapability); a viewer who curates the item's metadata gets it on item detail regardless"`
	ImdbID                 string                     `json:"imdb_id,omitempty" doc:"The item's IMDb ID, the one item detail shows. On movie and series cards in catalog browse, collection, favorites, and history listings, and on item detail, when the item has one; Home and library section cards and episode cards leave it absent" example:"tt0113277"`
	TmdbID                 string                     `json:"tmdb_id,omitempty" doc:"The item's TMDB ID, the one item detail shows. Present where imdb_id is" example:"949"`
	TvdbID                 string                     `json:"tvdb_id,omitempty" doc:"The item's TVDB ID, the one item detail shows. Present where imdb_id is" example:"81189"`
	OriginalLanguage       string                     `json:"original_language,omitempty" doc:"Original language, normally an ISO 639-1 code (ISO 639-3 when none exists, such as fil); provider codes such as TMDB's xx pass through, and audiobook and ebook items can carry the file's raw tag" example:"en"`
	Overview               string                     `json:"overview,omitempty"`
	ReleaseDate            *string                    `json:"release_date,omitempty" format:"date" doc:"Calendar date, YYYY-MM-DD" example:"1995-12-15"`
	LastAirDate            *string                    `json:"last_air_date,omitempty" format:"date" doc:"Calendar date, YYYY-MM-DD"`
	AddedAt                *Instant                   `json:"added_at,omitempty"`
	PositionSeconds        *float64                   `json:"position_seconds,omitempty" doc:"The profile's resume position, in seconds. On a Continue Watching card, and on a catalog browse or box set card for a title the profile has started and not finished (absent while user_state.played is true). Shuffle cards include it for unfinished episodes only when both position_seconds and duration_seconds are positive. Other listings leave it absent. A book carries it when the edition its card describes is an audiobook. Series, seasons, and ebooks never carry it on a browse card"`
	DurationSeconds        *float64                   `json:"duration_seconds,omitempty" doc:"The length position_seconds is measured against, in seconds, as the progress record holds it. Present with position_seconds; a card draws its progress bar and time left from the pair"`
	ProgressUpdatedAt      *Instant                   `json:"progress_updated_at,omitempty"`
	PosterIsEpisodeStill   *bool                      `json:"poster_is_episode_still,omitempty" doc:"Whether poster_url is an episode still. False for series or season artwork; absent when provenance is unavailable."`
	BackdropIsEpisodeStill *bool                      `json:"backdrop_is_episode_still,omitempty" doc:"Whether backdrop_url is an episode still. False for series artwork; absent when provenance is unavailable."`
	PosterURL              string                     `json:"poster_url,omitempty" format:"uri-reference" doc:"Presigned, short-lived"`
	PosterThumbhash        string                     `json:"poster_thumbhash,omitempty"`
	BackdropURL            string                     `json:"backdrop_url,omitempty" format:"uri-reference" doc:"Presigned, short-lived"`
	BackdropThumbhash      string                     `json:"backdrop_thumbhash,omitempty"`
	LogoURL                string                     `json:"logo_url,omitempty" format:"uri-reference" doc:"Presigned, short-lived"`
	MangaChapterCount      *int                       `json:"manga_chapter_count,omitempty"`
	MangaVolumeCount       *int                       `json:"manga_volume_count,omitempty"`
	OverlaySummary         *CatalogItemOverlay        `json:"overlay_summary,omitempty" doc:"Technical badges of the best file"`
	Availability           *CatalogAvailability       `json:"availability,omitempty" doc:"On a series, complete seasons out of seasons that have aired. On a season, episodes in the library out of the episodes the season lists. Sent only while the acting profile's poster badges are on and include the availability badge. Absent for other types, for specials, and when episode metadata is incomplete."`
	CustomOverlays         []CatalogItemCustomOverlay `json:"custom_overlays,omitempty" doc:"Server-defined custom badges matching this card; definitions live in getOverlayConfig"`
	Badges                 []string                   `json:"badges,omitempty" doc:"Section-specific badges (new, returning, …)"`
	ItemSource             string                     `json:"item_source,omitempty" doc:"On a continue-watching card: in_progress or next_up"`
	SortMetrics            *CatalogItemSortMetrics    `json:"sort_metrics,omitempty" doc:"The values the listing was sorted by. A book's are of its editions that the viewer may see: the longest one's runtime_minutes, the highest bitrate_kbps, and progress_ratio in the one used last. play_count and viewed_at are of every edition the profile finished"`
	UserState              *CatalogItemUserState      `json:"user_state,omitempty" doc:"The viewer's flags; absent without a profile"`
	UpcomingEvent          *CatalogItemUpcomingEvent  `json:"upcoming_event,omitempty"`
	// PendingTranslationLanguage and MachineTranslatedFields are set on
	// detail documents, the cards built from them, and section cards; other
	// listings leave them absent.
	PendingTranslationLanguage string              `json:"pending_translation_language,omitempty" doc:"The language (BCP 47 tag, such as en or pt-BR) this profile reads here when the descriptions this item's page shows are not available in it yet. That is the profile's metadata language after its per-language exceptions, or, when it sets none, the library's for a library's rows or a detail opened in that library. It is pending for the item's own overview, or for a season its overview or any of its episodes' overviews. Echo it to translateCatalogItemDescription to translate on view. Set only on item details, the cards built from them (shuffles, the Watch Together picker), and Home and library section cards; other listings never carry it, so its absence there says nothing about the language."`
	MachineTranslatedFields    []string            `json:"machine_translated_fields,omitempty" enum:"overview,tagline" doc:"Localized fields whose text was machine-translated by AI rather than supplied by a metadata provider or a person; absent when none were. Set only on item details, the cards built from them (shuffles, the Watch Together picker), and Home and library section cards. A card shows no tagline, so a card's overview label depends on overview alone."`
	WorkID                     string              `json:"work_id,omitempty" doc:"The work (book) an audiobook or ebook edition belongs to"`
	WorkTitle                  string              `json:"work_title,omitempty"`
	Book                       *CatalogItemBook    `json:"book,omitempty" doc:"On a book's card: its formats and the edition its play button opens. Absent for other types, and when the listing does not describe books"`
	WorkFormats                []CatalogWorkFormat `json:"work_formats,omitempty" doc:"Sibling editions of the same work"`
	Authors                    []string            `json:"authors,omitempty" maxItems:"3" doc:"On the card of a book, audiobook or ebook in a catalog browse listing: up to three author names in credit order, the names the book's detail page lists under authors. Absent for other types, on other listings, and when the book credits no author" example:"[\"Frank Herbert\"]"`
	// An episode card's parent artwork, so a client can draw a hero from the
	// series backdrop without fetching the episode's detail. There is no
	// season backdrop member; Continue Watching and Next Up rows carry it as
	// backdrop_url (withResumeEpisodeBackdrop).
	SeriesPosterURL         string `json:"series_poster_url,omitempty" format:"uri-reference" doc:"On an episode card: the series poster, at poster_url's size. Presigned, short-lived; absent when the series has none or the surface does not load it"`
	SeriesPosterThumbhash   string `json:"series_poster_thumbhash,omitempty" doc:"On an episode card: the series poster's ThumbHash"`
	SeriesBackdropURL       string `json:"series_backdrop_url,omitempty" format:"uri-reference" doc:"On an episode card: the series backdrop, at backdrop_url's size. Unlike backdrop_url it is never the episode still. Presigned, short-lived; absent when the series has none or the surface does not load it"`
	SeriesBackdropThumbhash string `json:"series_backdrop_thumbhash,omitempty" doc:"On an episode card: the series backdrop's ThumbHash"`
	SeasonPosterURL         string `json:"season_poster_url,omitempty" format:"uri-reference" doc:"On an episode card: the season poster, at poster_url's size. Presigned, short-lived; absent when the season has none or the surface does not load it"`
	SeasonPosterThumbhash   string `json:"season_poster_thumbhash,omitempty" doc:"On an episode card: the season poster's ThumbHash"`
}

// CatalogAvailability is the poster fraction for a series or season.
type CatalogAvailability struct {
	Have  int `json:"have" doc:"Complete seasons, or episodes in the library" example:"2"`
	Total int `json:"total" doc:"Seasons that have aired, or known episodes" example:"3"`
}

// CatalogItemOverlay is the technical summary a card overlays.
type CatalogItemOverlay struct {
	Resolution    string `json:"resolution,omitempty" example:"4K"`
	HDR           string `json:"hdr,omitempty" example:"Dolby Vision"`
	Audio         string `json:"audio,omitempty" example:"TrueHD"`
	AudioChannels string `json:"audio_channels,omitempty" example:"7.1"`
	VideoCodec    string `json:"video_codec,omitempty" example:"H.265"`
	Container     string `json:"container,omitempty" example:"MKV"`
	AspectRatio   string `json:"aspect_ratio,omitempty" example:"2.39:1"`
	ReleaseType   string `json:"release_type,omitempty"`
	Edition       string `json:"edition,omitempty" example:"Director's Cut"`
	MultiAudio    bool   `json:"multi_audio,omitempty" doc:"Two or more audio languages"`
	MultiSub      bool   `json:"multi_sub,omitempty" doc:"At least one subtitle track"`
}

// CatalogItemCustomOverlay is one server-defined custom overlay match carried
// on a card. Shared label, image, value-image map, accent, and default position
// live once in getOverlayConfig.custom_overlays.
type CatalogItemCustomOverlay struct {
	ID    string `json:"id" doc:"Custom overlay identifier (custom:<slug>)" example:"custom:imdb-top-250"`
	Value string `json:"value,omitempty" doc:"Optional item-specific label override or value key" example:"Best Picture"`
	Rank  *int   `json:"rank,omitempty" doc:"Optional 1-based rank for ranked rule, collection, or explicit overlays" example:"14"`
}

// CatalogItemUserState is the viewer's flags on an item.
type CatalogItemUserState struct {
	Played        bool `json:"played" example:"false"`
	IsFavorite    bool `json:"is_favorite" example:"false"`
	InWatchlist   bool `json:"in_watchlist" example:"false"`
	NotInterested bool `json:"not_interested" doc:"The profile marked the movie or series Not interested: recommendations leave it out and rank similar titles lower" example:"false"`
	WatchedCount  *int `json:"watched_count,omitempty" doc:"Episodes the profile has watched; present on a series or season the profile has not finished" example:"4"`
	UnplayedCount *int `json:"unplayed_count,omitempty" doc:"Available episodes the profile has not watched; present on a series or season the profile has not finished" example:"6"`
}

// CatalogItemUpcomingEvent is the next airing a card announces.
type CatalogItemUpcomingEvent struct {
	Type          string   `json:"type" doc:"premiere, episode, finale, …" example:"episode"`
	AirDate       string   `json:"air_date" format:"date" doc:"Calendar date, YYYY-MM-DD" example:"2026-01-09"`
	AirTime       *string  `json:"air_time,omitempty" doc:"Local wall-clock time, HH:MM"`
	EpisodeTitle  *string  `json:"episode_title,omitempty"`
	SeasonNumber  *int     `json:"season_number,omitempty"`
	EpisodeNumber *int     `json:"episode_number,omitempty"`
	Badges        []string `json:"badges" doc:"The calendar event's badges: series_premiere, season_premiere, finale; on a movie, digital or physical. Empty, never null"`
}

// CatalogItemSortMetrics is what a sorted listing sorted on.
type CatalogItemSortMetrics struct {
	ReleaseDate    *string  `json:"release_date,omitempty" format:"date" doc:"Calendar date, YYYY-MM-DD"`
	RuntimeMinutes *int     `json:"runtime_minutes,omitempty"`
	Resolution     string   `json:"resolution,omitempty"`
	BitrateKbps    *int     `json:"bitrate_kbps,omitempty"`
	ProgressRatio  *float64 `json:"progress_ratio,omitempty"`
	ViewedAt       string   `json:"viewed_at,omitempty" doc:"As the progress store recorded it"`
	PlayCount      *int     `json:"play_count,omitempty"`
	Author         string   `json:"author,omitempty"`
	Narrator       string   `json:"narrator,omitempty"`
	SeriesName     string   `json:"series_name,omitempty"`
}

// CatalogWorkFormat is one edition of a work.
type CatalogWorkFormat struct {
	Type      string `json:"type" example:"audiobook"`
	ContentID string `json:"content_id" example:"audiobook:dune"`
	LibraryID ID     `json:"library_id,omitempty" doc:"Absent when the edition is not in a library"`
}

func catalogAvailabilityOf(a *catalogpkg.Availability) *CatalogAvailability {
	if a == nil || a.Total <= 0 {
		return nil
	}
	return &CatalogAvailability{Have: a.Have, Total: a.Total}
}

func catalogOverlayOf(o *models.OverlaySummary) *CatalogItemOverlay {
	if o == nil {
		return nil
	}
	return &CatalogItemOverlay{Resolution: o.Resolution, HDR: o.HDR, Audio: o.Audio, AudioChannels: o.AudioChannels, VideoCodec: o.VideoCodec,
		Container: o.Container, AspectRatio: o.AspectRatio, ReleaseType: o.ReleaseType, Edition: o.Edition, MultiAudio: o.MultiAudio, MultiSub: o.MultiSub}
}

func catalogUserStateOf(s *handlers.ItemUserStateView) *CatalogItemUserState {
	if s == nil {
		return nil
	}
	return &CatalogItemUserState{Played: s.Played, IsFavorite: s.IsFavorite, InWatchlist: s.InWatchlist, NotInterested: s.NotInterested, WatchedCount: s.WatchedCount, UnplayedCount: s.UnplayedCount}
}

// instantOfRFC3339 parses a stored RFC 3339 stamp; an unparseable one is
// absent rather than a broken member.
func instantOfRFC3339(s *string) *Instant {
	if s == nil {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, *s)
	if err != nil {
		return nil
	}
	i := NewInstant(t)
	return &i
}

// calendarDate passes a stored date through when it is a YYYY-MM-DD calendar
// date, and a date-time as its date. first_air_date is free text, and provider
// dates are copied as fetched, so anything else is absent rather than a value
// format: date refuses.
func calendarDate(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > len(time.DateOnly) && (s[len(time.DateOnly)] == 'T' || s[len(time.DateOnly)] == ' ') {
		s = s[:len(time.DateOnly)]
	}
	if _, err := time.Parse(time.DateOnly, s); err != nil {
		return ""
	}
	return s
}

// calendarDatePtr is calendarDate for an optional member.
func calendarDatePtr(s *string) *string {
	if s == nil {
		return nil
	}
	return datePtr(calendarDate(*s))
}

// catalogItemOfSection renders a section card.
func catalogItemOfSection(v handlers.SectionItemView, sel ratingsources.Selection) CatalogItem {
	item := CatalogItem{
		ContentID: v.ContentID, PlayContentID: v.PlayContentID, Type: v.Type, Title: v.Title,
		SeriesID: v.SeriesID, SeriesTitle: v.SeriesTitle, SeasonNumber: v.SeasonNumber, EpisodeNumber: v.EpisodeNumber,
		Year: v.Year, Runtime: v.Runtime, Genres: NonNil(v.Genres), Studios: v.Studios, Networks: v.Networks,
		ContentRating: v.ContentRating, AdvisoryAge: v.AdvisoryAge, AdvisorySource: v.AdvisorySource,
		Status: v.Status, ShowStatus: v.ShowStatus, EpisodeLabels: v.EpisodeLabels, AirDate: datePtr(calendarDate(v.AirDate)),
		RatingIMDB: v.RatingIMDB, RatingTMDB: v.RatingTMDB, RatingRTCritic: v.RatingRTCritic, RatingRTAudience: v.RatingRTAudience,
		OriginalLanguage: v.OriginalLanguage, Overview: v.Overview, ReleaseDate: calendarDatePtr(v.ReleaseDate), LastAirDate: calendarDatePtr(v.LastAirDate),
		PositionSeconds: v.PositionSeconds, DurationSeconds: v.DurationSeconds, ProgressUpdatedAt: instantOfRFC3339(v.ProgressUpdatedAt),
		PosterIsEpisodeStill: v.PosterIsEpisodeStill, BackdropIsEpisodeStill: v.BackdropIsEpisodeStill,
		PosterURL: v.PosterURL, PosterThumbhash: v.PosterThumbhash, BackdropURL: v.BackdropURL, BackdropThumbhash: v.BackdropThumbhash, LogoURL: v.LogoURL,
		SeriesPosterURL: v.ParentArtwork.SeriesPosterURL, SeriesPosterThumbhash: v.ParentArtwork.SeriesPosterThumbhash,
		SeriesBackdropURL: v.ParentArtwork.SeriesBackdropURL, SeriesBackdropThumbhash: v.ParentArtwork.SeriesBackdropThumbhash,
		SeasonPosterURL: v.ParentArtwork.SeasonPosterURL, SeasonPosterThumbhash: v.ParentArtwork.SeasonPosterThumbhash,
		OverlaySummary: catalogOverlayOf(v.OverlaySummary), Availability: catalogAvailabilityOf(v.Availability), Badges: v.Badges, ItemSource: v.ItemSource, UserState: catalogUserStateOf(v.UserState),
		PendingTranslationLanguage: v.PendingTranslationLanguage, MachineTranslatedFields: v.MachineTranslatedFields,
		WorkID: v.WorkID, Book: catalogItemBookOf(v.Book),
	}
	if e := v.UpcomingEvent; e != nil {
		item.UpcomingEvent = &CatalogItemUpcomingEvent{Type: e.Type, AirDate: e.AirDate, AirTime: e.AirTime, EpisodeTitle: e.EpisodeTitle,
			SeasonNumber: e.SeasonNumber, EpisodeNumber: e.EpisodeNumber, Badges: NonNil(e.Badges)}
	}
	if item.RatingTMDB == nil {
		item.RatingTMDB = v.EpisodeRatingTMDB
	}
	return withShownRatings(item, sel)
}

// withResumeEpisodeBackdrop gives an episode card in a Continue Watching or
// Next Up row the season backdrop, else the series backdrop, in place of the
// episode still. A card with neither keeps the backdrop its section chose.
// Frozen /api/v1 keeps the still.
func withResumeEpisodeBackdrop(item *CatalogItem, v handlers.SectionItemView) {
	if v.Type != themeOwnerEpisode {
		return
	}
	p := v.ParentArtwork
	switch {
	case p.SeasonBackdropURL != "":
		item.BackdropURL, item.BackdropThumbhash = p.SeasonBackdropURL, p.SeasonBackdropThumbhash
	case p.SeriesBackdropURL != "":
		item.BackdropURL, item.BackdropThumbhash = p.SeriesBackdropURL, p.SeriesBackdropThumbhash
	default:
		return
	}
	item.BackdropIsEpisodeStill = new(false)
}

// catalogItemOfListing renders a listing (collection, browse) card.
func catalogItemOfListing(v handlers.CollectionItemView, sel ratingsources.Selection) CatalogItem {
	item := CatalogItem{
		ContentID: v.ContentID, PlayContentID: v.PlayContentID, Type: v.Type, Title: v.Title,
		SeriesID: v.SeriesID, SeriesTitle: v.SeriesTitle, SeasonNumber: v.SeasonNumber, EpisodeNumber: v.EpisodeNumber,
		Year: v.Year, Runtime: v.Runtime, Genres: NonNil(v.Genres), Studios: v.Studios, Networks: v.Networks,
		ContentRating: v.ContentRating, AdvisoryAge: v.AdvisoryAge, AdvisorySource: v.AdvisorySource,
		Status: v.Status, ShowStatus: v.ShowStatus, EpisodeLabels: v.EpisodeLabels, AirDate: datePtr(calendarDate(v.AirDate)),
		RatingIMDB: v.RatingIMDB, RatingTMDB: v.RatingTMDB, RatingRTCritic: v.RatingRTCritic, RatingRTAudience: v.RatingRTAudience,
		ImdbID: v.ImdbID, TmdbID: v.TmdbID, TvdbID: v.TvdbID,
		OriginalLanguage: v.OriginalLanguage, Overview: v.Overview, ReleaseDate: calendarDatePtr(v.ReleaseDate), LastAirDate: calendarDatePtr(v.LastAirDate), AddedAt: instantPtr(v.AddedAt),
		PosterIsEpisodeStill: v.PosterIsEpisodeStill, BackdropIsEpisodeStill: v.BackdropIsEpisodeStill,
		PosterURL: v.PosterURL, PosterThumbhash: v.PosterThumbhash, BackdropURL: v.BackdropURL, BackdropThumbhash: v.BackdropThumbhash, LogoURL: v.LogoURL,
		SeriesPosterURL: v.ParentArtwork.SeriesPosterURL, SeriesPosterThumbhash: v.ParentArtwork.SeriesPosterThumbhash,
		SeriesBackdropURL: v.ParentArtwork.SeriesBackdropURL, SeriesBackdropThumbhash: v.ParentArtwork.SeriesBackdropThumbhash,
		SeasonPosterURL: v.ParentArtwork.SeasonPosterURL, SeasonPosterThumbhash: v.ParentArtwork.SeasonPosterThumbhash,
		MangaChapterCount: v.MangaChapterCount, MangaVolumeCount: v.MangaVolumeCount,
		OverlaySummary: catalogOverlayOf(v.OverlaySummary), Availability: catalogAvailabilityOf(v.Availability), UserState: catalogUserStateOf(v.UserState),
		WorkID: v.WorkID, WorkTitle: v.WorkTitle, Book: catalogItemBookOf(v.Book), Authors: v.Authors,
		PositionSeconds: v.PositionSeconds, DurationSeconds: v.DurationSeconds,
		ProgressUpdatedAt: instantOfRFC3339(v.ProgressUpdatedAt), ItemSource: v.ItemSource,
	}
	if m := v.SortMetrics; m != nil {
		metrics := CatalogItemSortMetrics{ReleaseDate: calendarDatePtr(m.ReleaseDate), RuntimeMinutes: m.RuntimeMinutes, Resolution: m.Resolution, BitrateKbps: m.BitrateKbps,
			ProgressRatio: m.ProgressRatio, ViewedAt: m.ViewedAt, PlayCount: m.PlayCount, Author: m.Author, Narrator: m.Narrator, SeriesName: m.SeriesName}
		// A release date calendarDate left out can leave nothing, which is
		// absent like a card the listing has no metric for.
		if metrics != (CatalogItemSortMetrics{}) {
			item.SortMetrics = &metrics
		}
	}
	for _, f := range v.WorkFormats {
		wf := CatalogWorkFormat{Type: f.Type, ContentID: f.ContentID}
		if f.LibraryID > 0 {
			wf.LibraryID = IDFromInt(int64(f.LibraryID))
		}
		item.WorkFormats = append(item.WorkFormats, wf)
	}
	return withShownRatings(item, sel)
}

// withShownRatings drops the card ratings an administrator has not turned on,
// so poster badges and every other card surface follow the same choice as
// title pages. IMDb and TMDB are always shown. Item detail applies it too,
// except for a viewer who curates the item's metadata (see
// catalogItemDetailOf).
func withShownRatings(item CatalogItem, sel ratingsources.Selection) CatalogItem {
	if !sel.Shows(models.RatingSourceRTCritic) {
		item.RatingRTCritic = nil
	}
	if !sel.Shows(models.RatingSourceRTAudience) {
		item.RatingRTAudience = nil
	}
	return item
}

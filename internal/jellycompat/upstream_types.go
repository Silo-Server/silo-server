package jellycompat

import (
	"fmt"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// upstream types represent the intermediate data model used between
// catalog/service layer and the Jellyfin DTO mapping layer.

type upstreamUserLibrary struct {
	ID         int    `json:"id"`
	Name       string `json:"name"`
	Type       string `json:"type"`
	PosterURL  string `json:"poster_url,omitempty"`
	PosterPath string `json:"-"`
	// RealtimeMonitoring is the library's own real-time monitoring switch.
	RealtimeMonitoring bool `json:"-"`
}

type upstreamListItem struct {
	ContentID        string                  `json:"content_id"`
	Type             string                  `json:"type"`
	Title            string                  `json:"title"`
	SortTitle        string                  `json:"sort_title,omitempty"`
	OriginalLanguage string                  `json:"original_language,omitempty"`
	Year             int                     `json:"year"`
	Genres           []string                `json:"genres"`
	ContentRating    string                  `json:"content_rating"`
	Status           string                  `json:"status"`
	RatingIMDB       *float64                `json:"rating_imdb"`
	RatingRTCritic   *int                    `json:"rating_rt_critic"`
	Overview         string                  `json:"overview"`
	PosterURL        string                  `json:"poster_url"`
	BackdropURL      string                  `json:"backdrop_url"`
	PosterPath       string                  `json:"-"`
	BackdropPath     string                  `json:"-"`
	LogoPath         string                  `json:"-"`
	StillPath        string                  `json:"-"`
	UpdatedAt        time.Time               `json:"-"`
	SeasonCount      *int                    `json:"season_count,omitempty"`
	SeriesID         string                  `json:"series_id,omitempty"`
	SeriesTitle      string                  `json:"series_title,omitempty"`
	SeasonNumber     *int                    `json:"season_number,omitempty"`
	EpisodeNumber    *int                    `json:"episode_number,omitempty"`
	EpisodeCount     *int                    `json:"episode_count,omitempty"`
	Runtime          int                     `json:"runtime,omitempty"`
	AirDate          string                  `json:"air_date,omitempty"`
	IsSpecials       bool                    `json:"is_specials,omitempty"`
	LogoURL          string                  `json:"logo_url,omitempty"`
	StillURL         string                  `json:"still_url,omitempty"`
	Studios          []string                `json:"studios,omitempty"`
	Countries        []string                `json:"countries,omitempty"`
	Tagline          string                  `json:"tagline,omitempty"`
	RatingTMDB       *float64                `json:"rating_tmdb,omitempty"`
	ImdbID           string                  `json:"imdb_id,omitempty"`
	TmdbID           string                  `json:"tmdb_id,omitempty"`
	TvdbID           string                  `json:"tvdb_id,omitempty"`
	UserData         *catalog.SeasonUserData `json:"user_data,omitempty"`
	// DurationSeconds is the probed duration of the backing media file, 0 when
	// unknown. Read-time only -- never persisted onto the item row, because one
	// item can have several versions of different lengths.
	DurationSeconds int `json:"-"`
	// HasMediaFiles reports whether at least one live media file backs this
	// item. nil means unknown (the producing query did not check); the mapper
	// then keeps the historical LocationType=FileSystem default.
	HasMediaFiles *bool `json:"-"`
	// Cached paths of the banner, thumb, clear art, disc art and the
	// backdrops after the primary. They decide which image tags an item
	// advertises and seed them.
	BannerPath         string   `json:"-"`
	ThumbPath          string   `json:"-"`
	ClearArtPath       string   `json:"-"`
	DiscPath           string   `json:"-"`
	ExtraBackdropPaths []string `json:"-"`
}

type upstreamBrowseResponse struct {
	Total   int                `json:"total"`
	HasMore bool               `json:"has_more"`
	Items   []upstreamListItem `json:"items"`
}

type upstreamItemDetail struct {
	ContentID        string                  `json:"content_id"`
	Type             string                  `json:"type"`
	Title            string                  `json:"title"`
	SortTitle        string                  `json:"sort_title,omitempty"`
	OriginalLanguage string                  `json:"original_language,omitempty"`
	OriginalTitle    string                  `json:"original_title"`
	Year             int                     `json:"year"`
	Overview         string                  `json:"overview"`
	Tagline          string                  `json:"tagline"`
	Runtime          int                     `json:"runtime"`
	ContentRating    string                  `json:"content_rating"`
	Genres           []string                `json:"genres"`
	RatingIMDB       *float64                `json:"rating_imdb"`
	RatingTMDB       *float64                `json:"rating_tmdb"`
	RatingRTCritic   *int                    `json:"rating_rt_critic"`
	ImdbID           string                  `json:"imdb_id,omitempty"`
	TmdbID           string                  `json:"tmdb_id,omitempty"`
	TvdbID           string                  `json:"tvdb_id,omitempty"`
	PosterURL        string                  `json:"poster_url"`
	BackdropURL      string                  `json:"backdrop_url"`
	LogoURL          string                  `json:"logo_url"`
	PosterPath       string                  `json:"-"`
	BackdropPath     string                  `json:"-"`
	LogoPath         string                  `json:"-"`
	BannerURL        string                  `json:"-"`
	ThumbURL         string                  `json:"-"`
	ClearArtURL      string                  `json:"-"`
	DiscURL          string                  `json:"-"`
	BackdropURLs     []string                `json:"-"` // every backdrop, BackdropURL first
	UpdatedAt        time.Time               `json:"-"`
	Studios          []string                `json:"studios"`
	Countries        []string                `json:"countries"`
	SeasonCount      *int                    `json:"season_count,omitempty"`
	SeriesID         string                  `json:"series_id,omitempty"`
	SeriesTitle      string                  `json:"series_title,omitempty"`
	SeasonNumber     *int                    `json:"season_number,omitempty"`
	EpisodeNumber    *int                    `json:"episode_number,omitempty"`
	EpisodeCount     *int                    `json:"episode_count,omitempty"`
	AirDate          *string                 `json:"air_date,omitempty"`
	IsSpecials       bool                    `json:"is_specials,omitempty"`
	UserData         *catalog.SeasonUserData `json:"user_data,omitempty"`
	Versions         []catalog.FileVersion   `json:"versions,omitempty"`
	Cast             []catalog.CastCredit    `json:"cast,omitempty"`
	Crew             []catalog.CrewCredit    `json:"crew,omitempty"`
	Videos           []catalog.ItemVideoInfo `json:"videos,omitempty"`
	Extras           []catalog.ItemExtraInfo `json:"extras,omitempty"`
	// DownloadFileID is the version a download that names none gets, when a
	// resumed part is listed before it. Zero means the first version. Resuming
	// moves with every play, and a download must not change files partway.
	DownloadFileID int `json:"-"`
	// Effective subtitle defaults for this viewer (profile, library and series
	// scopes). ModeSet is false when no scope stores a subtitle mode.
	SubtitleLanguage string `json:"-"`
	// SubtitleFallbackLanguage is tried when no track is in SubtitleLanguage.
	SubtitleFallbackLanguage string `json:"-"`
	SubtitleMode             string `json:"-"`
	SubtitleModeSet          bool   `json:"-"`
	ShowForcedSubtitles      bool   `json:"-"`
	// SubtitleTrackSignature is the track the viewer last picked for this
	// series, or nil.
	SubtitleTrackSignature *userstore.SubtitleTrackSignature `json:"-"`
	// Cached paths of the banner, thumb, clear art, disc art and the
	// backdrops after the primary; they seed the image tags.
	BannerPath         string   `json:"-"`
	ThumbPath          string   `json:"-"`
	ClearArtPath       string   `json:"-"`
	DiscPath           string   `json:"-"`
	ExtraBackdropPaths []string `json:"-"`
	// An episode's series artwork (its backdrop is BackdropPath) and its
	// stored season, without a signed poster. The season is nil when it has
	// none or it belongs to another series.
	SeriesPosterURL  string          `json:"-"`
	SeriesPosterPath string          `json:"-"`
	SeriesLogoPath   string          `json:"-"`
	SeriesThumbPath  string          `json:"-"`
	Season           *upstreamSeason `json:"-"`
}

type upstreamSeason struct {
	ContentID    string                  `json:"content_id"`
	SeasonNumber int                     `json:"season_number"`
	IsSpecials   bool                    `json:"is_specials,omitempty"`
	Title        string                  `json:"title"`
	Overview     string                  `json:"overview,omitempty"`
	AirDate      string                  `json:"air_date,omitempty"`
	EpisodeCount int                     `json:"episode_count"`
	PosterURL    string                  `json:"poster_url,omitempty"`
	PosterPath   string                  `json:"-"`
	UserData     *catalog.SeasonUserData `json:"user_data,omitempty"`
}

type upstreamEpisodeFile struct {
	FileID        int    `json:"file_id"`
	Resolution    string `json:"resolution,omitempty"`
	CodecVideo    string `json:"codec_video,omitempty"`
	HDR           bool   `json:"hdr"`
	AudioChannels int    `json:"audio_channels,omitempty"`
	Container     string `json:"container,omitempty"`
	FileSize      int64  `json:"file_size"`
}

type upstreamEpisode struct {
	ContentID     string                  `json:"content_id"`
	SeasonNumber  int                     `json:"season_number"`
	EpisodeNumber int                     `json:"episode_number"`
	Title         string                  `json:"title"`
	Overview      string                  `json:"overview,omitempty"`
	AirDate       string                  `json:"air_date,omitempty"`
	Runtime       int                     `json:"runtime"`
	StillURL      string                  `json:"still_url,omitempty"`
	StillPath     string                  `json:"-"`
	ImdbID        string                  `json:"imdb_id,omitempty"`
	TmdbID        string                  `json:"tmdb_id,omitempty"`
	TvdbID        string                  `json:"tvdb_id,omitempty"`
	UserData      *catalog.SeasonUserData `json:"user_data,omitempty"`
	Files         []upstreamEpisodeFile   `json:"files,omitempty"`
	SeriesID      string                  `json:"series_id,omitempty"`
	SeriesTitle   string                  `json:"series_title,omitempty"`
	SeasonID      string                  `json:"season_id,omitempty"`
	// DurationSeconds is the probed duration of the backing media file, 0 when
	// unknown. Read-time only -- never persisted onto the item row, because one
	// item can have several versions of different lengths.
	DurationSeconds int `json:"-"`
	// HasMediaFiles reports whether at least one live media file backs this
	// episode. nil means unknown; the mapper then keeps the historical
	// LocationType=FileSystem default.
	HasMediaFiles *bool `json:"-"`
}

type upstreamProgress struct {
	MediaItemID     string  `json:"media_item_id"`
	PositionSeconds float64 `json:"position_seconds"`
	DurationSeconds float64 `json:"duration_seconds"`
	Completed       bool    `json:"completed"`
	UpdatedAt       string  `json:"updated_at"`
	// LastFileID and FilePositionSeconds place a multipart item's position
	// inside the part last played (see userstore.WatchProgress).
	LastFileID          *int     `json:"last_file_id,omitempty"`
	FilePositionSeconds *float64 `json:"file_position_seconds,omitempty"`
}

type upstreamItemFiltersResponse struct {
	Genres            []string `json:"genres"`
	Studios           []string `json:"studios"`
	OfficialRatings   []string `json:"official_ratings"`
	Years             []int    `json:"years"`
	AudioLanguages    []string `json:"audio_languages"`
	SubtitleLanguages []string `json:"subtitle_languages"`
}

// upstreamProfile represents a user profile from the store.
type upstreamProfile struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Avatar string `json:"avatar"`
	HasPIN bool   `json:"has_pin"`
}

// HTTPError wraps a non-2xx response or service error with a status code.
type HTTPError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *HTTPError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("request failed with status %d", e.StatusCode)
}

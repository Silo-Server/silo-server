package requests

import "time"

type MediaType string

const (
	MediaTypeMovie  MediaType = "movie"
	MediaTypeSeries MediaType = "series"
	MediaTypeAll    MediaType = "all"
)

// Source is what created a request.
type Source string

const (
	// SourceDirect is the Request button, or any API create.
	SourceDirect Source = "direct"
	// SourceWatchlist is a watchlist add of a title not in the library.
	SourceWatchlist Source = "watchlist"
)

type Status string

const (
	StatusPending   Status = "pending"
	StatusApproved  Status = "approved"
	StatusQueued    Status = "queued"
	StatusCompleted Status = "completed"
)

type Outcome string

const (
	OutcomeActive    Outcome = "active"
	OutcomeDeclined  Outcome = "declined"
	OutcomeCancelled Outcome = "cancelled"
	OutcomeFailed    Outcome = "failed"
)

type Availability string

const (
	AvailabilityMissing   Availability = "missing"
	AvailabilityAvailable Availability = "available"
)

type LimitMode string

const (
	LimitModeInherit   LimitMode = "inherit"
	LimitModeCustom    LimitMode = "custom"
	LimitModeUnlimited LimitMode = "unlimited"
	LimitModeBlocked   LimitMode = "blocked"
)

type ApprovalMode string

const (
	ApprovalModeInherit ApprovalMode = "inherit"
	ApprovalModeManual  ApprovalMode = "manual"
	ApprovalModeAuto    ApprovalMode = "auto"
	ApprovalModeBlocked ApprovalMode = "blocked"
)

type Viewer struct {
	GrantedAppKeyID string `json:"-"`
	GrantedAppName  string `json:"-"`
	UserID          int
	ProfileID       string
	IsAdmin         bool
}

type Settings struct {
	Revision                  int64 `json:"-"`
	RequestsEnabled           bool  `json:"requests_enabled"`
	GlobalMaxRequests         int   `json:"global_max_requests"`
	GlobalWindowDays          int   `json:"global_window_days"`
	GlobalAutoApprovalEnabled bool  `json:"global_auto_approval_enabled"`
	// WatchlistRequests allows requests for watchlist additions.
	WatchlistRequests bool      `json:"-"`
	UpdatedAt         time.Time `json:"updated_at"`
}

type FeatureStatus struct {
	FollowSupported bool `json:"-"`
	RequestsEnabled bool `json:"requests_enabled"`
	// RatingRestrictionsEnforced advertises that discovery/search results are
	// filtered by the profile's max content rating and that over-ceiling
	// detail (404) and create (403) requests are rejected. Additive v1
	// capability field so clients can feature-detect instead of version-sniff.
	RatingRestrictionsEnforced bool `json:"rating_restrictions_enforced"`
	// MissingSeasonsRequestable reports whether a series already in the
	// library can be requested for its missing seasons (v2 only).
	MissingSeasonsRequestable bool `json:"-"`
	// WatchlistRequests reports that adding a title that is not in the
	// library to the viewer's watchlist also requests it: the server and
	// profile settings are on. The caller adds the account's permission
	// (v2 only).
	WatchlistRequests bool `json:"-"`
	// ProfileRequestsBlocked reports that the household manager blocked the
	// viewer's profile from requests, which also takes the watchlist's
	// titles outside the library away from it (v2 only).
	ProfileRequestsBlocked bool `json:"-"`
}

type UserLimit struct {
	Revision     int64        `json:"-"`
	UserID       int          `json:"user_id"`
	LimitMode    LimitMode    `json:"limit_mode"`
	MaxRequests  *int         `json:"max_requests,omitempty"`
	WindowDays   *int         `json:"window_days,omitempty"`
	ApprovalMode ApprovalMode `json:"approval_mode"`
	UpdatedAt    time.Time    `json:"updated_at"`
}

type EffectivePolicy struct {
	RequestsEnabled bool
	MaxRequests     int
	WindowDays      int
	Unlimited       bool
	Blocked         bool
	AutoApprove     bool
	Used            int
	Remaining       int
	WindowStart     time.Time
}

// Request is the compatibility view of a plugin record for /requests clients.
type Request struct {
	GrantedAppKeyID      string    `json:"-"`
	GrantedAppName       string    `json:"-"`
	ID                   string    `json:"id"`
	Provider             string    `json:"provider"`
	MediaType            MediaType `json:"media_type"`
	TMDBID               int       `json:"tmdb_id"`
	TVDBID               *int      `json:"tvdb_id,omitempty"`
	IMDbID               string    `json:"imdb_id,omitempty"`
	Title                string    `json:"title"`
	Year                 *int      `json:"year,omitempty"`
	Overview             string    `json:"overview,omitempty"`
	PosterPath           string    `json:"poster_path,omitempty"`
	BackdropPath         string    `json:"backdrop_path,omitempty"`
	Status               Status    `json:"status"`
	Outcome              Outcome   `json:"outcome"`
	RequestedByUserID    int       `json:"requested_by_user_id,omitempty"`
	RequestedByProfileID string    `json:"requested_by_profile_id,omitempty"`
	// OutcomeReason is why the request was declined or withdrawn, when a
	// reason was given. v2 only; the frozen v1 shape does not carry it.
	OutcomeReason string `json:"-"`
	// Source is what created the request. v2 only.
	Source           Source     `json:"-"`
	LibraryContentID string     `json:"library_content_id,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
	ApprovedAt       *time.Time `json:"approved_at,omitempty"`
	CompletedAt      *time.Time `json:"completed_at,omitempty"`
	// Seasons are the season numbers a series request asks for; empty means
	// the whole series. SeasonProgress is attached on reads: each requested
	// season's episode counts once the series is in the library.
	Seasons        []int            `json:"-"`
	SeasonProgress []SeasonProgress `json:"-"`
}

// State combines a record's status, outcome and library presence for older clients.
type State string

const (
	StatePending    State = "pending"
	StateApproved   State = "approved"
	StateProcessing State = "processing"
	// StatePartiallyAvailable: some of a season request's seasons are in the
	// library, not all.
	StatePartiallyAvailable State = "partially_available"
	StateAvailable          State = "available"
	StateDeclined           State = "declined"
	StateCancelled          State = "cancelled" //nolint:misspell // matches the outcome spelling
	StateFailed             State = "failed"
)

// State derives the request's user-facing state. A completed request is
// available once its title is in the library (LibraryContentID attached);
// until the scan finds it, it is still processing. A season request is
// available when every requested season is complete (SeasonProgress
// attached), and partially available while only some of their episodes are
// in.
func (r *Request) State() State {
	switch r.Outcome {
	case OutcomeDeclined:
		return StateDeclined
	case OutcomeCancelled:
		return StateCancelled
	case OutcomeFailed:
		return StateFailed
	}
	if r.Status == StatusPending {
		return StatePending
	}
	if len(r.SeasonProgress) > 0 {
		if seasonsDelivered(r.SeasonProgress, r.Status == StatusCompleted) {
			return StateAvailable
		}
		for _, p := range r.SeasonProgress {
			if p.Have > 0 {
				return StatePartiallyAvailable
			}
		}
	}
	switch r.Status {
	case StatusApproved:
		return StateApproved
	case StatusCompleted:
		if r.LibraryContentID != "" && len(r.Seasons) == 0 {
			return StateAvailable
		}
		return StateProcessing
	default:
		return StateProcessing
	}
}

type RequestState struct {
	Status      Status `json:"status,omitempty"`
	Requestable bool   `json:"requestable"`
	Reason      string `json:"reason,omitempty"`
	RequestID   string `json:"request_id,omitempty"`
	// Following includes the viewing profile’s own requests and any it follows.
	Following         bool `json:"-"`
	RequestedByViewer bool `json:"-"`
	// State is the active request's user-facing state (v2 only).
	State State `json:"-"`
}

type MediaResult struct {
	MediaType        MediaType    `json:"media_type"`
	TMDBID           int          `json:"tmdb_id"`
	Title            string       `json:"title"`
	Year             int          `json:"year,omitempty"`
	Overview         string       `json:"overview,omitempty"`
	PosterPath       string       `json:"poster_path,omitempty"`
	BackdropPath     string       `json:"backdrop_path,omitempty"`
	ReleaseDate      string       `json:"release_date,omitempty"`
	Popularity       float64      `json:"popularity,omitempty"`
	VoteAverage      float64      `json:"vote_average,omitempty"`
	Availability     Availability `json:"availability"`
	LibraryContentID string       `json:"library_content_id,omitempty"`
	Request          RequestState `json:"request"`
}

type MediaPage struct {
	Page         int           `json:"page"`
	TotalPages   int           `json:"total_pages"`
	TotalResults int           `json:"total_results"`
	Results      []MediaResult `json:"results"`
}

type MediaCastMember struct {
	Name        string `json:"name"`
	Character   string `json:"character,omitempty"`
	ProfilePath string `json:"profile_path,omitempty"`
	Order       int    `json:"order"`
}

type MediaDetail struct {
	MediaType           MediaType         `json:"media_type"`
	TMDBID              int               `json:"tmdb_id"`
	IMDbID              string            `json:"imdb_id,omitempty"`
	TVDBID              *int              `json:"tvdb_id,omitempty"`
	Title               string            `json:"title"`
	OriginalTitle       string            `json:"original_title,omitempty"`
	Tagline             string            `json:"tagline,omitempty"`
	Overview            string            `json:"overview,omitempty"`
	PosterPath          string            `json:"poster_path,omitempty"`
	BackdropPath        string            `json:"backdrop_path,omitempty"`
	ReleaseDate         string            `json:"release_date,omitempty"`
	Year                int               `json:"year,omitempty"`
	Runtime             int               `json:"runtime,omitempty"`
	Genres              []string          `json:"genres,omitempty"`
	VoteAverage         float64           `json:"vote_average,omitempty"`
	VoteCount           int               `json:"vote_count,omitempty"`
	Status              string            `json:"status,omitempty"`
	Homepage            string            `json:"homepage,omitempty"`
	ContentRating       string            `json:"content_rating,omitempty"`
	ProductionCompanies []string          `json:"production_companies,omitempty"`
	NumberOfSeasons     int               `json:"number_of_seasons,omitempty"`
	NumberOfEpisodes    int               `json:"number_of_episodes,omitempty"`
	FirstAirDate        string            `json:"first_air_date,omitempty"`
	LastAirDate         string            `json:"last_air_date,omitempty"`
	Networks            []string          `json:"networks,omitempty"`
	Cast                []MediaCastMember `json:"cast,omitempty"`
	Director            string            `json:"director,omitempty"`
	Creators            []string          `json:"creators,omitempty"`
	Recommendations     []MediaResult     `json:"recommendations,omitempty"`
	Availability        Availability      `json:"availability"`
	LibraryContentID    string            `json:"library_content_id,omitempty"`
	Request             RequestState      `json:"request"`
	// Seasons lists a series' regular seasons with their library
	// availability and whether the active request covers them.
	Seasons []RequestSeason `json:"-"`
}

type CreateRequestInput struct {
	MediaType    MediaType `json:"media_type"`
	TMDBID       int       `json:"tmdb_id"`
	TVDBID       *int      `json:"tvdb_id,omitempty"`
	IMDbID       string    `json:"imdb_id,omitempty"`
	Title        string    `json:"title"`
	Year         *int      `json:"year,omitempty"`
	Overview     string    `json:"overview,omitempty"`
	PosterPath   string    `json:"poster_path,omitempty"`
	BackdropPath string    `json:"backdrop_path,omitempty"`
	// Seasons are the season numbers a series request asks for; none means
	// the plugin's default selection.
	Seasons []int `json:"-"`
}

// RequestPageKey identifies the last emitted request in descending creation order.
type RequestPageKey struct {
	CreatedAt time.Time `json:"created_at"`
	ID        string    `json:"id"`
}

type ListFilter struct {
	Before  *RequestPageKey
	Status  Status
	Outcome Outcome
	// BuiltInOnly selects manual requests for clients that used the old system.
	BuiltInOnly bool
	Limit       int
}

type Integration struct {
	Revision            int64          `json:"-"`
	ID                  string         `json:"id"`
	Name                string         `json:"name"`
	Enabled             bool           `json:"enabled"`
	BaseURL             string         `json:"base_url"`
	APIKeyRef           string         `json:"-"`
	UpdatedAt           time.Time      `json:"updated_at"`
	CapabilityID        string         `json:"capability_id"`
	InstallationID      *int           `json:"installation_id,omitempty"`
	SupportedMediaTypes []string       `json:"supported_media_types"`
	PluginConfig        map[string]any `json:"plugin_config"`
}

// FollowTarget identifies a title to follow through its plugin records.
// A season card also names the local series whose match must still agree.
type FollowTarget struct {
	MediaType       MediaType
	TMDBID          int
	CatalogSeriesID string
	Season          *int
}

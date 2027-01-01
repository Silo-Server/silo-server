package tmdb

// paginatedResponse is a generic TMDB collection/list response.
type paginatedResponse[T any] struct {
	Page         int `json:"page"`
	TotalPages   int `json:"total_pages"`
	TotalResults int `json:"total_results"`
	Results      []T `json:"results"`
}

// MovieResult is a single movie from a TMDB collection endpoint.
type MovieResult struct {
	ID    int    `json:"id"`
	Title string `json:"title"`
}

// TVResult is a single TV show from a TMDB collection endpoint.
type TVResult struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// TrendingResult is a single item from the TMDB trending endpoint.
type TrendingResult struct {
	ID        int    `json:"id"`
	MediaType string `json:"media_type"`
	Title     string `json:"title"`
	Name      string `json:"name"`
}

// CollectionResult is a normalized item returned from a TMDB collection preset.
type CollectionResult struct {
	ID        int
	MediaType string
	Title     string
}

// MediaResult is a normalized TMDB movie or TV result for request search and
// discovery surfaces. MediaType is Silo-facing: "movie" or "series".
//
// PosterPath and BackdropPath are raw TMDB path fragments (e.g. "/abc.jpg").
// Callers must compose the full URL by prepending the TMDB image base
// (https://image.tmdb.org/t/p/{size}); the values are not browser-loadable
// on their own.
type MediaResult struct {
	ID           int
	MediaType    string
	Title        string
	Overview     string
	PosterPath   string
	BackdropPath string
	ReleaseDate  string
	Year         int
	Popularity   float64
	VoteAverage  float64
}

// MediaPage is a paginated TMDB search/discovery response normalized for the
// request system.
type MediaPage struct {
	Page         int
	TotalPages   int
	TotalResults int
	Results      []MediaResult
}

// DiscoverParams mirrors the TMDB `/discover/{movie,tv}` query parameters and
// is shaped to map 1:1 onto TMDBDiscoverSpec. Limit caps the total results
// the client paginates over.
type DiscoverParams struct {
	WithGenres       []int
	WithoutGenres    []int
	WithCompanies    []int
	WithNetworks     []int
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
	// WithKeywords, WithOriginCountry (ISO 3166-1 alpha-2) and
	// WithWatchProviders match any of their values. WatchRegion (ISO 3166-1
	// alpha-2) is where the watch providers stream; TMDB requires it with
	// them.
	WithKeywords       []int
	WithOriginCountry  []string
	WithWatchProviders []int
	WatchRegion        string
	Limit              int
}

// ExternalIDs holds cross-references used for matching collection entries.
type ExternalIDs struct {
	IMDbID string `json:"imdb_id"`
	TVDBID int    `json:"tvdb_id"`
}

// Collection is the decoded payload of TMDB's /collection/{id} endpoint.
// TMDB collections only contain movies (franchises, sagas), so each Part is
// implicitly a movie. The Parts slice preserves TMDB's ordering, which is
// curated and (for most franchises) chronological by release date.
type Collection struct {
	ID           int
	Name         string
	Overview     string
	PosterPath   string
	BackdropPath string
	Parts        []CollectionPart
}

// CollectionRef is the collection a movie belongs to, from the
// belongs_to_collection member of /movie/{id}.
type CollectionRef struct {
	ID   int
	Name string
}

// movieCollectionResponse is the slice of /movie/{id} a collection lookup
// reads.
type movieCollectionResponse struct {
	BelongsToCollection *struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	} `json:"belongs_to_collection"`
}

// CollectionPart is a single movie inside a TMDB collection.
type CollectionPart struct {
	ID          int
	MediaType   string // "movie" — TMDB collection endpoints only return movies
	Title       string
	ReleaseDate string
}

// collectionResponse is the wire format of /collection/{id}. Fields we don't
// use (original_name, etc.) are intentionally omitted.
type collectionResponse struct {
	ID           int                      `json:"id"`
	Name         string                   `json:"name"`
	Overview     string                   `json:"overview"`
	PosterPath   string                   `json:"poster_path"`
	BackdropPath string                   `json:"backdrop_path"`
	Parts        []collectionResponsePart `json:"parts"`
}

type collectionResponsePart struct {
	ID          int    `json:"id"`
	MediaType   string `json:"media_type"`
	Title       string `json:"title"`
	ReleaseDate string `json:"release_date"`
}

// listResponse is the wire format of one /list/{id} page. Unlike the
// discovery endpoints, a list pages its entries under "items".
type listResponse struct {
	Page       int                        `json:"page"`
	TotalPages int                        `json:"total_pages"`
	Items      []mediaMultiSearchResponse `json:"items"`
}

type mediaMovieResponse struct {
	ID           int     `json:"id"`
	Title        string  `json:"title"`
	Overview     string  `json:"overview"`
	PosterPath   string  `json:"poster_path"`
	BackdropPath string  `json:"backdrop_path"`
	ReleaseDate  string  `json:"release_date"`
	Popularity   float64 `json:"popularity"`
	VoteAverage  float64 `json:"vote_average"`
}

type mediaTVResponse struct {
	ID           int     `json:"id"`
	Name         string  `json:"name"`
	Overview     string  `json:"overview"`
	PosterPath   string  `json:"poster_path"`
	BackdropPath string  `json:"backdrop_path"`
	FirstAirDate string  `json:"first_air_date"`
	Popularity   float64 `json:"popularity"`
	VoteAverage  float64 `json:"vote_average"`
}

// findResponse is TMDB's /find/{external_id} payload. Only the movie and TV
// result lists matter here; people, episodes and seasons are ignored.
type findResponse struct {
	MovieResults []mediaMovieResponse `json:"movie_results"`
	TVResults    []mediaTVResponse    `json:"tv_results"`
}

type mediaMultiSearchResponse struct {
	ID           int     `json:"id"`
	MediaType    string  `json:"media_type"`
	Title        string  `json:"title"`
	Name         string  `json:"name"`
	Overview     string  `json:"overview"`
	PosterPath   string  `json:"poster_path"`
	BackdropPath string  `json:"backdrop_path"`
	ReleaseDate  string  `json:"release_date"`
	FirstAirDate string  `json:"first_air_date"`
	Popularity   float64 `json:"popularity"`
	VoteAverage  float64 `json:"vote_average"`
}

// asMovie and asTV read a mixed list or trending entry as the movie or show
// it is.
func (m mediaMultiSearchResponse) asMovie() mediaMovieResponse {
	return mediaMovieResponse{
		ID: m.ID, Title: m.Title, Overview: m.Overview, PosterPath: m.PosterPath, BackdropPath: m.BackdropPath,
		ReleaseDate: m.ReleaseDate, Popularity: m.Popularity, VoteAverage: m.VoteAverage,
	}
}

func (m mediaMultiSearchResponse) asTV() mediaTVResponse {
	return mediaTVResponse{
		ID: m.ID, Name: m.Name, Overview: m.Overview, PosterPath: m.PosterPath, BackdropPath: m.BackdropPath,
		FirstAirDate: m.FirstAirDate, Popularity: m.Popularity, VoteAverage: m.VoteAverage,
	}
}

type apiError struct {
	StatusMessage string `json:"status_message"`
	StatusCode    int    `json:"status_code"`
}

// MediaDetail is a normalized TMDB detail payload for the request system.
// MediaType is Silo-facing: "movie" or "series". Series-specific fields are
// zero-valued for movies and vice versa.
type MediaDetail struct {
	MediaType     string
	ID            int
	IMDbID        string
	TVDBID        int
	Title         string
	OriginalTitle string
	Tagline       string
	Overview      string
	PosterPath    string
	BackdropPath  string
	ReleaseDate   string
	Year          int
	Runtime       int
	Genres        []string
	VoteAverage   float64
	VoteCount     int
	// Popularity is TMDB's popularity score at fetch time.
	Popularity    float64
	Status        string
	Homepage      string
	ContentRating string
	// USCertification is the US rating alone (the one GetCertification
	// reports); ContentRating falls back to other countries for display.
	USCertification string
	// USContentRating is the US rating the TMDB metadata plugin stores as a
	// library title's content rating: for a movie the theatrical (release
	// type 3) certification, else the first US one; for a series the US
	// rating. "" when TMDB has no US rating. Unlike USCertification it does
	// not pick the strictest, so it is for matching library data, not for
	// enforcing a rating ceiling.
	USContentRating string
	// Certifications holds every country's certifications, keyed by ISO
	// 3166-1 code, for readers that fall back to a title's own country.
	Certifications      map[string][]string
	ProductionCompanies []string
	OriginalLanguage    string
	KeywordIDs          []int
	// Keywords holds the keyword names in TMDB's order, the same entries as
	// KeywordIDs. TMDB does not translate keywords.
	Keywords []string
	// GenreIDs, CompanyIDs (movies) and NetworkIDs (series) are TMDB's stable
	// identifiers for Genres, ProductionCompanies and Networks, whose names
	// follow the configured language. ProductionCompanies is filled for both
	// media types; CompanyIDs only for movies, the ones request routing reads.
	// OriginCountries holds ISO 3166-1 codes.
	GenreIDs        []int
	CompanyIDs      []int
	NetworkIDs      []int
	OriginCountries []string

	NumberOfSeasons  int
	NumberOfEpisodes int
	FirstAirDate     string
	LastAirDate      string
	Networks         []string
	// Seasons lists a series' seasons as TMDB knows them, specials (season
	// 0) included.
	Seasons []SeasonSummary

	Cast []MediaCastMember
	// Director is the first crew member with the job Director, of any
	// department.
	Director string
	// Directors and Writers list the credited crew the way the TMDB metadata
	// plugin records library people (models.PersonKindFromJob over the
	// Directing, Writing and Production departments): each name once, in
	// TMDB's crew order. For series they come from the show's credits, not
	// from Creators.
	Directors       []string
	Writers         []string
	Creators        []string
	Recommendations []MediaResult
	// Similar is TMDB's "similar" list for the title, in TMDB's order. Like
	// Recommendations it holds titles of the same media type.
	Similar []MediaResult
}

// MediaCastMember is a single cast member entry from a TMDB credits response,
// normalized for the request detail surface.
type MediaCastMember struct {
	Name        string
	Character   string
	ProfilePath string
	Order       int
}

// genreEntry / companyEntry / networkEntry / personEntry mirror small object
// shapes from the TMDB JSON. They're internal to the decode path.
// SeasonSummary is one season of a series.
type SeasonSummary struct {
	Number       int
	Name         string
	EpisodeCount int
	AirDate      string
	PosterPath   string
}

type seasonEntry struct {
	SeasonNumber int    `json:"season_number"`
	Name         string `json:"name"`
	EpisodeCount int    `json:"episode_count"`
	AirDate      string `json:"air_date"`
	PosterPath   string `json:"poster_path"`
}

type genreEntry struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type companyEntry struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type networkEntry struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type creditsResponse struct {
	Cast []castEntry `json:"cast"`
	Crew []crewEntry `json:"crew"`
}

type castEntry struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	Character   string `json:"character"`
	ProfilePath string `json:"profile_path"`
	Order       int    `json:"order"`
}

// aggregateCreditsResponse is a series' cast across every season
// (/tv/{id}/aggregate_credits). A person appears once, with each role they
// were credited for and how many episodes it covered.
type aggregateCreditsResponse struct {
	Cast []aggregateCastEntry `json:"cast"`
}

type aggregateCastEntry struct {
	ID                int    `json:"id"`
	Name              string `json:"name"`
	ProfilePath       string `json:"profile_path"`
	Order             int    `json:"order"`
	TotalEpisodeCount int    `json:"total_episode_count"`
	Roles             []struct {
		Character    string `json:"character"`
		EpisodeCount int    `json:"episode_count"`
	} `json:"roles"`
}

type crewEntry struct {
	ID         int    `json:"id"`
	Name       string `json:"name"`
	Job        string `json:"job"`
	Department string `json:"department"`
}

type personEntry struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// idEntry is a generic {id,name} TMDB object used for keyword lists.
type idEntry struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type recommendationsMovieResponse struct {
	Results []mediaMovieResponse `json:"results"`
}

type recommendationsTVResponse struct {
	Results []mediaTVResponse `json:"results"`
}

type releaseDatesResponse struct {
	Results []releaseDatesCountryEntry `json:"results"`
}

type releaseDatesCountryEntry struct {
	ISO3166      string             `json:"iso_3166_1"`
	ReleaseDates []releaseDateEntry `json:"release_dates"`
}

type releaseDateEntry struct {
	Certification string `json:"certification"`
	ReleaseDate   string `json:"release_date"`
	Type          int    `json:"type"`
}

type contentRatingsResponse struct {
	Results []contentRatingEntry `json:"results"`
}

type contentRatingEntry struct {
	ISO3166 string `json:"iso_3166_1"`
	Rating  string `json:"rating"`
}

type movieDetailResponse struct {
	ID               int    `json:"id"`
	IMDbID           string `json:"imdb_id"`
	Title            string `json:"title"`
	OriginalTitle    string `json:"original_title"`
	Tagline          string `json:"tagline"`
	Overview         string `json:"overview"`
	PosterPath       string `json:"poster_path"`
	BackdropPath     string `json:"backdrop_path"`
	ReleaseDate      string `json:"release_date"`
	Runtime          int    `json:"runtime"`
	OriginalLanguage string `json:"original_language"`
	Keywords         struct {
		Keywords []idEntry `json:"keywords"` // movies
		Results  []idEntry `json:"results"`  // tv
	} `json:"keywords"`
	Genres              []genreEntry                  `json:"genres"`
	OriginCountry       []string                      `json:"origin_country"`
	VoteAverage         float64                       `json:"vote_average"`
	VoteCount           int                           `json:"vote_count"`
	Popularity          float64                       `json:"popularity"`
	Status              string                        `json:"status"`
	Homepage            string                        `json:"homepage"`
	ProductionCompanies []companyEntry                `json:"production_companies"`
	Credits             *creditsResponse              `json:"credits"`
	ExternalIDs         *ExternalIDs                  `json:"external_ids"`
	Recommendations     *recommendationsMovieResponse `json:"recommendations"`
	Similar             *recommendationsMovieResponse `json:"similar"`
	ReleaseDates        *releaseDatesResponse         `json:"release_dates"`
}

type tvDetailResponse struct {
	ID               int    `json:"id"`
	Name             string `json:"name"`
	OriginalName     string `json:"original_name"`
	Tagline          string `json:"tagline"`
	Overview         string `json:"overview"`
	PosterPath       string `json:"poster_path"`
	BackdropPath     string `json:"backdrop_path"`
	FirstAirDate     string `json:"first_air_date"`
	LastAirDate      string `json:"last_air_date"`
	EpisodeRunTime   []int  `json:"episode_run_time"`
	NumberOfSeasons  int    `json:"number_of_seasons"`
	NumberOfEpisodes int    `json:"number_of_episodes"`
	OriginalLanguage string `json:"original_language"`
	Keywords         struct {
		Keywords []idEntry `json:"keywords"` // movies
		Results  []idEntry `json:"results"`  // tv
	} `json:"keywords"`
	Genres              []genreEntry               `json:"genres"`
	OriginCountry       []string                   `json:"origin_country"`
	VoteAverage         float64                    `json:"vote_average"`
	VoteCount           int                        `json:"vote_count"`
	Popularity          float64                    `json:"popularity"`
	Status              string                     `json:"status"`
	Homepage            string                     `json:"homepage"`
	Networks            []networkEntry             `json:"networks"`
	ProductionCompanies []companyEntry             `json:"production_companies"`
	Seasons             []seasonEntry              `json:"seasons"`
	CreatedBy           []personEntry              `json:"created_by"`
	Credits             *creditsResponse           `json:"credits"`
	ExternalIDs         *ExternalIDs               `json:"external_ids"`
	Recommendations     *recommendationsTVResponse `json:"recommendations"`
	Similar             *recommendationsTVResponse `json:"similar"`
	ContentRatings      *contentRatingsResponse    `json:"content_ratings"`
}

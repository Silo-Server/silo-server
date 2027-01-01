package tmdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/lang"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/models"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
	"golang.org/x/time/rate"
)

const (
	defaultBaseURL             = "https://api.themoviedb.org/3"
	projectAPIKey              = "4ef0d7355d9ffb5151e987764708ce96"
	maxRetries                 = 3
	maxResponseBody            = 1 << 20 // 1 MB
	maxCollectionPresetResults = maxPages * 20
	defaultResponseCacheTTL    = 2 * time.Hour
	// certificationCacheTTL is deliberately much longer than the shared
	// response TTL: a certification is assigned at release and effectively
	// never changes. The stale-window failure mode is safe — a title that
	// gains a cert stays hidden (fail-closed) for at most the TTL.
	certificationCacheTTL = 7 * 24 * time.Hour
	// sharedFetchTimeout bounds a shared (caller-detached) singleflight
	// fetch; see cachedCertification and GetMediaDetail.
	sharedFetchTimeout = 30 * time.Second
	// mediaDetailCacheTTL is deliberately short: a detail is large, so the
	// cache holds only the titles being looked at right now. It is long enough
	// that a title page polling a download's progress every 30 seconds, and
	// everyone else viewing the title, share one fetch.
	mediaDetailCacheTTL = 2 * time.Minute
)

// RequestsPerSecond is the budget for the TMDB requests Silo sends itself:
// for every node together when Redis is configured, per process otherwise.
const RequestsPerSecond = 40

// maxPages is TMDB's own ceiling on its paged feeds (trending, popular,
// discover): it answers no page past 500, at 20 results a page.
const maxPages = 500

// Client is an HTTP client for the TMDB collection preset API surface.
type Client struct {
	httpClient           *http.Client
	apiKey               string
	baseURL              string
	limiter              Limiter
	discoverSectionCache *cache.TTLCache[*MediaPage]
	discoverPageCache    *cache.TTLCache[*MediaPage]
	externalIDCache      *cache.TTLCache[*ExternalIDs]
	findCache            *cache.TTLCache[*[]MediaResult]
	seriesCastCache      *cache.TTLCache[*[]MediaCastMember]
	certificationCache   *cache.TTLCache[string]
	mediaDetailCache     *cache.TTLCache[*MediaDetail]
	cacheGroup           singleflight.Group
	flightsMu            sync.Mutex
	flights              map[string]*sharedFlight
	responseCacheTTL     time.Duration
}

// ErrNotFound is wrapped by errors for titles TMDB does not have (HTTP 404).
var ErrNotFound = errors.New("tmdb: not found")

// Limiter paces a client's requests: Wait returns once the next request may
// go, or with an error once ctx ends first. *rate.Limiter is one.
type Limiter interface {
	Wait(ctx context.Context) error
}

// NewClient creates a TMDB API client with the given API key and its own rate
// limit (requests per second). If apiKey is empty, Silo's public project API
// key is used.
func NewClient(apiKey string, rateLimit int) *Client {
	return NewClientWithLimiter(apiKey, rate.NewLimiter(rate.Limit(rateLimit), rateLimit))
}

// NewClientWithLimiter creates a TMDB API client whose requests wait on
// limiter, which other clients may share.
func NewClientWithLimiter(apiKey string, limiter Limiter) *Client {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		apiKey = projectAPIKey
	}
	return &Client{
		httpClient:           &http.Client{Timeout: 30 * time.Second},
		apiKey:               apiKey,
		baseURL:              defaultBaseURL,
		limiter:              limiter,
		discoverSectionCache: cache.NewTTLCache[*MediaPage](),
		discoverPageCache:    cache.NewTTLCache[*MediaPage](),
		externalIDCache:      cache.NewTTLCache[*ExternalIDs](),
		findCache:            cache.NewTTLCache[*[]MediaResult](),
		seriesCastCache:      cache.NewTTLCache[*[]MediaCastMember](),
		certificationCache:   cache.NewTTLCache[string](),
		mediaDetailCache:     cache.NewTTLCache[*MediaDetail](),
		responseCacheTTL:     defaultResponseCacheTTL,
	}
}

// SetBaseURL overrides the API base URL. Used for testing.
func (c *Client) SetBaseURL(url string) {
	c.baseURL = url
}

// Close releases background cache sweepers owned by the client.
func (c *Client) Close() {
	if c == nil {
		return
	}
	if c.discoverSectionCache != nil {
		c.discoverSectionCache.Close()
	}
	if c.discoverPageCache != nil {
		c.discoverPageCache.Close()
	}
	if c.externalIDCache != nil {
		c.externalIDCache.Close()
	}
	if c.findCache != nil {
		c.findCache.Close()
	}
	if c.seriesCastCache != nil {
		c.seriesCastCache.Close()
	}
	if c.certificationCache != nil {
		c.certificationCache.Close()
	}
	if c.mediaDetailCache != nil {
		c.mediaDetailCache.Close()
	}
}

// doGet executes a GET request against the TMDB API with rate limiting,
// exponential backoff on 5xx/429, and JSON decoding into dest. Every attempt
// waits on the limiter.
func (c *Client) doGet(ctx context.Context, path string, dest any) error {
	return c.doGetLimited(ctx, path, dest, maxResponseBody)
}

// maxAggregateCreditsBody is larger than maxResponseBody because a
// long-running series credits thousands of people across its run.
const maxAggregateCreditsBody = 16 << 20
const seriesCastTimeout = 5 * time.Second

// doGetLimited is doGet with its own cap on the response body.
func (c *Client) doGetLimited(ctx context.Context, path string, dest any, maxBody int64) error {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	reqURL := c.baseURL + path + sep + "api_key=" + url.QueryEscape(c.apiKey)

	for attempt := 0; attempt <= maxRetries; attempt++ {
		// A retry is another request against the same budget.
		if err := c.limiter.Wait(ctx); err != nil {
			return err
		}
		// reqURL carries the API key and a *url.Error prints the whole URL, so
		// these errors drop the query string before callers log or store them.
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if err != nil {
			return fmt.Errorf("tmdb: create request: %w", logredact.SanitizeURLError(err))
		}
		req.Header.Set("Accept", "application/json")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("tmdb: request failed: %w", logredact.SanitizeURLError(err))
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			resp.Body.Close()
			if attempt < maxRetries {
				backoff := retryAfterOrDefault(resp, attempt)
				select {
				case <-time.After(backoff):
				case <-ctx.Done():
					return ctx.Err()
				}
				continue
			}
			return fmt.Errorf("tmdb: rate limited after %d retries", maxRetries)
		}

		if resp.StatusCode >= 500 {
			resp.Body.Close()
			if attempt < maxRetries {
				backoff := time.Duration(1<<attempt) * time.Second
				select {
				case <-time.After(backoff):
				case <-ctx.Done():
					return ctx.Err()
				}
				continue
			}
			return fmt.Errorf("tmdb: server error %d after %d retries", resp.StatusCode, maxRetries)
		}

		if resp.StatusCode >= 400 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
			resp.Body.Close()
			// A 404 wraps ErrNotFound so callers can tell a missing title
			// from TMDB being unreachable.
			var notFound error
			if resp.StatusCode == http.StatusNotFound {
				notFound = ErrNotFound
			}
			var apiErr apiError
			if err := json.Unmarshal(body, &apiErr); err == nil && apiErr.StatusMessage != "" {
				return errors.Join(notFound, fmt.Errorf("tmdb: HTTP %d: %s", resp.StatusCode, apiErr.StatusMessage))
			}
			return errors.Join(notFound, fmt.Errorf("tmdb: HTTP %d", resp.StatusCode))
		}

		decodeErr := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(dest)
		resp.Body.Close()
		if decodeErr != nil {
			return fmt.Errorf("tmdb: decode response: %w", decodeErr)
		}
		return nil
	}
	return fmt.Errorf("tmdb: max retries exceeded")
}

// retryAfterOrDefault parses the Retry-After header (seconds) or falls back
// to exponential backoff.
func retryAfterOrDefault(resp *http.Response, attempt int) time.Duration {
	if val := resp.Header.Get("Retry-After"); val != "" {
		if secs, err := strconv.Atoi(val); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
	}
	return time.Duration(1<<attempt) * time.Second
}

// SearchMedia searches TMDB directly for movies, TV series, or both. mediaType
// accepts Silo-facing "movie", "series", or "all" values, plus TMDB-facing
// "tv" for callers already working at the provider boundary.
func (c *Client) SearchMedia(ctx context.Context, mediaType, query string, page int) (*MediaPage, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("tmdb: search query is required")
	}
	if page <= 0 {
		page = 1
	}

	switch mediaType {
	case "movie":
		values := url.Values{}
		values.Set("query", query)
		values.Set("include_adult", "false")
		values.Set("page", strconv.Itoa(page))
		var resp paginatedResponse[mediaMovieResponse]
		if err := c.doGet(ctx, "/search/movie?"+values.Encode(), &resp); err != nil {
			return nil, err
		}
		return normalizeMoviePage(resp), nil
	case "series", "tv":
		values := url.Values{}
		values.Set("query", query)
		values.Set("include_adult", "false")
		values.Set("page", strconv.Itoa(page))
		var resp paginatedResponse[mediaTVResponse]
		if err := c.doGet(ctx, "/search/tv?"+values.Encode(), &resp); err != nil {
			return nil, err
		}
		return normalizeTVPage(resp), nil
	case "all":
		values := url.Values{}
		values.Set("query", query)
		values.Set("include_adult", "false")
		values.Set("page", strconv.Itoa(page))
		var resp paginatedResponse[mediaMultiSearchResponse]
		if err := c.doGet(ctx, "/search/multi?"+values.Encode(), &resp); err != nil {
			return nil, err
		}
		return normalizeMultiSearchPage(resp), nil
	default:
		return nil, fmt.Errorf("tmdb: invalid media type for search: %q", mediaType)
	}
}

// ChartParams names one of TMDB's charts, in the vocabulary of
// GetCollectionPreset: trending (media type movie, tv or all; time window day
// or week), popular and top_rated (movie or tv), now_playing and upcoming
// (movie), airing_today and on_the_air (tv).
type ChartParams struct {
	Preset     string
	MediaType  string
	TimeWindow string
}

// ChartPage fetches one page of a TMDB chart with full results for the
// request discovery surface. A trending chart over all media types drops the
// people TMDB mixes in. Pages are cached like DiscoverPage.
func (c *Client) ChartPage(ctx context.Context, params ChartParams, page int) (*MediaPage, error) {
	_, mediaType, _, basePath, err := normalizeCollectionPreset(params.Preset, params.MediaType, params.TimeWindow)
	if err != nil {
		return nil, err
	}
	if page <= 0 {
		page = 1
	}
	path := basePath + "?page=" + strconv.Itoa(page)
	cacheKey := "chart:" + path
	if c.discoverSectionCache != nil {
		if cached, ok := c.discoverSectionCache.Get(cacheKey); ok {
			return cloneMediaPage(cached), nil
		}
	}

	value, err := c.sharedFetch(ctx, cacheKey, func(ctx context.Context) (any, error) {
		if c.discoverSectionCache != nil {
			if cached, ok := c.discoverSectionCache.Get(cacheKey); ok {
				return cached, nil
			}
		}
		page, err := c.fetchChartPage(ctx, mediaType, path)
		if err != nil {
			return nil, err
		}
		cached := cloneMediaPage(page)
		if c.discoverSectionCache != nil && c.responseCacheTTL > 0 {
			c.discoverSectionCache.Set(cacheKey, cached, c.responseCacheTTL)
		}
		return cached, nil
	})
	if err != nil {
		return nil, err
	}
	pageValue, ok := value.(*MediaPage)
	if !ok {
		return nil, errors.New("tmdb: invalid cached chart response")
	}
	return cloneMediaPage(pageValue), nil
}

func (c *Client) fetchChartPage(ctx context.Context, mediaType, path string) (*MediaPage, error) {
	switch mediaType {
	case "movie":
		var resp paginatedResponse[mediaMovieResponse]
		if err := c.doGet(ctx, path, &resp); err != nil {
			return nil, err
		}
		return normalizeMoviePage(resp), nil
	case "tv":
		var resp paginatedResponse[mediaTVResponse]
		if err := c.doGet(ctx, path, &resp); err != nil {
			return nil, err
		}
		return normalizeTVPage(resp), nil
	default:
		var resp paginatedResponse[mediaMultiSearchResponse]
		if err := c.doGet(ctx, path, &resp); err != nil {
			return nil, err
		}
		return normalizeMultiSearchPage(resp), nil
	}
}

func cloneMediaPage(page *MediaPage) *MediaPage {
	if page == nil {
		return nil
	}
	cloned := *page
	if page.Results != nil {
		cloned.Results = append([]MediaResult(nil), page.Results...)
	}
	return &cloned
}

func normalizeMoviePage(resp paginatedResponse[mediaMovieResponse]) *MediaPage {
	page := &MediaPage{
		Page:         resp.Page,
		TotalPages:   resp.TotalPages,
		TotalResults: resp.TotalResults,
		Results:      make([]MediaResult, 0, len(resp.Results)),
	}
	for _, item := range resp.Results {
		page.Results = append(page.Results, movieResult(item))
	}
	return page
}

func normalizeTVPage(resp paginatedResponse[mediaTVResponse]) *MediaPage {
	page := &MediaPage{
		Page:         resp.Page,
		TotalPages:   resp.TotalPages,
		TotalResults: resp.TotalResults,
		Results:      make([]MediaResult, 0, len(resp.Results)),
	}
	for _, item := range resp.Results {
		page.Results = append(page.Results, tvResult(item))
	}
	return page
}

func normalizeMultiSearchPage(resp paginatedResponse[mediaMultiSearchResponse]) *MediaPage {
	return &MediaPage{
		Page:         resp.Page,
		TotalPages:   resp.TotalPages,
		TotalResults: resp.TotalResults,
		Results:      appendMultiResults(make([]MediaResult, 0, len(resp.Results)), resp.Results),
	}
}

// appendMultiResults appends the movies and TV shows of a mixed result list;
// people and anything else are skipped.
func appendMultiResults(results []MediaResult, items []mediaMultiSearchResponse) []MediaResult {
	for _, item := range items {
		switch item.MediaType {
		case "movie":
			results = append(results, movieResult(item.asMovie()))
		case "tv":
			results = append(results, tvResult(item.asTV()))
		}
	}
	return results
}

// movieResult and tvResult normalize one TMDB movie or show for the request
// surfaces; a show is a "series".
func movieResult(item mediaMovieResponse) MediaResult {
	return MediaResult{
		ID: item.ID, MediaType: "movie", Title: item.Title, Overview: item.Overview,
		PosterPath: item.PosterPath, BackdropPath: item.BackdropPath, ReleaseDate: item.ReleaseDate,
		Year: releaseYear(item.ReleaseDate), Popularity: item.Popularity, VoteAverage: item.VoteAverage,
	}
}

func tvResult(item mediaTVResponse) MediaResult {
	return MediaResult{
		ID: item.ID, MediaType: "series", Title: item.Name, Overview: item.Overview,
		PosterPath: item.PosterPath, BackdropPath: item.BackdropPath, ReleaseDate: item.FirstAirDate,
		Year: releaseYear(item.FirstAirDate), Popularity: item.Popularity, VoteAverage: item.VoteAverage,
	}
}

func releaseYear(value string) int {
	if len(value) < 4 {
		return 0
	}
	year, err := strconv.Atoi(value[:4])
	if err != nil {
		return 0
	}
	return year
}

func normalizeCollectionPreset(preset, mediaType, timeWindow string) (string, string, string, string, error) {
	switch preset {
	case "trending":
		switch mediaType {
		case "all", "movie", "tv":
		default:
			return "", "", "", "", fmt.Errorf("tmdb: invalid media type for preset %q: %q", preset, mediaType)
		}
		switch timeWindow {
		case "day", "week":
		default:
			return "", "", "", "", fmt.Errorf("tmdb: invalid time window for preset %q: %q", preset, timeWindow)
		}
		return preset, mediaType, timeWindow, fmt.Sprintf("/trending/%s/%s", mediaType, timeWindow), nil
	case "popular", "top_rated":
		switch mediaType {
		case "movie":
			return preset, mediaType, "", fmt.Sprintf("/movie/%s", preset), nil
		case "tv":
			return preset, mediaType, "", fmt.Sprintf("/tv/%s", preset), nil
		default:
			return "", "", "", "", fmt.Errorf("tmdb: invalid media type for preset %q: %q", preset, mediaType)
		}
	case "now_playing", "upcoming":
		if mediaType != "movie" {
			return "", "", "", "", fmt.Errorf("tmdb: preset %q requires media type %q", preset, "movie")
		}
		return preset, mediaType, "", fmt.Sprintf("/movie/%s", preset), nil
	case "airing_today", "on_the_air":
		if mediaType != "tv" {
			return "", "", "", "", fmt.Errorf("tmdb: preset %q requires media type %q", preset, "tv")
		}
		return preset, mediaType, "", fmt.Sprintf("/tv/%s", preset), nil
	default:
		return "", "", "", "", fmt.Errorf("tmdb: invalid preset: %q", preset)
	}
}

// GetCollectionPreset fetches a normalized preset collection from TMDB.
func (c *Client) GetCollectionPreset(ctx context.Context, preset, mediaType, timeWindow string, limit int) ([]CollectionResult, error) {
	_, normalizedMediaType, _, basePath, err := normalizeCollectionPreset(preset, mediaType, timeWindow)
	if err != nil {
		return nil, err
	}

	if limit <= 0 {
		limit = 20
	}
	if limit > maxCollectionPresetResults {
		limit = maxCollectionPresetResults
	}

	results := make([]CollectionResult, 0, limit)
	for page := 1; len(results) < limit && page <= maxPages; page++ {
		path := fmt.Sprintf("%s?page=%d", basePath, page)
		done := false

		switch preset {
		case "trending":
			var resp paginatedResponse[TrendingResult]
			if err := c.doGet(ctx, path, &resp); err != nil {
				return nil, err
			}
			for _, item := range resp.Results {
				title := item.Title
				if title == "" {
					title = item.Name
				}
				results = append(results, CollectionResult{
					ID:        item.ID,
					MediaType: item.MediaType,
					Title:     title,
				})
			}
			if page >= resp.TotalPages {
				done = true
			}
		case "popular", "top_rated":
			if normalizedMediaType == "tv" {
				var resp paginatedResponse[TVResult]
				if err := c.doGet(ctx, path, &resp); err != nil {
					return nil, err
				}
				for _, item := range resp.Results {
					results = append(results, CollectionResult{
						ID:        item.ID,
						MediaType: "tv",
						Title:     item.Name,
					})
				}
				if page >= resp.TotalPages {
					done = true
				}
				break
			}

			var resp paginatedResponse[MovieResult]
			if err := c.doGet(ctx, path, &resp); err != nil {
				return nil, err
			}
			for _, item := range resp.Results {
				results = append(results, CollectionResult{
					ID:        item.ID,
					MediaType: "movie",
					Title:     item.Title,
				})
			}
			if page >= resp.TotalPages {
				done = true
			}
		case "now_playing", "upcoming":
			var resp paginatedResponse[MovieResult]
			if err := c.doGet(ctx, path, &resp); err != nil {
				return nil, err
			}
			for _, item := range resp.Results {
				results = append(results, CollectionResult{
					ID:        item.ID,
					MediaType: "movie",
					Title:     item.Title,
				})
			}
			if page >= resp.TotalPages {
				done = true
			}
		case "airing_today", "on_the_air":
			var resp paginatedResponse[TVResult]
			if err := c.doGet(ctx, path, &resp); err != nil {
				return nil, err
			}
			for _, item := range resp.Results {
				results = append(results, CollectionResult{
					ID:        item.ID,
					MediaType: "tv",
					Title:     item.Name,
				})
			}
			if page >= resp.TotalPages {
				done = true
			}
		default:
			return nil, fmt.Errorf("tmdb: invalid preset: %q", preset)
		}

		if done {
			break
		}
	}

	if len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}

// Discover fetches results from TMDB's `/discover/{movie,tv}` endpoint with
// the supplied filters. The client paginates up to params.Limit, capped at
// maxCollectionPresetResults.
func (c *Client) Discover(ctx context.Context, mediaType string, params DiscoverParams) ([]CollectionResult, error) {
	switch mediaType {
	case "movie", "tv":
	default:
		return nil, fmt.Errorf("tmdb: invalid media type for discover: %q", mediaType)
	}

	if strings.TrimSpace(params.SortBy) == "" {
		return nil, fmt.Errorf("tmdb: discover requires sort_by")
	}

	basePath := "/discover/" + mediaType
	baseQuery := buildDiscoverQuery(mediaType, params)

	limit := params.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > maxCollectionPresetResults {
		limit = maxCollectionPresetResults
	}

	results := make([]CollectionResult, 0, limit)
	for page := 1; len(results) < limit && page <= maxPages; page++ {
		query := baseQuery + "&page=" + strconv.Itoa(page)
		path := basePath + "?" + query

		if mediaType == "tv" {
			var resp paginatedResponse[TVResult]
			if err := c.doGet(ctx, path, &resp); err != nil {
				return nil, err
			}
			for _, item := range resp.Results {
				results = append(results, CollectionResult{
					ID:        item.ID,
					MediaType: "tv",
					Title:     item.Name,
				})
			}
			if page >= resp.TotalPages || len(resp.Results) == 0 {
				break
			}
			continue
		}

		var resp paginatedResponse[MovieResult]
		if err := c.doGet(ctx, path, &resp); err != nil {
			return nil, err
		}
		for _, item := range resp.Results {
			results = append(results, CollectionResult{
				ID:        item.ID,
				MediaType: "movie",
				Title:     item.Title,
			})
		}
		if page >= resp.TotalPages || len(resp.Results) == 0 {
			break
		}
	}

	if len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}

// DiscoverPage fetches a single page from TMDB's /discover/{movie,tv} endpoint
// and returns the full MediaPage shape (with posters, overviews, etc.) so the
// request system can enrich it with availability and request state. Unlike
// Discover (which is intended for collection templates and returns just IDs
// and titles), DiscoverPage exposes single-page semantics: callers control
// pagination explicitly.
func (c *Client) DiscoverPage(ctx context.Context, mediaType string, params DiscoverParams, page int) (*MediaPage, error) {
	switch mediaType {
	case "movie", "tv":
	default:
		return nil, fmt.Errorf("tmdb: invalid media type for discover: %q", mediaType)
	}
	if strings.TrimSpace(params.SortBy) == "" {
		return nil, fmt.Errorf("tmdb: discover requires sort_by")
	}
	if page <= 0 {
		page = 1
	}

	query := buildDiscoverQuery(mediaType, params) + "&page=" + strconv.Itoa(page)
	path := "/discover/" + mediaType + "?" + query
	cacheKey := "discover_page:" + path
	if c.discoverPageCache != nil {
		if cached, ok := c.discoverPageCache.Get(cacheKey); ok {
			return cloneMediaPage(cached), nil
		}
	}

	value, err := c.sharedFetch(ctx, cacheKey, func(ctx context.Context) (any, error) {
		if c.discoverPageCache != nil {
			if cached, ok := c.discoverPageCache.Get(cacheKey); ok {
				return cached, nil
			}
		}
		page, err := c.fetchDiscoverPage(ctx, mediaType, path)
		if err != nil {
			return nil, err
		}
		cached := cloneMediaPage(page)
		if c.discoverPageCache != nil && c.responseCacheTTL > 0 {
			c.discoverPageCache.Set(cacheKey, cached, c.responseCacheTTL)
		}
		return cached, nil
	})
	if err != nil {
		return nil, err
	}
	pageValue, ok := value.(*MediaPage)
	if !ok {
		return nil, fmt.Errorf("tmdb: invalid cached discover page response")
	}
	return cloneMediaPage(pageValue), nil
}

func (c *Client) fetchDiscoverPage(ctx context.Context, mediaType, path string) (*MediaPage, error) {
	if mediaType == "tv" {
		var resp paginatedResponse[mediaTVResponse]
		if err := c.doGet(ctx, path, &resp); err != nil {
			return nil, err
		}
		return normalizeTVPage(resp), nil
	}
	var resp paginatedResponse[mediaMovieResponse]
	if err := c.doGet(ctx, path, &resp); err != nil {
		return nil, err
	}
	return normalizeMoviePage(resp), nil
}

// buildDiscoverQuery composes the TMDB discover query string (without the
// leading "?" and without page or api_key — doGet handles those).
func buildDiscoverQuery(mediaType string, params DiscoverParams) string {
	values := url.Values{}
	values.Set("sort_by", params.SortBy)

	if genres := joinIntSlice(params.WithGenres, ","); genres != "" {
		values.Set("with_genres", genres)
	}
	if without := joinIntSlice(params.WithoutGenres, ","); without != "" {
		values.Set("without_genres", without)
	}
	// Companies, networks, keywords and watch providers match any of their
	// values ("|"); genres must all match (","), as collection sync expects.
	if companies := joinIntSlice(params.WithCompanies, "|"); companies != "" {
		values.Set("with_companies", companies)
	}
	if networks := joinIntSlice(params.WithNetworks, "|"); networks != "" {
		values.Set("with_networks", networks)
	}
	if keywords := joinIntSlice(params.WithKeywords, "|"); keywords != "" {
		values.Set("with_keywords", keywords)
	}
	if len(params.WithOriginCountry) > 0 {
		values.Set("with_origin_country", strings.Join(params.WithOriginCountry, "|"))
	}
	if providers := joinIntSlice(params.WithWatchProviders, "|"); providers != "" {
		values.Set("with_watch_providers", providers)
		values.Set("watch_region", params.WatchRegion)
	}
	if params.VoteCountGte > 0 {
		values.Set("vote_count.gte", strconv.Itoa(params.VoteCountGte))
	}
	if params.VoteAverageGte > 0 {
		values.Set("vote_average.gte", strconv.FormatFloat(params.VoteAverageGte, 'f', -1, 64))
	}
	if params.ReleaseDateGte != "" {
		if mediaType == "tv" {
			values.Set("first_air_date.gte", params.ReleaseDateGte)
		} else {
			values.Set("primary_release_date.gte", params.ReleaseDateGte)
		}
	}
	if params.ReleaseDateLte != "" {
		if mediaType == "tv" {
			values.Set("first_air_date.lte", params.ReleaseDateLte)
		} else {
			values.Set("primary_release_date.lte", params.ReleaseDateLte)
		}
	}
	if len(params.Certifications) > 0 {
		values.Set("certification_country", "US")
		values.Set("certification", strings.Join(params.Certifications, "|"))
	}
	if cert := strings.TrimSpace(params.CertificationLte); cert != "" {
		values.Set("certification_country", "US")
		values.Set("certification.lte", cert)
	}
	if params.WithRuntimeGte > 0 {
		values.Set("with_runtime.gte", strconv.Itoa(params.WithRuntimeGte))
	}
	if params.WithRuntimeLte > 0 {
		values.Set("with_runtime.lte", strconv.Itoa(params.WithRuntimeLte))
	}
	if lang := strings.TrimSpace(params.OriginalLanguage); lang != "" {
		values.Set("with_original_language", lang)
	}
	return values.Encode()
}

func joinIntSlice(values []int, sep string) string {
	if len(values) == 0 {
		return ""
	}
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = strconv.Itoa(v)
	}
	return strings.Join(parts, sep)
}

// GetCollection fetches a single TMDB collection (franchise/saga) and returns
// the curated ordered list of parts (all movies). The TMDB endpoint is
// `/collection/{id}`; results come back in TMDB's curated order, which the
// catalog sync preserves as the collection's display order.
//
// The id is the TMDB collection ID (e.g. 86311 for the Marvel Cinematic
// Universe). An id of 0 is rejected here — placeholder templates with
// collection_id=0 are surfaced as failures by the sync path, not silently
// turned into an empty fetch.
//
// language is the Silo metadata language (an ISO 639-1 code such as "de")
// the name, overview and artwork come in; TMDB falls back to its default
// where the collection has no translation or poster in that language. An
// empty language leaves the choice to TMDB, which answers in English.
func (c *Client) GetCollection(ctx context.Context, id int, language string) (*Collection, error) {
	if id <= 0 {
		return nil, fmt.Errorf("tmdb: collection id must be > 0 (got %d)", id)
	}

	path := fmt.Sprintf("/collection/%d", id)
	if lang := apiLanguage(language); lang != "" {
		path += "?language=" + url.QueryEscape(lang)
	}
	var resp collectionResponse
	if err := c.doGet(ctx, path, &resp); err != nil {
		return nil, err
	}

	parts := make([]CollectionPart, 0, len(resp.Parts))
	for _, p := range resp.Parts {
		mediaType := p.MediaType
		if mediaType == "" {
			// TMDB /collection/{id} only ever returns movies; older docs
			// sometimes omit the field, so default explicitly rather than
			// leaking an empty string into the resolver.
			mediaType = "movie"
		}
		parts = append(parts, CollectionPart{
			ID:          p.ID,
			MediaType:   mediaType,
			Title:       p.Title,
			ReleaseDate: p.ReleaseDate,
		})
	}

	return &Collection{
		ID:           resp.ID,
		Name:         resp.Name,
		Overview:     resp.Overview,
		PosterPath:   resp.PosterPath,
		BackdropPath: resp.BackdropPath,
		Parts:        parts,
	}, nil
}

// apiLanguage converts a Silo metadata language (an ISO 639-1 code) into
// TMDB's language parameter the way the TMDB metadata plugin does: English
// becomes en-US, which TMDB prefers, and any other code passes through. An
// empty language stays empty.
func apiLanguage(language string) string {
	language = strings.ToLower(strings.TrimSpace(language))
	if language == "en" {
		return "en-US"
	}
	return language
}

// GetMovieCollection returns the collection a movie belongs to, or nil when
// it belongs to none.
func (c *Client) GetMovieCollection(ctx context.Context, movieID int) (*CollectionRef, error) {
	if movieID <= 0 {
		return nil, fmt.Errorf("tmdb: movie id must be > 0 (got %d)", movieID)
	}
	var resp movieCollectionResponse
	if err := c.doGet(ctx, fmt.Sprintf("/movie/%d", movieID), &resp); err != nil {
		return nil, err
	}
	if resp.BelongsToCollection == nil || resp.BelongsToCollection.ID <= 0 {
		return nil, nil
	}
	return &CollectionRef{ID: resp.BelongsToCollection.ID, Name: resp.BelongsToCollection.Name}, nil
}

// GetList fetches the entries of a public, user-authored TMDB list in list
// order. Lists mix movies and TV shows; entries of any other media type are
// skipped. The endpoint pages 20 entries at a time, so reading stops at the
// list's last page or once limit entries are collected. A limit <= 0 reads
// the whole list.
func (c *Client) GetList(ctx context.Context, id, limit int) ([]CollectionResult, error) {
	items, err := c.GetListMedia(ctx, id, limit)
	if err != nil {
		return nil, err
	}
	results := make([]CollectionResult, 0, len(items))
	for _, item := range items {
		mediaType := item.MediaType
		if mediaType == "series" {
			mediaType = "tv"
		}
		results = append(results, CollectionResult{ID: item.ID, MediaType: mediaType, Title: item.Title})
	}
	return results, nil
}

// GetListMedia is GetList with the full results a discovery card shows
// (poster, overview, release date, votes). MediaType is Silo-facing: "movie"
// or "series".
func (c *Client) GetListMedia(ctx context.Context, id, limit int) ([]MediaResult, error) {
	if id <= 0 {
		return nil, fmt.Errorf("tmdb: list id must be > 0 (got %d)", id)
	}
	if limit <= 0 {
		limit = math.MaxInt
	}

	first, err := c.getListPage(ctx, id, 1)
	if err != nil {
		return nil, err
	}
	results := appendMultiResults(make([]MediaResult, 0, min(limit, 100)), first.Items)
	// Later pages load a few at a time; the client's rate limit sets the
	// pace, and results keep list order.
	for next := 2; next <= first.TotalPages && len(results) < limit; {
		// A page holds at most listPageSize entries; ask for no more pages
		// than the remaining limit can use.
		needed := (limit-len(results)-1)/listPageSize + 1
		pages := make([]listResponse, min(listPageFetches, first.TotalPages-next+1, needed))
		g, gctx := errgroup.WithContext(ctx)
		for i := range pages {
			g.Go(func() error {
				page, err := c.getListPage(gctx, id, next+i)
				pages[i] = page
				return err
			})
		}
		if err := g.Wait(); err != nil {
			return nil, err
		}
		next += len(pages)
		for _, page := range pages {
			if len(page.Items) == 0 {
				return truncateMedia(results, limit), nil
			}
			results = appendMultiResults(results, page.Items)
		}
	}
	return truncateMedia(results, limit), nil
}

// listPageFetches bounds the list pages GetList requests at once;
// listPageSize is the most entries TMDB puts on one list page.
const (
	listPageFetches = 8
	listPageSize    = 20
)

func (c *Client) getListPage(ctx context.Context, id, page int) (listResponse, error) {
	var resp listResponse
	err := c.doGet(ctx, fmt.Sprintf("/list/%d?page=%d", id, page), &resp)
	return resp, err
}

func truncateMedia(results []MediaResult, limit int) []MediaResult {
	if len(results) > limit {
		return results[:limit]
	}
	return results
}

// MediaCard fetches one movie or series as a discovery card: the plain
// /movie/{id} or /tv/{id} document with nothing appended, uncached. mediaType
// accepts Silo-facing "movie" or "series". A title TMDB does not have wraps
// ErrNotFound.
func (c *Client) MediaCard(ctx context.Context, mediaType string, id int) (*MediaResult, error) {
	if id <= 0 {
		return nil, fmt.Errorf("tmdb: media id must be > 0 (got %d)", id)
	}
	switch mediaType {
	case "movie":
		var resp mediaMovieResponse
		if err := c.doGet(ctx, fmt.Sprintf("/movie/%d", id), &resp); err != nil {
			return nil, err
		}
		return new(movieResult(resp)), nil
	case "series", "tv":
		var resp mediaTVResponse
		if err := c.doGet(ctx, fmt.Sprintf("/tv/%d", id), &resp); err != nil {
			return nil, err
		}
		return new(tvResult(resp)), nil
	default:
		return nil, fmt.Errorf("tmdb: invalid media type for card: %q", mediaType)
	}
}

// WatchProvider is one streaming service TMDB knows in a region.
type WatchProvider struct {
	ID              int
	Name            string
	LogoPath        string
	DisplayPriority int
}

// WatchProviders lists the streaming services TMDB has availability data for
// in a region (ISO 3166-1 alpha-2), in TMDB's display order. mediaType
// accepts "movie", "series" or "tv".
func (c *Client) WatchProviders(ctx context.Context, mediaType, region string) ([]WatchProvider, error) {
	segment := "movie"
	switch mediaType {
	case "movie":
	case "series", "tv":
		segment = "tv"
	default:
		return nil, fmt.Errorf("tmdb: invalid media type for watch providers: %q", mediaType)
	}
	var resp struct {
		Results []struct {
			ProviderID      int    `json:"provider_id"`
			ProviderName    string `json:"provider_name"`
			LogoPath        string `json:"logo_path"`
			DisplayPriority int    `json:"display_priority"`
		} `json:"results"`
	}
	path := "/watch/providers/" + segment + "?watch_region=" + url.QueryEscape(region)
	if err := c.doGet(ctx, path, &resp); err != nil {
		return nil, err
	}
	out := make([]WatchProvider, 0, len(resp.Results))
	for _, p := range resp.Results {
		out = append(out, WatchProvider{ID: p.ProviderID, Name: p.ProviderName, LogoPath: p.LogoPath, DisplayPriority: p.DisplayPriority})
	}
	slices.SortStableFunc(out, func(a, b WatchProvider) int { return a.DisplayPriority - b.DisplayPriority })
	return out, nil
}

// GetMediaDetail fetches a single TMDB movie or series with credits, external
// IDs, recommendations, similar titles, keywords, and the appropriate
// certification feed, returning a normalized MediaDetail in TMDB's default
// language (en-US). mediaType accepts Silo-facing "movie" or "series".
//
// Cast is sorted by TMDB billing order and capped at 24 entries to keep the
// payload bounded. A series' cast here is only its latest season's; see
// GetSeriesCast for the whole run.
//
// A detail is cached for mediaDetailCacheTTL, and concurrent callers for one
// title share a fetch. Each caller gets its own copy.
func (c *Client) GetMediaDetail(ctx context.Context, mediaType string, id int) (*MediaDetail, error) {
	return c.GetMediaDetailInLanguage(ctx, mediaType, id, "")
}

// GetMediaDetailInLanguage is GetMediaDetail with TMDB's translated fields
// (title, overview, tagline, genre names, list entries) in language, a Silo
// language tag as catalog.metadata_language stores it (BCP 47, such as "fr"
// or "pt-BR"). It maps the tag the way the TMDB metadata plugin does, so the
// text matches what library items were enriched with; see detailLanguage. An
// empty, English, private-use (x-silo-original) or malformed tag fetches the
// default-language detail, the same request and cache entry as
// GetMediaDetail.
func (c *Client) GetMediaDetailInLanguage(ctx context.Context, mediaType string, id int, language string) (*MediaDetail, error) {
	if id <= 0 {
		return nil, fmt.Errorf("tmdb: media id must be > 0 (got %d)", id)
	}
	language = detailLanguage(language)
	languageQuery := ""
	if language != "" {
		languageQuery = "&language=" + url.QueryEscape(language)
	}
	var fetch func(context.Context) (*MediaDetail, error)
	switch mediaType {
	case "movie":
		fetch = func(fetchCtx context.Context) (*MediaDetail, error) {
			path := fmt.Sprintf("/movie/%d?append_to_response=credits,external_ids,recommendations,similar,release_dates,keywords", id) + languageQuery
			var resp movieDetailResponse
			if err := c.doGet(fetchCtx, path, &resp); err != nil {
				return nil, err
			}
			return normalizeMovieDetail(&resp), nil
		}
	case "series", "tv":
		mediaType = "tv"
		fetch = func(fetchCtx context.Context) (*MediaDetail, error) {
			path := fmt.Sprintf("/tv/%d?append_to_response=credits,external_ids,recommendations,similar,content_ratings,keywords", id) + languageQuery
			var resp tvDetailResponse
			if err := c.doGet(fetchCtx, path, &resp); err != nil {
				return nil, err
			}
			return normalizeTVDetail(&resp), nil
		}
	default:
		return nil, fmt.Errorf("tmdb: invalid media type for detail: %q", mediaType)
	}

	cacheKey := "media_detail:" + mediaType + ":" + strconv.Itoa(id)
	if language != "" {
		cacheKey += ":" + language
	}
	if c.mediaDetailCache != nil {
		if cached, ok := c.mediaDetailCache.Get(cacheKey); ok {
			return cloneMediaDetail(cached), nil
		}
	}
	value, err := c.sharedFetch(ctx, cacheKey, func(ctx context.Context) (any, error) {
		if c.mediaDetailCache != nil {
			if cached, ok := c.mediaDetailCache.Get(cacheKey); ok {
				return cached, nil
			}
		}
		fetchCtx, cancel := context.WithTimeout(ctx, sharedFetchTimeout)
		defer cancel()
		detail, err := fetch(fetchCtx)
		if err != nil {
			return nil, err
		}
		if c.mediaDetailCache != nil {
			c.mediaDetailCache.Set(cacheKey, detail, mediaDetailCacheTTL)
		}
		return detail, nil
	})
	if err != nil {
		return nil, err
	}
	detail, ok := value.(*MediaDetail)
	if !ok {
		return nil, errors.New("tmdb: invalid cached media detail response")
	}
	return cloneMediaDetail(detail), nil
}

// cloneMediaDetail copies a detail deeply enough that a caller changing its
// copy cannot change the cached one.
func cloneMediaDetail(detail *MediaDetail) *MediaDetail {
	if detail == nil {
		return nil
	}
	cloned := *detail
	cloned.Genres = slices.Clone(detail.Genres)
	if detail.Certifications != nil {
		cloned.Certifications = make(map[string][]string, len(detail.Certifications))
		for country, certs := range detail.Certifications {
			cloned.Certifications[country] = slices.Clone(certs)
		}
	}
	cloned.ProductionCompanies = slices.Clone(detail.ProductionCompanies)
	cloned.KeywordIDs = slices.Clone(detail.KeywordIDs)
	cloned.Keywords = slices.Clone(detail.Keywords)
	cloned.GenreIDs = slices.Clone(detail.GenreIDs)
	cloned.CompanyIDs = slices.Clone(detail.CompanyIDs)
	cloned.NetworkIDs = slices.Clone(detail.NetworkIDs)
	cloned.OriginCountries = slices.Clone(detail.OriginCountries)
	cloned.Networks = slices.Clone(detail.Networks)
	cloned.Seasons = slices.Clone(detail.Seasons)
	cloned.Cast = slices.Clone(detail.Cast)
	cloned.Directors = slices.Clone(detail.Directors)
	cloned.Writers = slices.Clone(detail.Writers)
	cloned.Creators = slices.Clone(detail.Creators)
	cloned.Recommendations = slices.Clone(detail.Recommendations)
	cloned.Similar = slices.Clone(detail.Similar)
	return &cloned
}

func normalizeMovieDetail(resp *movieDetailResponse) *MediaDetail {
	detail := &MediaDetail{
		MediaType:        "movie",
		ID:               resp.ID,
		IMDbID:           resp.IMDbID,
		Title:            resp.Title,
		OriginalTitle:    resp.OriginalTitle,
		Tagline:          resp.Tagline,
		Overview:         resp.Overview,
		PosterPath:       resp.PosterPath,
		BackdropPath:     resp.BackdropPath,
		ReleaseDate:      resp.ReleaseDate,
		Year:             releaseYear(resp.ReleaseDate),
		Runtime:          resp.Runtime,
		Genres:           namesFromGenres(resp.Genres),
		VoteAverage:      resp.VoteAverage,
		VoteCount:        resp.VoteCount,
		Popularity:       resp.Popularity,
		Status:           resp.Status,
		Homepage:         resp.Homepage,
		ContentRating:    pickMovieCertification(resp.ReleaseDates),
		USCertification:  pickUSMovieCertification(resp.ReleaseDates),
		USContentRating:  pickUSMovieContentRating(resp.ReleaseDates),
		Certifications:   movieCertifications(resp.ReleaseDates),
		OriginalLanguage: resp.OriginalLanguage,
		KeywordIDs:       keywordIDs(resp.Keywords.Keywords, resp.Keywords.Results),
		Keywords:         keywordNames(resp.Keywords.Keywords, resp.Keywords.Results),
		GenreIDs:         idsFromGenres(resp.Genres),
		OriginCountries:  resp.OriginCountry,
	}
	for _, company := range resp.ProductionCompanies {
		if name := strings.TrimSpace(company.Name); name != "" {
			detail.ProductionCompanies = append(detail.ProductionCompanies, name)
		}
		if company.ID > 0 {
			detail.CompanyIDs = append(detail.CompanyIDs, company.ID)
		}
	}
	if resp.ExternalIDs != nil {
		detail.TVDBID = resp.ExternalIDs.TVDBID
		if detail.IMDbID == "" {
			detail.IMDbID = resp.ExternalIDs.IMDbID
		}
	}
	if resp.Credits != nil {
		detail.Cast = normalizeCast(resp.Credits.Cast)
		detail.Director = pickDirector(resp.Credits.Crew)
		detail.Directors = crewNames(resp.Credits.Crew, models.PersonKindDirector)
		detail.Writers = crewNames(resp.Credits.Crew, models.PersonKindWriter)
	}
	if resp.Recommendations != nil {
		detail.Recommendations = movieResults(resp.Recommendations.Results)
	}
	if resp.Similar != nil {
		detail.Similar = movieResults(resp.Similar.Results)
	}
	return detail
}

func movieResults(items []mediaMovieResponse) []MediaResult {
	out := make([]MediaResult, 0, len(items))
	for _, item := range items {
		out = append(out, movieResult(item))
	}
	return out
}

func tvResults(items []mediaTVResponse) []MediaResult {
	out := make([]MediaResult, 0, len(items))
	for _, item := range items {
		out = append(out, tvResult(item))
	}
	return out
}

func normalizeTVDetail(resp *tvDetailResponse) *MediaDetail {
	detail := &MediaDetail{
		MediaType:        "series",
		ID:               resp.ID,
		Title:            resp.Name,
		OriginalTitle:    resp.OriginalName,
		Tagline:          resp.Tagline,
		Overview:         resp.Overview,
		PosterPath:       resp.PosterPath,
		BackdropPath:     resp.BackdropPath,
		ReleaseDate:      resp.FirstAirDate,
		FirstAirDate:     resp.FirstAirDate,
		LastAirDate:      resp.LastAirDate,
		Year:             releaseYear(resp.FirstAirDate),
		Genres:           namesFromGenres(resp.Genres),
		VoteAverage:      resp.VoteAverage,
		VoteCount:        resp.VoteCount,
		Popularity:       resp.Popularity,
		Status:           resp.Status,
		Homepage:         resp.Homepage,
		NumberOfSeasons:  resp.NumberOfSeasons,
		NumberOfEpisodes: resp.NumberOfEpisodes,
		ContentRating:    pickTVRating(resp.ContentRatings),
		USCertification:  pickUSTVRating(resp.ContentRatings),
		USContentRating:  pickUSTVRating(resp.ContentRatings),
		Certifications:   tvCertifications(resp.ContentRatings),
		OriginalLanguage: resp.OriginalLanguage,
		KeywordIDs:       keywordIDs(resp.Keywords.Keywords, resp.Keywords.Results),
		Keywords:         keywordNames(resp.Keywords.Keywords, resp.Keywords.Results),
		GenreIDs:         idsFromGenres(resp.Genres),
		OriginCountries:  resp.OriginCountry,
	}
	if len(resp.EpisodeRunTime) > 0 {
		detail.Runtime = resp.EpisodeRunTime[0]
	}
	for _, network := range resp.Networks {
		if name := strings.TrimSpace(network.Name); name != "" {
			detail.Networks = append(detail.Networks, name)
		}
		if network.ID > 0 {
			detail.NetworkIDs = append(detail.NetworkIDs, network.ID)
		}
	}
	for _, company := range resp.ProductionCompanies {
		if name := strings.TrimSpace(company.Name); name != "" {
			detail.ProductionCompanies = append(detail.ProductionCompanies, name)
		}
	}
	for _, season := range resp.Seasons {
		if season.SeasonNumber < 0 {
			continue
		}
		detail.Seasons = append(detail.Seasons, SeasonSummary{
			Number:       season.SeasonNumber,
			Name:         strings.TrimSpace(season.Name),
			EpisodeCount: season.EpisodeCount,
			AirDate:      season.AirDate,
			PosterPath:   season.PosterPath,
		})
	}
	if resp.ExternalIDs != nil {
		detail.IMDbID = resp.ExternalIDs.IMDbID
		detail.TVDBID = resp.ExternalIDs.TVDBID
	}
	if resp.Credits != nil {
		detail.Cast = normalizeCast(resp.Credits.Cast)
		detail.Directors = crewNames(resp.Credits.Crew, models.PersonKindDirector)
		detail.Writers = crewNames(resp.Credits.Crew, models.PersonKindWriter)
	}
	for _, person := range resp.CreatedBy {
		if name := strings.TrimSpace(person.Name); name != "" {
			detail.Creators = append(detail.Creators, name)
		}
	}
	if resp.Recommendations != nil {
		detail.Recommendations = tvResults(resp.Recommendations.Results)
	}
	if resp.Similar != nil {
		detail.Similar = tvResults(resp.Similar.Results)
	}
	return detail
}

func idsFromGenres(genres []genreEntry) []int {
	var out []int
	for _, g := range genres {
		if g.ID > 0 {
			out = append(out, g.ID)
		}
	}
	return out
}

func namesFromGenres(genres []genreEntry) []string {
	if len(genres) == 0 {
		return nil
	}
	out := make([]string, 0, len(genres))
	for _, g := range genres {
		if name := strings.TrimSpace(g.Name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// keywordIDs flattens one or more TMDB keyword lists (movies use the
// "keywords" array, tv uses "results") into their numeric ids.
func keywordIDs(groups ...[]idEntry) []int {
	var out []int
	for _, g := range groups {
		for _, e := range g {
			out = append(out, e.ID)
		}
	}
	return out
}

// keywordNames is keywordIDs for the names, in the same order.
func keywordNames(groups ...[]idEntry) []string {
	var out []string
	for _, g := range groups {
		for _, e := range g {
			if name := strings.TrimSpace(e.Name); name != "" {
				out = append(out, name)
			}
		}
	}
	return out
}

// crewNames lists, once each and in crew order, the crew the TMDB metadata
// plugin would record as kind: it keeps the Directing, Writing and Production
// departments and maps each job with models.PersonKindFromJob. Matching the
// plugin keeps a detail's people the same as a library item's.
func crewNames(crew []crewEntry, kind models.PersonKind) []string {
	var out []string
	for _, member := range crew {
		switch member.Department {
		case "Directing", "Writing", "Production":
		default:
			continue
		}
		if models.PersonKindFromJob(member.Job) != kind {
			continue
		}
		if name := strings.TrimSpace(member.Name); name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// detailLanguage turns a Silo language tag into the language parameter of a
// detail request, the way the TMDB metadata plugin does: the language subtag
// lowercased and the rest uppercased ("pt-BR", "zh-HANT"). Unlike
// apiLanguage it returns "" for English, so an English detail is the same
// request and cache entry as GetMediaDetail's (TMDB's default is en-US), and
// for tags TMDB cannot use: empty, malformed, undetermined, or private-use
// such as x-silo-original.
func detailLanguage(tag string) string {
	canonical := lang.CanonicalTag(tag)
	if canonical == "" {
		return ""
	}
	parts := strings.Split(canonical, "-")
	parts[0] = strings.ToLower(parts[0])
	switch parts[0] {
	case "en", "und", "x":
		return ""
	}
	for i := 1; i < len(parts); i++ {
		parts[i] = strings.ToUpper(parts[i])
	}
	return strings.Join(parts, "-")
}

// normalizeCast sorts by billing order and caps the result so the response
// payload stays bounded — the request detail UI surfaces only the top of the
// list anyway.
func normalizeCast(cast []castEntry) []MediaCastMember {
	if len(cast) == 0 {
		return nil
	}
	sorted := make([]castEntry, len(cast))
	copy(sorted, cast)
	sort.SliceStable(sorted, func(i, j int) bool {
		return sorted[i].Order < sorted[j].Order
	})
	if len(sorted) > maxCast {
		sorted = sorted[:maxCast]
	}
	out := make([]MediaCastMember, 0, len(sorted))
	for _, member := range sorted {
		name := strings.TrimSpace(member.Name)
		if name == "" {
			continue
		}
		out = append(out, MediaCastMember{
			Name:        name,
			Character:   strings.TrimSpace(member.Character),
			ProfilePath: member.ProfilePath,
			Order:       member.Order,
		})
	}
	return out
}

const maxCast = 24

// GetSeriesCast returns a series' cast across its whole run, from TMDB's
// aggregate credits. GetMediaDetail's cast comes from the plain credits,
// which for a series list only the latest season and so leave a long-running
// series with no cast.
//
// It is a request of its own, not an append_to_response entry on the detail:
// a long run's credits are far larger than the cap on other responses, and
// most readers of a detail never show its cast.
//
// The cast is cached like other TMDB responses, and concurrent callers for
// one series share a fetch. Each caller gets its own copy.
func (c *Client) GetSeriesCast(ctx context.Context, id int) ([]MediaCastMember, error) {
	if id <= 0 {
		return nil, fmt.Errorf("tmdb: media id must be > 0 (got %d)", id)
	}
	cacheKey := "series_cast:" + strconv.Itoa(id)
	if c.seriesCastCache != nil {
		if cached, ok := c.seriesCastCache.Get(cacheKey); ok {
			return slices.Clone(*cached), nil
		}
	}
	// The page can use plain credits. Don't spend the rest of a short
	// request deadline waiting on an optional fetch.
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= seriesCastTimeout {
		return nil, nil
	}
	value, err := c.sharedFetch(ctx, cacheKey, func(ctx context.Context) (any, error) {
		if c.seriesCastCache != nil {
			if cached, ok := c.seriesCastCache.Get(cacheKey); ok {
				return cached, nil
			}
		}
		// Bound the shared lookup so a late joiner cannot prolong a stalled fetch.
		fetchCtx, cancel := context.WithTimeout(ctx, seriesCastTimeout)
		defer cancel()
		var resp aggregateCreditsResponse
		if err := c.doGetLimited(fetchCtx, fmt.Sprintf("/tv/%d/aggregate_credits", id), &resp, maxAggregateCreditsBody); err != nil {
			// A download polls every 30 seconds. Let it use plain credits
			// for a minute after a failure, unless all callers left. The
			// last caller cancels ctx under flightsMu, so checking it under
			// the same lock keeps a retired flight from caching its failure
			// over the next caller's lookup.
			if c.seriesCastCache != nil && c.responseCacheTTL > 0 {
				c.flightsMu.Lock()
				if ctx.Err() == nil {
					c.seriesCastCache.Set(cacheKey, &[]MediaCastMember{}, min(time.Minute, c.responseCacheTTL))
				}
				c.flightsMu.Unlock()
			}
			return nil, err
		}
		cast := normalizeAggregateCast(resp.Cast)
		if c.seriesCastCache != nil && c.responseCacheTTL > 0 {
			c.seriesCastCache.Set(cacheKey, &cast, c.responseCacheTTL)
		}
		return &cast, nil
	})
	if err != nil {
		return nil, err
	}
	cast, ok := value.(*[]MediaCastMember)
	if !ok {
		return nil, errors.New("tmdb: invalid cached series cast response")
	}
	return slices.Clone(*cast), nil
}

// normalizeAggregateCast turns a series' whole-run cast into a detail's
// cast: the people in the most episodes first, each with the character they
// played longest. Episode count rather than billing order, because an
// aggregate entry's order comes from single seasons, so a one-season guest
// can outrank a regular of twenty years. Billing order breaks ties, which
// keeps a new series (everyone in every episode) in billing order.
//
// Order in the result is the position in this list, so a client that sorts
// by it keeps the sequence.
func normalizeAggregateCast(cast []aggregateCastEntry) []MediaCastMember {
	// The decoded response belongs to this fetch.
	sorted := slices.DeleteFunc(cast, func(member aggregateCastEntry) bool {
		return strings.TrimSpace(member.Name) == ""
	})
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].TotalEpisodeCount != sorted[j].TotalEpisodeCount {
			return sorted[i].TotalEpisodeCount > sorted[j].TotalEpisodeCount
		}
		return sorted[i].Order < sorted[j].Order
	})
	if len(sorted) > maxCast {
		sorted = sorted[:maxCast]
	}
	var out []MediaCastMember
	for i, member := range sorted {
		// The most-credited role that names a character; the first listed
		// wins a tie.
		character, episodes := "", -1
		for _, role := range member.Roles {
			if name := strings.TrimSpace(role.Character); name != "" && role.EpisodeCount > episodes {
				character, episodes = name, role.EpisodeCount
			}
		}
		out = append(out, MediaCastMember{
			Name:        strings.TrimSpace(member.Name),
			Character:   character,
			ProfilePath: member.ProfilePath,
			Order:       i,
		})
	}
	return out
}

func pickDirector(crew []crewEntry) string {
	for _, member := range crew {
		if strings.EqualFold(member.Job, "Director") {
			return strings.TrimSpace(member.Name)
		}
	}
	return ""
}

// pickMovieCertification picks the US theatrical certification if available,
// then falls back to any non-empty US certification, then any non-empty
// certification at all. Type 3 is theatrical in TMDB's release-type taxonomy.
func pickMovieCertification(rd *releaseDatesResponse) string {
	if us := pickUSMovieContentRating(rd); us != "" {
		return us
	}
	if rd == nil {
		return ""
	}
	for _, country := range rd.Results {
		for _, entry := range country.ReleaseDates {
			if cert := strings.TrimSpace(entry.Certification); cert != "" {
				return cert
			}
		}
	}
	return ""
}

// pickUSMovieContentRating is the rating the TMDB metadata plugin stores for
// a movie: the first US theatrical (type 3) certification, else the first
// non-empty US certification, else "".
func pickUSMovieContentRating(rd *releaseDatesResponse) string {
	if rd == nil {
		return ""
	}
	var fallback string
	for _, country := range rd.Results {
		if !strings.EqualFold(country.ISO3166, "US") {
			continue
		}
		for _, entry := range country.ReleaseDates {
			cert := strings.TrimSpace(entry.Certification)
			if cert == "" {
				continue
			}
			if entry.Type == 3 {
				return cert
			}
			if fallback == "" {
				fallback = cert
			}
		}
	}
	return fallback
}

func pickTVRating(cr *contentRatingsResponse) string {
	if cr == nil {
		return ""
	}
	var fallback string
	for _, entry := range cr.Results {
		rating := strings.TrimSpace(entry.Rating)
		if rating == "" {
			continue
		}
		if strings.EqualFold(entry.ISO3166, "US") {
			return rating
		}
		if fallback == "" {
			fallback = rating
		}
	}
	return fallback
}

// GetExternalIDs fetches external IDs for a TMDB movie or TV entry.
// Uses the dedicated external_ids endpoint instead of append_to_response on
// the full detail, which would return a 100+ KB payload to extract a handful
// of identifiers.
func (c *Client) GetExternalIDs(ctx context.Context, mediaType string, id int) (*ExternalIDs, error) {
	path, err := externalIDsPath(mediaType, id)
	if err != nil {
		return nil, err
	}

	cacheKey := "external_ids:" + path
	if c.externalIDCache != nil {
		if cached, ok := c.externalIDCache.Get(cacheKey); ok {
			return cloneExternalIDs(cached), nil
		}
	}

	value, err := c.sharedFetch(ctx, cacheKey, func(ctx context.Context) (any, error) {
		if c.externalIDCache != nil {
			if cached, ok := c.externalIDCache.Get(cacheKey); ok {
				return cached, nil
			}
		}
		ids, err := c.fetchExternalIDs(ctx, path)
		if err != nil {
			return nil, err
		}
		cached := cloneExternalIDs(ids)
		if c.externalIDCache != nil && c.responseCacheTTL > 0 {
			c.externalIDCache.Set(cacheKey, cached, c.responseCacheTTL)
		}
		return cached, nil
	})
	if err != nil {
		return nil, err
	}
	ids, ok := value.(*ExternalIDs)
	if !ok {
		return nil, fmt.Errorf("tmdb: invalid cached external IDs response")
	}
	return cloneExternalIDs(ids), nil
}

// RefreshExternalIDs fetches an entry's external IDs from TMDB, skipping both
// the cache and any in-flight cached fetch, and caches the result. It serves
// callers acting on an ID that may have just been added on TMDB (for example an
// admin retrying a request after fixing it upstream).
func (c *Client) RefreshExternalIDs(ctx context.Context, mediaType string, id int) (*ExternalIDs, error) {
	path, err := externalIDsPath(mediaType, id)
	if err != nil {
		return nil, err
	}
	ids, err := c.fetchExternalIDs(ctx, path)
	if err != nil {
		return nil, err
	}
	if c.externalIDCache != nil && c.responseCacheTTL > 0 {
		c.externalIDCache.Set("external_ids:"+path, cloneExternalIDs(ids), c.responseCacheTTL)
	}
	return cloneExternalIDs(ids), nil
}

func externalIDsPath(mediaType string, id int) (string, error) {
	switch mediaType {
	case "movie":
		return fmt.Sprintf("/movie/%d/external_ids", id), nil
	case "tv":
		return fmt.Sprintf("/tv/%d/external_ids", id), nil
	default:
		return "", fmt.Errorf("tmdb: invalid media type: %q", mediaType)
	}
}

func cloneExternalIDs(ids *ExternalIDs) *ExternalIDs {
	if ids == nil {
		return nil
	}
	cloned := *ids
	return &cloned
}

// GetCertification returns the US content rating for a TMDB title ("PG-13",
// "TV-MA", ...), or "" when the title has no US certification. It uses the
// dedicated release_dates / content_ratings sub-resources instead of the full
// detail payload for the same reason GetExternalIDs does: the detail response
// is 100+ KB and cached only briefly, while these are a country list of a few
// KB.
//
// Unlike GetMediaDetail's display rating, this deliberately does NOT fall
// back to another country's certification: the value feeds the US-scale
// parental-control ladder, where a foreign "PG" (Canada, Australia, ...) is
// not evidence of US-PG content. No US entry means unresolved, which the
// ladder treats as fail-closed. mediaType accepts Silo-facing
// "movie"/"series" plus TMDB-facing "tv".
func (c *Client) GetCertification(ctx context.Context, mediaType string, id int) (string, error) {
	path, err := certificationPath(mediaType, id)
	if err != nil {
		return "", err
	}
	return c.cachedCertification(ctx, "certification:"+path, func(fetchCtx context.Context) (string, error) {
		return c.fetchCertification(fetchCtx, mediaType, path)
	})
}

// GetCertifications returns every country's certifications for a title,
// keyed by ISO 3166-1 code, from the same small sub-resource and cache as
// GetCertification. Request routing reads a title's own country's rating
// from it when the title has no US one; the parental-control path keeps to
// GetCertification.
func (c *Client) GetCertifications(ctx context.Context, mediaType string, id int) (map[string][]string, error) {
	path, err := certificationPath(mediaType, id)
	if err != nil {
		return nil, err
	}
	raw, err := c.cachedCertification(ctx, "certifications:"+path, func(fetchCtx context.Context) (string, error) {
		certs, err := c.fetchCertifications(fetchCtx, mediaType, path)
		if err != nil {
			return "", err
		}
		encoded, err := json.Marshal(certs)
		return string(encoded), err
	})
	if err != nil {
		return nil, err
	}
	var certs map[string][]string
	if err := json.Unmarshal([]byte(raw), &certs); err != nil {
		return nil, fmt.Errorf("tmdb: invalid cached certifications: %w", err)
	}
	return certs, nil
}

func certificationPath(mediaType string, id int) (string, error) {
	switch mediaType {
	case "movie":
		return fmt.Sprintf("/movie/%d/release_dates", id), nil
	case "series", "tv":
		return fmt.Sprintf("/tv/%d/content_ratings", id), nil
	default:
		return "", fmt.Errorf("tmdb: invalid media type: %q", mediaType)
	}
}

// cachedCertification fetches one certification value once across concurrent
// callers and caches it.
// sharedFlight is one fetch that concurrent callers of the same key share.
type sharedFlight struct {
	done    chan struct{}
	val     any
	err     error
	waiters int
	cancel  context.CancelFunc
}

// sharedFetch runs fetch once for every concurrent caller with key. The fetch
// is detached from the caller that started it, so one caller giving up (a
// closed page) does not fail another still waiting (a collection sync), and
// each caller stops waiting when its own context ends. Once every caller has
// given up, the fetch is canceled, so an abandoned fetch does not keep waiting
// for the shared request budget.
func (c *Client) sharedFetch(ctx context.Context, key string, fetch func(context.Context) (any, error)) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.flightsMu.Lock()
	f := c.flights[key]
	if f == nil {
		// No deadline of its own: the fetch lasts as long as someone waits
		// for it, so a long Retry-After or budget wait is cut short only
		// when every caller has given up.
		fetchCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		f = &sharedFlight{done: make(chan struct{}), cancel: cancel}
		if c.flights == nil {
			c.flights = make(map[string]*sharedFlight)
		}
		c.flights[key] = f
		go func() {
			defer cancel()
			f.val, f.err = fetch(fetchCtx)
			c.endFlight(key, f)
			close(f.done)
		}()
	}
	f.waiters++
	c.flightsMu.Unlock()

	select {
	case <-f.done:
		return f.val, f.err
	case <-ctx.Done():
		c.flightsMu.Lock()
		f.waiters--
		if f.waiters == 0 {
			// Nobody waits any more. A caller arriving after this starts a
			// new fetch rather than joining a canceled one.
			f.cancel()
			if c.flights[key] == f {
				delete(c.flights, key)
			}
		}
		c.flightsMu.Unlock()
		return nil, ctx.Err()
	}
}

func (c *Client) endFlight(key string, f *sharedFlight) {
	c.flightsMu.Lock()
	defer c.flightsMu.Unlock()
	if c.flights[key] == f {
		delete(c.flights, key)
	}
}

func (c *Client) cachedCertification(ctx context.Context, cacheKey string, fetch func(context.Context) (string, error)) (string, error) {
	if c.certificationCache != nil {
		if cached, ok := c.certificationCache.Get(cacheKey); ok {
			return cached, nil
		}
	}

	// DoChan + select rather than Do: the shared fetch must survive any one
	// caller's disconnect (it runs detached with its own bound), while each
	// caller must still be able to stop waiting on its own cancellation
	// instead of being pinned for up to the fetch timeout.
	resultCh := c.cacheGroup.DoChan(cacheKey, func() (any, error) {
		if c.certificationCache != nil {
			if cached, ok := c.certificationCache.Get(cacheKey); ok {
				return cached, nil
			}
		}
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sharedFetchTimeout)
		defer cancel()
		cert, err := fetch(fetchCtx)
		if err != nil {
			return nil, err
		}
		// "" (no certification on TMDB) is cached too: it is by far the most
		// common case and refetching it on every page load would defeat the
		// cache exactly where fail-closed filtering needs it most.
		if c.certificationCache != nil {
			c.certificationCache.Set(cacheKey, cert, certificationCacheTTL)
		}
		return cert, nil
	})
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case result := <-resultCh:
		if result.Err != nil {
			return "", result.Err
		}
		cert, ok := result.Val.(string)
		if !ok {
			return "", fmt.Errorf("tmdb: invalid cached certification response")
		}
		return cert, nil
	}
}

func (c *Client) fetchCertifications(ctx context.Context, mediaType, path string) (map[string][]string, error) {
	if mediaType == "movie" {
		var resp releaseDatesResponse
		if err := c.doGet(ctx, path, &resp); err != nil {
			return nil, err
		}
		return movieCertifications(&resp), nil
	}
	var resp contentRatingsResponse
	if err := c.doGet(ctx, path, &resp); err != nil {
		return nil, err
	}
	return tvCertifications(&resp), nil
}

// USCertificationFrom picks the US rating out of GetCertifications' answer
// the way GetCertification does: the strictest recognized movie
// certification, a series' first rating.
func USCertificationFrom(mediaType string, certs map[string][]string) string {
	us := certs["US"]
	if mediaType != "movie" {
		if len(us) > 0 {
			return us[0]
		}
		return ""
	}
	var picked string
	pickedRank := -1
	for _, cert := range us {
		if rank := usCertificationRank[strings.ToUpper(cert)]; rank > pickedRank || picked == "" {
			picked, pickedRank = cert, rank
		}
	}
	return picked
}

// movieCertifications lists each country's non-empty certifications, in
// TMDB's order, without repeats.
func movieCertifications(rd *releaseDatesResponse) map[string][]string {
	out := map[string][]string{}
	if rd == nil {
		return out
	}
	for _, country := range rd.Results {
		code := strings.ToUpper(strings.TrimSpace(country.ISO3166))
		for _, entry := range country.ReleaseDates {
			if cert := strings.TrimSpace(entry.Certification); code != "" && cert != "" && !slices.Contains(out[code], cert) {
				out[code] = append(out[code], cert)
			}
		}
	}
	return out
}

// tvCertifications lists each country's non-empty rating.
func tvCertifications(cr *contentRatingsResponse) map[string][]string {
	out := map[string][]string{}
	if cr == nil {
		return out
	}
	for _, entry := range cr.Results {
		code := strings.ToUpper(strings.TrimSpace(entry.ISO3166))
		if rating := strings.TrimSpace(entry.Rating); code != "" && rating != "" && !slices.Contains(out[code], rating) {
			out[code] = append(out[code], rating)
		}
	}
	return out
}

func (c *Client) fetchCertification(ctx context.Context, mediaType, path string) (string, error) {
	if mediaType == "movie" {
		var resp releaseDatesResponse
		if err := c.doGet(ctx, path, &resp); err != nil {
			return "", err
		}
		return pickUSMovieCertification(&resp), nil
	}
	var resp contentRatingsResponse
	if err := c.doGet(ctx, path, &resp); err != nil {
		return "", err
	}
	return pickUSTVRating(&resp), nil
}

// usCertificationRank orders US movie certifications for strictest-wins
// resolution across multiple release entries. Mirrors TMDB's own
// /certification/movie/list ordering. Unknown strings (including "NR") rank
// -1 and lose to any recognized rating; a title with ONLY unknown/NR entries
// resolves to that string and fails closed downstream.
var usCertificationRank = map[string]int{
	"G": 1, "PG": 2, "PG-13": 3, "R": 4, "NC-17": 5,
}

// pickUSMovieCertification is the enforcement-path variant of
// pickMovieCertification: US entries only, no foreign fallback. A title can
// carry several US entries whose certifications disagree — festival "NR" next
// to a theatrical "PG-13", or re-releases rated "PG" and "R" — and TMDB's
// entry order is not meaningful, so the STRICTEST recognized rating wins:
// enforcement must not admit a title on its most lenient certificate.
func pickUSMovieCertification(rd *releaseDatesResponse) string {
	if rd == nil {
		return ""
	}
	var picked string
	pickedRank := -1
	for _, country := range rd.Results {
		if !strings.EqualFold(country.ISO3166, "US") {
			continue
		}
		for _, entry := range country.ReleaseDates {
			cert := strings.TrimSpace(entry.Certification)
			if cert == "" {
				continue
			}
			rank := usCertificationRank[strings.ToUpper(cert)] // unknown -> 0
			if rank > pickedRank || picked == "" {
				picked = cert
				pickedRank = rank
			}
		}
	}
	return picked
}

// pickUSTVRating is the enforcement-path variant of pickTVRating: US only.
func pickUSTVRating(cr *contentRatingsResponse) string {
	if cr == nil {
		return ""
	}
	for _, entry := range cr.Results {
		if strings.EqualFold(entry.ISO3166, "US") {
			if rating := strings.TrimSpace(entry.Rating); rating != "" {
				return rating
			}
		}
	}
	return ""
}

// External ID sources accepted by FindByExternalID.
const (
	ExternalSourceIMDb = "imdb_id"
	ExternalSourceTVDB = "tvdb_id"
)

// FindByExternalID looks a title up by another provider's ID through TMDB's
// /find/{external_id} endpoint. source is ExternalSourceIMDb or
// ExternalSourceTVDB. It returns every movie and series TMDB lists for the
// ID, with Silo-facing media types ("movie", "series"); no result is an empty
// slice, not an error. Results are not cached: callers use it to recover a
// title whose TMDB ID stopped resolving, which is rare and wants a fresh
// answer. Repeated matching uses FindByExternalIDCached.
func (c *Client) FindByExternalID(ctx context.Context, source, externalID string) ([]MediaResult, error) {
	path, err := findPath(source, externalID)
	if err != nil {
		return nil, err
	}
	return c.fetchFind(ctx, path)
}

// FindByExternalIDCached is FindByExternalID for lookups that recur, such as
// matching every sync's list entries against the same catalog titles. It
// serves a cached answer for the response cache TTL, and concurrent lookups of
// one ID share a single request.
func (c *Client) FindByExternalIDCached(ctx context.Context, source, externalID string) ([]MediaResult, error) {
	path, err := findPath(source, externalID)
	if err != nil {
		return nil, err
	}
	cacheKey := "find:" + path
	if c.findCache != nil {
		if cached, ok := c.findCache.Get(cacheKey); ok {
			return slices.Clone(*cached), nil
		}
	}
	// The fetch below outlives its caller, so a caller that has already
	// stopped must not start one; a canceled sync would otherwise leave a
	// detached request behind for every title it had left.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// DoChan + select, as in cachedCertification: the shared fetch runs
	// detached with its own bound, so one caller's cancellation cannot fail
	// another sync's lookup, and each caller still stops waiting on its own
	// cancellation.
	resultCh := c.cacheGroup.DoChan(cacheKey, func() (any, error) {
		if c.findCache != nil {
			if cached, ok := c.findCache.Get(cacheKey); ok {
				return *cached, nil
			}
		}
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sharedFetchTimeout)
		defer cancel()
		results, err := c.fetchFind(fetchCtx, path)
		if err != nil {
			return nil, err
		}
		if c.findCache != nil && c.responseCacheTTL > 0 {
			cached := slices.Clone(results)
			c.findCache.Set(cacheKey, &cached, c.responseCacheTTL)
		}
		return results, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-resultCh:
		if result.Err != nil {
			return nil, result.Err
		}
		results, ok := result.Val.([]MediaResult)
		if !ok {
			return nil, errors.New("tmdb: invalid cached find response")
		}
		return slices.Clone(results), nil
	}
}

func findPath(source, externalID string) (string, error) {
	externalID = strings.TrimSpace(externalID)
	if externalID == "" {
		return "", errors.New("tmdb: external id must not be empty")
	}
	switch source {
	case ExternalSourceIMDb, ExternalSourceTVDB:
	default:
		return "", fmt.Errorf("tmdb: invalid external source %q", source)
	}
	return "/find/" + url.PathEscape(externalID) + "?external_source=" + url.QueryEscape(source), nil
}

func (c *Client) fetchFind(ctx context.Context, path string) ([]MediaResult, error) {
	var resp findResponse
	if err := c.doGet(ctx, path, &resp); err != nil {
		return nil, err
	}
	out := make([]MediaResult, 0, len(resp.MovieResults)+len(resp.TVResults))
	for _, item := range resp.MovieResults {
		out = append(out, movieResult(item))
	}
	for _, item := range resp.TVResults {
		out = append(out, tvResult(item))
	}
	return out, nil
}

func (c *Client) fetchExternalIDs(ctx context.Context, path string) (*ExternalIDs, error) {
	var resp ExternalIDs
	if err := c.doGet(ctx, path, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

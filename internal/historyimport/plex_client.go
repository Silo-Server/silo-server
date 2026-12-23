package historyimport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/netguard"
)

const (
	plexClientIdentifier = "silo-history-import"
	plexProduct          = "Silo"
	plexVersion          = "1.0.0"
	plexTVBaseURL        = "https://plex.tv"
	// plexDiscoverBaseURL hosts account-level metadata (the user's
	// watchlist), which lives on plex.tv infrastructure rather than the PMS.
	plexDiscoverBaseURL = "https://discover.provider.plex.tv"
	plexPageSize        = 500
	// plexWatchlistPageSize is deliberately smaller: the discover API
	// rejects the PMS page size with 400 "Invalid value provided for
	// x-plex-container-size!".
	plexWatchlistPageSize = 100
	// plexMetadataBatchSize caps how many rating keys one /library/metadata/{a,b,c}
	// request carries. The PMS accepts comma-separated keys; batching keeps a
	// history sweep of thousands of id-less items to a handful of requests under
	// the shared upstream rate limit. Full movie metadata is heavy: on a loaded
	// PMS 1.43 server a cold batch of 50 movies took over 40s, past the client
	// timeout, so batches stay small enough to finish well inside it.
	plexMetadataBatchSize = 20
)

type PlexClient struct {
	httpClient *http.Client
	limiter    *upstreamRateLimiter
	// discoverBaseURL is overridable for tests; empty means the real host.
	discoverBaseURL string
}

type PlexAccount struct {
	ID    int    `json:"id"`
	Title string `json:"title"`
}

func NewPlexClient() *PlexClient {
	httpClient := netguard.NewClient(30 * time.Second)
	httpClient.CheckRedirect = checkPlexRedirect
	return &PlexClient{
		httpClient: httpClient,
		limiter:    sharedHistoryImportUpstreamLimiter,
	}
}

// checkPlexRedirect bounds the redirect chain and drops the Plex credential
// once the chain leaves the host it was sent to.
//
// net/http strips Authorization, Cookie, and WWW-Authenticate across a
// cross-host redirect but knows nothing about X-Plex-Token, so a redirect from
// a user-supplied or advertised Plex address to another host would otherwise
// hand that host the user's token. Same-host redirects (including a port
// change) keep it.
//
// The comparison is against via[0], not the previous hop: net/http re-copies
// the original request's headers onto every redirect, so deleting the header
// here clears it for this hop alone. A chain that leaves the origin host and
// then redirects within the new host would otherwise get the token back.
//
// A redirect from HTTPS to cleartext HTTP drops the token too, even on the
// same host, so a token sent over an encrypted connection never follows a
// downgrade.
func checkPlexRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 Plex redirects")
	}
	if len(via) == 0 {
		return nil
	}
	origin := via[0].URL
	downgrade := strings.EqualFold(origin.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https")
	if downgrade || !strings.EqualFold(origin.Hostname(), req.URL.Hostname()) {
		req.Header.Del("X-Plex-Token")
	}
	return nil
}

func (c *PlexClient) CreatePin(ctx context.Context) (pinID int, pinCode string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, plexTVBaseURL+"/api/v2/pins", strings.NewReader("strong=true"))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	c.setPlexHeaders(req, "")
	var resp struct {
		ID   int    `json:"id"`
		Code string `json:"code"`
	}
	if err := c.doJSON(req, &resp); err != nil {
		return 0, "", fmt.Errorf("creating Plex pin: %w", err)
	}
	if resp.ID == 0 || resp.Code == "" {
		return 0, "", fmt.Errorf("creating Plex pin: empty pin response")
	}
	return resp.ID, resp.Code, nil
}

func (c *PlexClient) CheckPin(ctx context.Context, pinID int) (authToken string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/api/v2/pins/%d", plexTVBaseURL, pinID), nil)
	if err != nil {
		return "", err
	}
	c.setPlexHeaders(req, "")
	var resp struct {
		AuthToken string `json:"authToken"`
	}
	if err := c.doJSON(req, &resp); err != nil {
		return "", fmt.Errorf("checking Plex pin: %w", err)
	}
	return resp.AuthToken, nil
}

type plexResourceEntry struct {
	Name             string `json:"name"`
	Product          string `json:"product"`
	ClientIdentifier string `json:"clientIdentifier"`
	Provides         string `json:"provides"`
	OwnerID          *int   `json:"ownerId"`
	Owned            bool   `json:"owned"`
	AccessToken      string `json:"accessToken"`
	Connections      []struct {
		Protocol string `json:"protocol"`
		Address  string `json:"address"`
		Port     int    `json:"port"`
		URI      string `json:"uri"`
		Local    bool   `json:"local"`
	} `json:"connections"`
}

func (c *PlexClient) GetResources(ctx context.Context, token string) ([]PlexServer, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, plexTVBaseURL+"/api/v2/resources?includeHttps=1&includeRelay=1", nil)
	if err != nil {
		return nil, err
	}
	c.setPlexHeaders(req, token)
	var entries []plexResourceEntry
	if err := c.doJSON(req, &entries); err != nil {
		return nil, fmt.Errorf("listing Plex resources: %w", err)
	}
	var servers []PlexServer
	for _, entry := range entries {
		if !strings.Contains(entry.Provides, "server") {
			continue
		}
		server := PlexServer{
			Name:             entry.Name,
			ClientIdentifier: entry.ClientIdentifier,
			AccessToken:      entry.AccessToken,
			ConnectionURLs:   make([]string, 0, len(entry.Connections)),
			Owned:            entry.Owned,
		}
		for _, conn := range entry.Connections {
			server.ConnectionURLs = append(server.ConnectionURLs, conn.URI)
			if conn.Local {
				server.LocalURL = conn.URI
				server.HasLocalURL = true
			} else {
				server.RemoteURL = conn.URI
				server.HasRemoteURL = true
			}
		}
		servers = append(servers, server)
	}
	return servers, nil
}

func (c *PlexClient) GetCurrentUser(ctx context.Context, token string) (*PlexAccount, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, plexTVBaseURL+"/api/v2/user", nil)
	if err != nil {
		return nil, err
	}
	c.setPlexHeaders(req, token)
	var account PlexAccount
	if err := c.doJSON(req, &account); err != nil {
		return nil, fmt.Errorf("getting current Plex user: %w", err)
	}
	if account.ID == 0 {
		return nil, fmt.Errorf("getting current Plex user: empty user response")
	}
	return &account, nil
}

type plexMediaContainerBody struct {
	Size      int        `json:"size"`
	TotalSize int        `json:"totalSize"`
	Offset    int        `json:"offset"`
	Metadata  []PlexItem `json:"Metadata"`
	// Video mirrors Metadata: the discover API inconsistently keys some
	// responses on "Video" instead of "Metadata" (movie items in
	// particular), so both must be decoded.
	Video     []PlexItem `json:"Video"`
	Directory []struct {
		Key   string `json:"key"`
		Type  string `json:"type"`
		Title string `json:"title"`
	} `json:"Directory"`
}

type plexMediaContainer struct {
	MediaContainer plexMediaContainerBody `json:"MediaContainer"`
}

// items returns the container's media entries regardless of whether the
// upstream keyed them on "Metadata" or "Video".
func (c *plexMediaContainer) items() []PlexItem {
	if len(c.MediaContainer.Metadata) > 0 {
		return c.MediaContainer.Metadata
	}
	return c.MediaContainer.Video
}

type PlexItem struct {
	RatingKey            string    `json:"ratingKey"`
	Key                  string    `json:"key"`
	Type                 string    `json:"type"`
	Title                string    `json:"title"`
	GrandparentTitle     string    `json:"grandparentTitle"`
	GrandparentRatingKey string    `json:"grandparentRatingKey"`
	ParentIndex          int       `json:"parentIndex"`
	Index                int       `json:"index"`
	Year                 int       `json:"year"`
	Duration             int64     `json:"duration"`
	ViewOffset           int64     `json:"viewOffset"`
	ViewCount            int       `json:"viewCount"`
	LastViewedAt         int64     `json:"lastViewedAt"`
	Guid                 PlexGuids `json:"Guid"`
	// UserRating is the token's account's own rating, from 0 to 10, and
	// LastRatedAt when it was made. Plex reports them only for that account.
	UserRating  float64 `json:"userRating"`
	LastRatedAt int64   `json:"lastRatedAt"`
}

func (item PlexItem) retainedSize() int64 {
	return sizeOf[PlexItem]() + stringBytes(item.RatingKey, item.Key, item.Type, item.Title, item.GrandparentTitle, item.GrandparentRatingKey) + item.Guid.retainedSize()
}

type PlexGuid struct {
	ID string `json:"id"`
}

type PlexGuids []PlexGuid

func (g PlexGuids) retainedSize() int64 {
	size := int64(len(g)) * sizeOf[PlexGuid]()
	for _, guid := range g {
		size += int64(len(guid.ID))
	}
	return size
}

func (g *PlexGuids) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		*g = nil
		return nil
	}

	var single string
	if err := json.Unmarshal(data, &single); err == nil {
		// The copy keeps a kept item from holding the padding it was not charged for.
		single = strings.Clone(strings.TrimSpace(single))
		if single == "" {
			*g = nil
			return nil
		}
		*g = PlexGuids{{ID: single}}
		return nil
	}

	var many []PlexGuid
	if err := json.Unmarshal(data, &many); err == nil {
		*g = PlexGuids(many)
		return nil
	}

	return fmt.Errorf("unsupported Plex Guid payload: %s", string(data))
}

func (c *PlexClient) FetchLibrarySections(ctx context.Context, baseURL, token string) ([]struct{ Key, Type, Title string }, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/library/sections", nil)
	if err != nil {
		return nil, err
	}
	c.setPlexHeaders(req, token)
	// Decoded through a pointer so an absent MediaContainer is distinguishable
	// from an empty one: a stale reverse proxy that answers 200 with unrelated
	// JSON would otherwise decode into a zero container, win the connection
	// race against the real server, and import no history at all.
	var container struct {
		MediaContainer *plexMediaContainerBody `json:"MediaContainer"`
	}
	if err := c.doJSON(req, &container); err != nil {
		return nil, fmt.Errorf("fetching Plex library sections: %w", err)
	}
	if container.MediaContainer == nil {
		return nil, fmt.Errorf("fetching Plex library sections: response is missing MediaContainer")
	}
	var sections []struct{ Key, Type, Title string }
	for _, dir := range container.MediaContainer.Directory {
		sections = append(sections, struct{ Key, Type, Title string }{dir.Key, dir.Type, dir.Title})
	}
	return sections, nil
}

// Plex section listings. Watched items include titles marked watched without
// playback. In-progress items have a saved resume position; unlike
// /library/onDeck that has no Continue Watching age window and never adds
// unstarted next-up episodes.
const (
	plexSectionExcludedElements = "Media,Genre,Role,Director,Writer,Country,Rating"
	plexSectionExcludedFields   = "summary,thumb,art,grandparentArt,grandparentThumb,parentThumb,tagline"

	plexFilterWatched    = "unwatched"
	plexFilterInProgress = "inProgress"
	// plexFilterRated keeps items the account rated: Plex reads
	// "userRating>>=0" as a rating greater than zero.
	plexFilterRated = "userRating>>"
)

func plexFilterValue(filterKey string) string {
	switch filterKey {
	case plexFilterWatched, plexFilterRated:
		return "0"
	case plexFilterInProgress:
		return "1"
	}
	return ""
}

// forEachSectionPage visits a section listing page by page, starting at
// offset. visit gets each page and the offset it started at.
func (c *PlexClient) forEachSectionPage(ctx context.Context, baseURL, token, sectionKey string, mediaType int, filterKey string, offset int, visit func(items []PlexItem, pageStart int) error) error {
	var budget listingBudget
	for {
		if err := budget.startPage(); err != nil {
			return fmt.Errorf("fetching Plex section items (section %s, type %d): %w", sectionKey, mediaType, err)
		}
		query := url.Values{}
		query.Set("type", strconv.Itoa(mediaType))
		if filterKey != "" {
			query.Set(filterKey, plexFilterValue(filterKey))
		}
		query.Set("includeGuids", "1")
		// Only watch state and ids are read; Plex answers the page without the
		// rest, which also makes a page cheaper for it to build.
		query.Set("excludeElements", plexSectionExcludedElements)
		query.Set("excludeFields", plexSectionExcludedFields)
		query.Set("X-Plex-Container-Start", strconv.Itoa(offset))
		query.Set("X-Plex-Container-Size", strconv.Itoa(plexPageSize))
		reqURL := fmt.Sprintf("%s/library/sections/%s/all?%s", baseURL, url.PathEscape(sectionKey), query.Encode())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if err != nil {
			return err
		}
		c.setPlexHeaders(req, token)
		var container plexMediaContainer
		err = c.doJSONWithBudget(req, &container, &budget)
		if err == nil {
			err = budget.addItems(len(container.items()))
		}
		if err != nil {
			return fmt.Errorf("fetching Plex section items (section %s, type %d, offset %d): %w", sectionKey, mediaType, offset, err)
		}
		pageItems := container.items()
		if err := visit(pageItems, offset); err != nil {
			return err
		}
		offset += len(pageItems)
		if offset >= container.MediaContainer.TotalSize || len(pageItems) == 0 {
			return nil
		}
	}
}

// fetchInProgressItems reads a section's in-progress list, which is held for
// the watched listing to merge against.
func (c *PlexClient) fetchInProgressItems(ctx context.Context, baseURL, token, sectionKey string, mediaType int) ([]PlexItem, error) {
	var items []PlexItem
	err := c.forEachSectionPage(ctx, baseURL, token, sectionKey, mediaType, plexFilterInProgress, 0, collectHeld(ctx, &items))
	if err != nil {
		releaseItems(ctx, items)
		return nil, err
	}
	return items, nil
}

// FetchWatchlist pages through the user's account-level watchlist on the
// Plex discover API. It authenticates with the plex.tv ACCOUNT token (from
// the PIN/OAuth session), not a server access token: the watchlist belongs
// to the account, not to any PMS.
//
// The discover listing does not honor includeGuids, so items usually arrive
// without external ids. Each id-less item gets a follow-up per-item metadata
// fetch to resolve its Guid array; failures there degrade to warnings so the
// remaining watchlist items can still import.
func (c *PlexClient) FetchWatchlist(ctx context.Context, accountToken string) ([]PlexItem, []string, error) {
	base := c.discoverBaseURL
	if base == "" {
		base = plexDiscoverBaseURL
	}
	var allItems []PlexItem
	var budget listingBudget
	offset := 0
	for {
		if err := budget.startPage(); err != nil {
			return nil, nil, fmt.Errorf("fetching Plex watchlist: %w", err)
		}
		query := url.Values{}
		query.Set("includeGuids", "1")
		query.Set("X-Plex-Container-Start", strconv.Itoa(offset))
		query.Set("X-Plex-Container-Size", strconv.Itoa(plexWatchlistPageSize))
		reqURL := fmt.Sprintf("%s/library/sections/watchlist/all?%s", base, query.Encode())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if err != nil {
			return nil, nil, err
		}
		c.setPlexHeaders(req, accountToken)
		var container plexMediaContainer
		err = c.doJSONWithBudget(req, &container, &budget)
		if err == nil {
			err = budget.addItems(len(container.items()))
		}
		if err == nil {
			err = retainItems(ctx, container.items())
		}
		if err != nil {
			return nil, nil, fmt.Errorf("fetching Plex watchlist (offset %d): %w", offset, err)
		}
		items := container.items()
		allItems = append(allItems, items...)
		offset += len(items)
		if offset >= container.MediaContainer.TotalSize || len(items) == 0 {
			break
		}
	}

	var warnings []string
	var firstErr error
	unresolved := 0
	attempted := 0
	failureStreak := 0
	gaveUp := false
	unreached := 0
	for i := range allItems {
		if hasMatchablePlexGuid(allItems[i].Guid) {
			continue
		}
		attempted++
		if gaveUp {
			// The lookup gave up below; still count what it never asked about so
			// the warning names every item that stays unmatched.
			unreached++
			unresolved++
			continue
		}
		detail, err := c.fetchWatchlistItemMetadata(ctx, base, accountToken, allItems[i].RatingKey)
		// Unlike other lookup failures, a source over the size limits fails the run.
		if errors.Is(err, ErrUpstreamResponseTooLarge) {
			return nil, nil, err
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
		if err != nil || detail == nil {
			unresolved++
			// A 404 means that one entry is gone; anything else (auth, outage,
			// timeout) repeats on every remaining entry, so stop asking.
			if err != nil && !isPlexHTTPStatus(err, http.StatusNotFound) {
				failureStreak++
				gaveUp = failureStreak >= plexMetadataFailureStreakLimit
			} else {
				failureStreak = 0
			}
			continue
		}
		failureStreak = 0
		allItems[i].Guid, allItems[i].Year = applyPlexMetadataFallback(
			allItems[i].Guid, allItems[i].Year, detail)
		if !hasMatchablePlexGuid(allItems[i].Guid) {
			unresolved++
		}
	}
	// Giving up on the last unresolved item skipped nothing, so it is not an
	// early stop the run has to explain.
	aborted := unreached > 0
	if aborted {
		slog.WarnContext(ctx, "plex history import: giving up on watchlist metadata after repeated failures",
			"component", "historyimport", "unreached", unreached, "attempted", attempted, "error", firstErr)
	}
	if unresolved > 0 {
		warnings = append(warnings, plexUnresolvedIDsWarning(plexWatchlistIDScope, "items", unresolved, attempted, firstErr, aborted))
	}
	return allItems, warnings, nil
}

// fetchWatchlistItemMetadata resolves one watchlist entry's full metadata
// (including its external-id Guid array) from the discover API.
func (c *PlexClient) fetchWatchlistItemMetadata(ctx context.Context, base, accountToken, ratingKey string) (*PlexItem, error) {
	reqURL := fmt.Sprintf("%s/library/metadata/%s", base, url.PathEscape(ratingKey))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	c.setPlexHeaders(req, accountToken)
	var container plexMediaContainer
	if err := c.doJSON(req, &container); err != nil {
		return nil, fmt.Errorf("fetching Plex watchlist metadata for %s: %w", ratingKey, err)
	}
	items := container.items()
	if len(items) == 0 {
		return nil, nil
	}
	if err := retainItems(ctx, items[:1]); err != nil {
		return nil, err
	}
	return &items[0], nil
}

func (c *PlexClient) FetchMetadata(ctx context.Context, baseURL, token, ratingKey string) (*PlexItem, error) {
	items, err := c.FetchMetadataBatch(ctx, baseURL, token, []string{ratingKey})
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, nil
	}
	return &items[0], nil
}

// FetchMetadataBatch fetches full metadata for several rating keys in one request
// (GET /library/metadata/{k1,k2,...}). Keys the server no longer knows are simply
// absent from the result; callers match returned items on RatingKey.
func (c *PlexClient) FetchMetadataBatch(ctx context.Context, baseURL, token string, ratingKeys []string) ([]PlexItem, error) {
	if len(ratingKeys) == 0 {
		return nil, nil
	}
	escaped := make([]string, len(ratingKeys))
	for i, key := range ratingKeys {
		escaped[i] = url.PathEscape(key)
	}
	reqURL := fmt.Sprintf("%s/library/metadata/%s?includeGuids=1", baseURL, strings.Join(escaped, ","))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	c.setPlexHeaders(req, token)
	var container plexMediaContainer
	if err := c.doJSON(req, &container); err != nil {
		return nil, fmt.Errorf("fetching Plex metadata for %s: %w", strings.Join(ratingKeys, ","), err)
	}
	return keepRequested(container.items(), ratingKeys, func(item PlexItem) string { return item.RatingKey }), nil
}

// Authenticate exchanges Plex account credentials for an auth token via plex.tv.
func (c *PlexClient) Authenticate(ctx context.Context, username, password string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, plexTVBaseURL+"/users/sign_in.json", nil)
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(username, password)
	c.setPlexHeaders(req, "")
	var resp struct {
		User struct {
			AuthToken string `json:"authToken"`
		} `json:"user"`
	}
	if err := c.doJSON(req, &resp); err != nil {
		return "", fmt.Errorf("authenticating with Plex: %w", err)
	}
	if resp.User.AuthToken == "" {
		return "", fmt.Errorf("authenticating with Plex: no auth token in response")
	}
	return resp.User.AuthToken, nil
}

func (c *PlexClient) setPlexHeaders(req *http.Request, token string) {
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Plex-Client-Identifier", plexClientIdentifier)
	req.Header.Set("X-Plex-Product", plexProduct)
	req.Header.Set("X-Plex-Version", plexVersion)
	if token != "" {
		req.Header.Set("X-Plex-Token", token)
	}
}

func (c *PlexClient) doJSON(req *http.Request, out any) error {
	return c.doJSONWithBudget(req, out, nil)
}

// doJSONWithBudget is doJSON for one page of a listing; budget may be nil.
func (c *PlexClient) doJSONWithBudget(req *http.Request, out any, budget *listingBudget) error {
	if err := c.limiter.Wait(req.Context(), req.URL); err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body := readUpstreamErrorBody(resp.Body)
		return &plexHTTPError{StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(body))}
	}
	if out == nil {
		discardUpstreamBody(resp.Body)
		return nil
	}
	return decodeUpstreamJSON(req.Context(), resp.Body, out, budget)
}

type plexHTTPError struct {
	StatusCode int
	Body       string
}

func isPlexHTTPStatus(err error, statusCode int) bool {
	var httpErr *plexHTTPError
	return errors.As(err, &httpErr) && httpErr.StatusCode == statusCode
}

func (e *plexHTTPError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("plex http %d", e.StatusCode)
	}
	return fmt.Sprintf("plex http %d: %s", e.StatusCode, e.Body)
}

// ListAccounts returns all user accounts that have access to the Plex Media Server.
// Requires an admin token for the server.
func (c *PlexClient) ListAccounts(ctx context.Context, baseURL, token string) ([]ExternalUser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/accounts", nil)
	if err != nil {
		return nil, err
	}
	c.setPlexHeaders(req, token)
	var container struct {
		MediaContainer struct {
			Account []struct {
				ID         int    `json:"id"`
				Name       string `json:"name"`
				Home       bool   `json:"home"`
				Guest      bool   `json:"guest"`
				Restricted bool   `json:"restricted"`
			} `json:"Account"`
		} `json:"MediaContainer"`
	}
	if err := c.doJSON(req, &container); err != nil {
		return nil, fmt.Errorf("listing Plex accounts: %w", err)
	}
	result := make([]ExternalUser, 0, len(container.MediaContainer.Account))
	for _, a := range container.MediaContainer.Account {
		if a.ID == 0 {
			continue
		}
		result = append(result, ExternalUser{
			ID:         strconv.Itoa(a.ID),
			Name:       a.Name,
			Home:       a.Home,
			Guest:      a.Guest,
			Restricted: a.Restricted,
		})
	}
	return result, nil
}

// PlexHistoryItem is a single entry from the PMS session history endpoint.
// It shares fields with plexItem but comes from the history API rather than the library API.
// History rows are sparse: PMS 1.43 sends no Guid, year, duration, or
// grandparentRatingKey, only grandparentKey (/library/metadata/{key}).
type PlexHistoryItem struct {
	RatingKey            string    `json:"ratingKey"`
	Key                  string    `json:"key"`
	Type                 string    `json:"type"`
	Title                string    `json:"title"`
	GrandparentTitle     string    `json:"grandparentTitle"`
	GrandparentKey       string    `json:"grandparentKey"`
	GrandparentRatingKey string    `json:"grandparentRatingKey"`
	ParentIndex          int       `json:"parentIndex"`
	Index                int       `json:"index"`
	Year                 int       `json:"year"`
	Duration             int64     `json:"duration"`
	ViewedAt             int64     `json:"viewedAt"`
	AccountID            int       `json:"accountID"`
	Guid                 PlexGuids `json:"Guid"`
}

func (item PlexHistoryItem) retainedSize() int64 {
	return sizeOf[PlexHistoryItem]() + stringBytes(item.RatingKey, item.Key, item.Type, item.Title, item.GrandparentTitle, item.GrandparentKey, item.GrandparentRatingKey) + item.Guid.retainedSize()
}

// forEachUserHistoryPage visits a Plex account's watch history, newest play
// first, page by page from offset. Requires an admin token.
func (c *PlexClient) forEachUserHistoryPage(ctx context.Context, baseURL, token, accountID string, offset int, visit func(items []PlexHistoryItem, pageStart int) error) error {
	var budget listingBudget
	for {
		if err := budget.startPage(); err != nil {
			return fmt.Errorf("fetching Plex user history (account %s): %w", accountID, err)
		}
		query := url.Values{}
		query.Set("accountID", accountID)
		query.Set("sort", "viewedAt:desc")
		query.Set("includeGuids", "1")
		query.Set("X-Plex-Container-Start", strconv.Itoa(offset))
		query.Set("X-Plex-Container-Size", strconv.Itoa(plexPageSize))
		reqURL := fmt.Sprintf("%s/status/sessions/history/all?%s", strings.TrimRight(baseURL, "/"), query.Encode())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if err != nil {
			return err
		}
		c.setPlexHeaders(req, token)
		var container struct {
			MediaContainer struct {
				Size      int               `json:"size"`
				TotalSize int               `json:"totalSize"`
				Metadata  []PlexHistoryItem `json:"Metadata"`
			} `json:"MediaContainer"`
		}
		err = c.doJSONWithBudget(req, &container, &budget)
		if err == nil {
			err = budget.addItems(len(container.MediaContainer.Metadata))
		}
		if err != nil {
			return fmt.Errorf("fetching Plex user history (account %s, offset %d): %w", accountID, offset, err)
		}
		page := container.MediaContainer.Metadata
		for i := range page {
			if page[i].GrandparentRatingKey == "" {
				page[i].GrandparentRatingKey = plexRatingKeyFromMetadataPath(page[i].GrandparentKey)
			}
		}
		if err := visit(page, offset); err != nil {
			return err
		}
		offset += len(page)
		if offset >= container.MediaContainer.TotalSize || len(page) == 0 {
			return nil
		}
	}
}

// plexRatingKeyFromMetadataPath returns the rating key of a PMS metadata path
// such as "/library/metadata/4000", or "" for any other shape.
func plexRatingKeyFromMetadataPath(path string) string {
	key, ok := strings.CutPrefix(path, "/library/metadata/")
	if !ok || key == "" || strings.Contains(key, "/") {
		return ""
	}
	return key
}

func (c *PlexClient) Scrobble(ctx context.Context, baseURL, token, ratingKey string) error {
	query := url.Values{}
	query.Set("identifier", "com.plexapp.plugins.library")
	query.Set("key", ratingKey)
	reqURL := fmt.Sprintf("%s/:/scrobble?%s", strings.TrimRight(baseURL, "/"), query.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return err
	}
	c.setPlexHeaders(req, token)
	if err := c.doJSON(req, nil); err != nil {
		return fmt.Errorf("scrobbling Plex item %s: %w", ratingKey, err)
	}
	return nil
}

func (c *PlexClient) Unscrobble(ctx context.Context, baseURL, token, ratingKey string) error {
	query := url.Values{}
	query.Set("identifier", "com.plexapp.plugins.library")
	query.Set("key", ratingKey)
	reqURL := fmt.Sprintf("%s/:/unscrobble?%s", strings.TrimRight(baseURL, "/"), query.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return err
	}
	c.setPlexHeaders(req, token)
	if err := c.doJSON(req, nil); err != nil {
		return fmt.Errorf("unscrobbling Plex item %s: %w", ratingKey, err)
	}
	return nil
}

type PlexTimelineInput struct {
	RatingKey string
	Key       string
	State     string
	TimeMS    int64
	Duration  int64
	UpdatedMS int64
}

func (c *PlexClient) Timeline(ctx context.Context, baseURL, token string, input PlexTimelineInput) error {
	query := url.Values{}
	query.Set("ratingKey", input.RatingKey)
	if input.Key != "" {
		query.Set("key", input.Key)
	}
	if input.State == "" {
		input.State = "stopped"
	}
	query.Set("state", input.State)
	query.Set("time", strconv.FormatInt(input.TimeMS, 10))
	if input.Duration > 0 {
		query.Set("duration", strconv.FormatInt(input.Duration, 10))
	}
	if input.UpdatedMS > 0 {
		query.Set("updated", strconv.FormatInt(input.UpdatedMS, 10))
	}
	reqURL := fmt.Sprintf("%s/:/timeline?%s", strings.TrimRight(baseURL, "/"), query.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, nil)
	if err != nil {
		return err
	}
	c.setPlexHeaders(req, token)
	if err := c.doJSON(req, nil); err != nil {
		return fmt.Errorf("sending Plex timeline for item %s: %w", input.RatingKey, err)
	}
	return nil
}

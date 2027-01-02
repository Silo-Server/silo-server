package historyimport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/netguard"
)

const (
	embyPageSize    = 500
	embyIDChunkSize = 100
	// Emby list queries omit the year, play count, and last-played date unless
	// Fields names them; without the date no history row or freshness
	// timestamp can be imported.
	embyItemFields = "ProviderIds,ProductionYear,UserDataPlayCount,UserDataLastPlayedDate"
)

type EmbyClient struct {
	httpClient *http.Client
	// listingClient reads paged full-history listings (IsPlayed, IsFavorite).
	// Large Emby libraries can take over 30s to evaluate a filtered page;
	// short held lists (IsResumable, Items/Resume), sign-in, and ID lookups
	// stay on the 30s httpClient while sharing the same guarded Transport.
	listingClient *http.Client
	limiter       *upstreamRateLimiter
}

func NewEmbyClient() *EmbyClient {
	base := netguard.NewClient(30 * time.Second)
	listing := *base
	listing.Timeout = 5 * time.Minute
	return &EmbyClient{
		httpClient:    base,
		listingClient: &listing,
		limiter:       sharedHistoryImportUpstreamLimiter,
	}
}

type embyConnectAuthResponse struct {
	ConnectAccessToken string
	ConnectUserID      string
	ResponseKeys       []string
}

type embyServerInfo struct {
	Name         string `json:"Name"`
	SystemID     string `json:"SystemId"`
	URL          string `json:"Url"`
	LocalAddress string `json:"LocalAddress"`
	AccessKey    string `json:"AccessKey"`
}

type embyServerAuthResponse struct {
	AccessToken string `json:"AccessToken"`
	User        struct {
		ID string `json:"Id"`
	} `json:"User"`
}

type embyExchangeResponse struct {
	LocalUserID string `json:"LocalUserId"`
	AccessToken string `json:"AccessToken"`
}

type embyItemsResponse struct {
	Items            []embyItem `json:"Items"`
	TotalRecordCount int        `json:"TotalRecordCount"`
}

type embyItem struct {
	ID                string            `json:"Id"`
	Name              string            `json:"Name"`
	Type              string            `json:"Type"`
	ProductionYear    int               `json:"ProductionYear"`
	RunTimeTicks      int64             `json:"RunTimeTicks"`
	SeriesName        string            `json:"SeriesName"`
	SeriesID          string            `json:"SeriesId"`
	ProviderIDs       map[string]string `json:"ProviderIds"`
	IndexNumber       int               `json:"IndexNumber"`
	IndexNumberEnd    int               `json:"IndexNumberEnd"`
	ParentIndexNumber int               `json:"ParentIndexNumber"`
	UserData          struct {
		PlaybackPositionTicks int64      `json:"PlaybackPositionTicks"`
		PlayCount             int        `json:"PlayCount"`
		LastPlayedDate        *time.Time `json:"LastPlayedDate"`
		Played                bool       `json:"Played"`
		// UnplayedItemCount is a series' unwatched episode count; nil when
		// Emby left it out.
		UnplayedItemCount *int `json:"UnplayedItemCount"`
	} `json:"UserData"`
}

func (item embyItem) retainedSize() int64 {
	size := sizeOf[embyItem]() + stringBytes(item.ID, item.Name, item.Type, item.SeriesName, item.SeriesID) + stringMapBytes(item.ProviderIDs)
	if item.UserData.LastPlayedDate != nil {
		size += sizeOf[time.Time]()
	}
	if item.UserData.UnplayedItemCount != nil {
		size += sizeOf[int]()
	}
	return size
}

// keptSeries reduces a looked-up series to what its episodes' records and the
// Continue Watching pass read, at a bounded size.
func (item embyItem) keptSeries() embyItem {
	kept := embyItem{ID: item.ID, Name: keptText(item.Name, maxKeptTitleBytes), ProductionYear: item.ProductionYear, ProviderIDs: keptProviderIDs(item.ProviderIDs)}
	kept.UserData.UnplayedItemCount = item.UserData.UnplayedItemCount
	return kept
}

type embyLocalAuth struct {
	BaseURL     string
	UserID      string
	AccessToken string
}

func (c *EmbyClient) ConnectAuthenticate(ctx context.Context, username, password string) (*embyConnectAuthResponse, error) {
	body, _ := json.Marshal(map[string]string{
		"nameOrEmail": username,
		"rawpw":       password,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://connect.emby.media/service/user/authenticate", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Application", connectApplicationName)
	var resp embyConnectAuthResponse
	if err := c.doJSON(req, &resp); err != nil {
		return nil, fmt.Errorf("authenticating with Emby Connect: %w", err)
	}
	if strings.TrimSpace(resp.ConnectUserID) == "" || strings.TrimSpace(resp.ConnectAccessToken) == "" {
		return nil, fmt.Errorf(
			"authenticating with Emby Connect: login succeeded but connect token payload was incomplete (keys=%s)",
			strings.Join(resp.ResponseKeys, ","),
		)
	}
	return &resp, nil
}

func (c *EmbyClient) ConnectServers(ctx context.Context, connectUserID, connectToken string) ([]ConnectServer, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"https://connect.emby.media/service/servers?userId="+url.QueryEscape(connectUserID),
		nil,
	)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Application", connectApplicationName)
	req.Header.Set("X-Connect-UserToken", connectToken)
	var payload []embyServerInfo
	if err := c.doJSON(req, &payload); err != nil {
		return nil, fmt.Errorf("listing Emby Connect servers: %w", err)
	}
	servers := make([]ConnectServer, 0, len(payload))
	for _, item := range payload {
		serverURL := firstNonEmpty(item.URL, item.LocalAddress)
		servers = append(servers, ConnectServer{
			ID:           firstNonEmpty(item.SystemID, item.Name),
			Name:         item.Name,
			SystemID:     item.SystemID,
			URL:          strings.TrimSpace(item.URL),
			LocalAddress: strings.TrimSpace(item.LocalAddress),
			AccessKey:    item.AccessKey,
			HasRemoteURL: strings.TrimSpace(item.URL) != "",
			HasLocalURL:  strings.TrimSpace(item.LocalAddress) != "",
		})
		if servers[len(servers)-1].ID == "" {
			servers[len(servers)-1].ID = serverURL
		}
	}
	return servers, nil
}

func (c *EmbyClient) ConnectExchange(ctx context.Context, baseURL, connectUserID, accessKey string) (*embyLocalAuth, error) {
	path := "/Connect/Exchange?format=json&ConnectUserId=" + url.QueryEscape(connectUserID)
	return runEmbyAuthCandidates(ctx, baseURL, "exchanging Emby Connect token", func(candidate string) (*embyLocalAuth, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, candidate+path, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("X-Emby-Token", accessKey)
		req.Header.Set("X-Emby-Authorization", embyAuthorizationHeader("", accessKey))
		var resp embyExchangeResponse
		if err := c.doJSON(req, &resp); err != nil {
			return nil, err
		}
		if strings.TrimSpace(resp.LocalUserID) == "" || strings.TrimSpace(resp.AccessToken) == "" {
			return nil, ErrUnexpectedSourceResponse
		}
		return &embyLocalAuth{BaseURL: candidate, UserID: resp.LocalUserID, AccessToken: resp.AccessToken}, nil
	})
}

func (c *EmbyClient) AuthenticateServerUser(ctx context.Context, baseURL, username, password string) (*embyLocalAuth, error) {
	body, _ := json.Marshal(map[string]string{
		"Username": username,
		"Pw":       password,
	})
	return runEmbyAuthCandidates(ctx, baseURL, "authenticating against Emby server", func(candidate string) (*embyLocalAuth, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, candidate+"/Users/AuthenticateByName", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Emby-Authorization", embyAuthorizationHeader("", ""))
		var resp embyServerAuthResponse
		if err := c.doJSON(req, &resp); err != nil {
			return nil, err
		}
		if strings.TrimSpace(resp.User.ID) == "" || strings.TrimSpace(resp.AccessToken) == "" {
			return nil, ErrUnexpectedSourceResponse
		}
		return &embyLocalAuth{BaseURL: candidate, UserID: resp.User.ID, AccessToken: resp.AccessToken}, nil
	})
}

func runEmbyAuthCandidates(ctx context.Context, baseURL, action string, attempt func(candidate string) (*embyLocalAuth, error)) (*embyLocalAuth, error) {
	var lastErr, firstDecodeErr error
	for _, candidate := range baseCandidates(baseURL) {
		auth, err := attempt(candidate)
		if err == nil {
			return auth, nil
		}
		if errors.Is(err, ErrUnexpectedSourceResponse) {
			return nil, fmt.Errorf("%s: %w", action, err)
		}
		decodeErr := ctx.Err() == nil && isJSONDecodeError(err)
		if decodeErr && firstDecodeErr == nil {
			firstDecodeErr = err
		}
		if !decodeErr && !shouldTryAnotherBase(ctx, err) {
			return nil, fmt.Errorf("%s: %w", action, err)
		}
		lastErr = err
	}
	if firstDecodeErr != nil {
		return nil, fmt.Errorf("%s: %w: %w", action, ErrUnexpectedSourceResponse, firstDecodeErr)
	}
	if lastErr != nil {
		return nil, fmt.Errorf("%s: %w", action, lastErr)
	}
	return nil, fmt.Errorf("%s: no reachable server URL", action)
}

// Emby item listings. Favorites include seasons so the provider can report the
// ones Silo has no target for, rather than dropping them silently. The resume
// row leaves out items the user hid from it, which the IsResumable filter
// still returns with unchanged user data, and shows at most one episode per
// series; it needs a type filter, without one Emby 4.10 answers with no items.
const (
	embyPlayableTypes  = "Movie,Episode"
	embyFavoriteTypes  = "Movie,Series,Season,Episode"
	embyEndpointItems  = "Items"
	embyEndpointResume = "Items/Resume"
)

// fetchAllItems reads a short listing whole on the 30s client. Only held lists
// (IsResumable, Items/Resume) may use it.
func (c *EmbyClient) fetchAllItems(ctx context.Context, auth embyLocalAuth, endpoint, filter, includeItemTypes string) ([]embyItem, error) {
	var items []embyItem
	err := c.forEachItemsPageWithClient(ctx, c.httpClient, auth, endpoint, filter, includeItemTypes, 0, collectHeld(ctx, &items))
	if err != nil {
		releaseItems(ctx, items)
		return nil, err
	}
	return items, nil
}

// forEachItemsPage visits one of the user's item lists (endpoint is relative
// to /Users/{id}) page by page from startIndex, using the longer listing client
// for full-history pages.
func (c *EmbyClient) forEachItemsPage(ctx context.Context, auth embyLocalAuth, endpoint, filter, includeItemTypes string, startIndex int, visit func(items []embyItem, pageStart int) error) error {
	return c.forEachItemsPageWithClient(ctx, c.listingClient, auth, endpoint, filter, includeItemTypes, startIndex, visit)
}

func (c *EmbyClient) forEachItemsPageWithClient(ctx context.Context, client *http.Client, auth embyLocalAuth, endpoint, filter, includeItemTypes string, startIndex int, visit func(items []embyItem, pageStart int) error) error {
	var budget listingBudget
	for {
		if err := budget.startPage(); err != nil {
			return fmt.Errorf("fetching Emby %s with filter %q: %w", endpoint, filter, err)
		}
		query := url.Values{}
		query.Set("Recursive", "true")
		query.Set("EnableUserData", "true")
		query.Set("Fields", embyItemFields)
		query.Set("IncludeItemTypes", includeItemTypes)
		if filter != "" {
			query.Set("Filters", filter)
		}
		query.Set("StartIndex", strconv.Itoa(startIndex))
		query.Set("Limit", strconv.Itoa(embyPageSize))
		payload, err := c.getItems(ctx, client, auth, endpoint, query, &budget)
		if err == nil {
			err = budget.addItems(len(payload.Items))
		}
		if err != nil {
			return fmt.Errorf("fetching Emby %s with filter %q: %w", endpoint, filter, err)
		}
		if err := visitParts(payload.Items, embyPageSize, startIndex, visit); err != nil {
			return err
		}
		startIndex += len(payload.Items)
		if len(payload.Items) == 0 {
			return nil
		}
		// Trust the reported total so a server capping page size below the
		// request is still read to the end; without one, a short page is last.
		if payload.TotalRecordCount > 0 {
			if startIndex >= payload.TotalRecordCount {
				return nil
			}
		} else if len(payload.Items) < embyPageSize {
			return nil
		}
	}
}

// FetchItemsByIDs looks up series by id, keeping only what keptSeries does.
func (c *EmbyClient) FetchItemsByIDs(ctx context.Context, auth embyLocalAuth, ids []string, includeItemTypes string) ([]embyItem, error) {
	var items []embyItem
	for chunk := range slices.Chunk(ids, embyIDChunkSize) {
		query := url.Values{}
		query.Set("Recursive", "true")
		// A series' user data carries its unplayed count, which tells a
		// finished show from one hidden from Continue Watching.
		query.Set("EnableUserData", "true")
		query.Set("Fields", embyItemFields)
		query.Set("Ids", strings.Join(chunk, ","))
		if strings.TrimSpace(includeItemTypes) != "" {
			query.Set("IncludeItemTypes", includeItemTypes)
		}
		payload, err := c.getItems(ctx, c.httpClient, auth, "Items", query, nil)
		if err != nil {
			return nil, fmt.Errorf("fetching Emby items by ids: %w", err)
		}
		for _, series := range keepRequested(payload.Items, chunk, func(item embyItem) string { return item.ID }) {
			items = append(items, series.keptSeries())
		}
	}
	return items, nil
}

// getItems reads one /Users/{id} item list response; budget may be nil.
func (c *EmbyClient) getItems(ctx context.Context, client *http.Client, auth embyLocalAuth, endpoint string, query url.Values, budget *listingBudget) (embyItemsResponse, error) {
	path := fmt.Sprintf("%s/Users/%s/%s?%s", auth.BaseURL, url.PathEscape(auth.UserID), endpoint, query.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	if err != nil {
		return embyItemsResponse{}, err
	}
	req.Header.Set("X-Emby-Token", auth.AccessToken)
	req.Header.Set("X-Emby-Authorization", embyAuthorizationHeader(auth.UserID, auth.AccessToken))
	var payload embyItemsResponse
	if err := c.doJSONWithClient(client, req, &payload, budget); err != nil {
		return embyItemsResponse{}, err
	}
	return payload, nil
}

func (c *EmbyClient) doJSON(req *http.Request, out any) error {
	return c.doJSONWithClient(c.httpClient, req, out, nil)
}

// doJSONWithClient runs req with client (defaulting to c.httpClient) and
// decodes its JSON response under budget; budget may be nil.
func (c *EmbyClient) doJSONWithClient(client *http.Client, req *http.Request, out any, budget *listingBudget) error {
	if err := c.limiter.Wait(req.Context(), req.URL); err != nil {
		return err
	}
	if client == nil {
		client = c.httpClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body := readUpstreamErrorBody(resp.Body)
		return &embyHTTPError{StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(body))}
	}
	if out == nil {
		discardUpstreamBody(resp.Body)
		return nil
	}
	return decodeUpstreamJSON(req.Context(), resp.Body, out, budget)
}

type embyHTTPError struct {
	StatusCode int
	Body       string
}

func (e *embyHTTPError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("emby http %d", e.StatusCode)
	}
	return fmt.Sprintf("emby http %d: %s", e.StatusCode, e.Body)
}

func UpstreamHTTPStatus(err error) int {
	var embyErr *embyHTTPError
	if errors.As(err, &embyErr) {
		return embyErr.StatusCode
	}
	var plexErr *plexHTTPError
	if errors.As(err, &plexErr) {
		return plexErr.StatusCode
	}
	var jellyfinErr *jellyfinHTTPError
	if errors.As(err, &jellyfinErr) {
		return jellyfinErr.StatusCode
	}
	return 0
}

// shouldTryAnotherBase reports whether trying the "/emby" suffix can succeed
// after err: only when the root path returned 404, 405, or a non-JSON 2xx (such
// as a reverse-proxy landing page), never on cancellation, address refusals,
// transport failures, or auth rejections.
func shouldTryAnotherBase(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	var httpErr *embyHTTPError
	if errors.As(err, &httpErr) {
		return httpErr.StatusCode == http.StatusNotFound || httpErr.StatusCode == http.StatusMethodNotAllowed
	}
	return isJSONDecodeError(err)
}

func embyAuthorizationHeader(userID, token string) string {
	parts := []string{
		`Client="Silo"`,
		`Device="Silo"`,
		`DeviceId="silo-history-import"`,
		`Version="1.0.0"`,
	}
	if userID != "" {
		parts = append(parts, fmt.Sprintf(`UserId="%s"`, userID))
	}
	if token != "" {
		parts = append(parts, fmt.Sprintf(`Token="%s"`, token))
	}
	return "Emby " + strings.Join(parts, ", ")
}

func baseCandidates(raw string) []string {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return nil
	}
	candidates := []string{trimmed}
	if !strings.HasSuffix(strings.ToLower(trimmed), "/emby") {
		candidates = append(candidates, trimmed+"/emby")
	}
	return candidates
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func (r *embyConnectAuthResponse) UnmarshalJSON(data []byte) error {
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		return err
	}
	r.ResponseKeys = slices.Sorted(maps.Keys(payload))

	var userID string
	if nestedUser, ok := payload["User"].(map[string]any); ok {
		userID = firstNonEmpty(
			stringField(nestedUser, "Id"),
			stringField(nestedUser, "ID"),
			stringField(nestedUser, "id"),
			stringField(nestedUser, "UserId"),
			stringField(nestedUser, "userId"),
		)
	}

	r.ConnectAccessToken = firstNonEmpty(
		stringField(payload, "ConnectAccessToken"),
		stringField(payload, "connectAccessToken"),
		stringField(payload, "ConnectUserToken"),
		stringField(payload, "connectUserToken"),
		stringField(payload, "AccessToken"),
		stringField(payload, "accessToken"),
	)
	r.ConnectUserID = firstNonEmpty(
		stringField(payload, "ConnectUserId"),
		stringField(payload, "ConnectUserID"),
		stringField(payload, "connectUserId"),
		stringField(payload, "UserId"),
		stringField(payload, "userId"),
		userID,
	)
	return nil
}

func stringField(payload map[string]any, key string) string {
	value, ok := payload[key]
	if !ok {
		return ""
	}
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case float64:
		return fmt.Sprintf("%.0f", typed)
	default:
		return strings.TrimSpace(fmt.Sprint(typed))
	}
}

// ListUsers returns all user accounts on the Emby server using an admin API token.
func (c *EmbyClient) ListUsers(ctx context.Context, baseURL, adminToken string) ([]ExternalUser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/Users", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Emby-Token", adminToken)
	req.Header.Set("X-Emby-Authorization", embyAuthorizationHeader("", adminToken))
	var users []struct {
		ID   string `json:"Id"`
		Name string `json:"Name"`
	}
	if err := c.doJSON(req, &users); err != nil {
		return nil, fmt.Errorf("listing Emby users: %w", err)
	}
	result := make([]ExternalUser, 0, len(users))
	for _, u := range users {
		if u.ID == "" {
			continue
		}
		result = append(result, ExternalUser{ID: u.ID, Name: u.Name})
	}
	return result, nil
}

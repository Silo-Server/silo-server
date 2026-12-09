package jellycompat

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

func richTestDetail(contentID, itemType, title string) upstreamItemDetail {
	airDate := "2025-05-01"
	return upstreamItemDetail{
		ContentID:     contentID,
		Type:          itemType,
		Title:         title,
		OriginalTitle: title + " Original",
		SortTitle:     strings.ToLower(title),
		Year:          2025,
		Runtime:       95,
		AirDate:       &airDate,
		ContentRating: "PG-13",
		Overview:      "A full overview that should only be serialized when requested.",
		Tagline:       "A tagline.",
		Genres:        []string{"Drama", "Sci-Fi"},
		Studios:       []string{"Warner Bros."},
		Countries:     []string{"United States of America"},
		ImdbID:        "tt1234567",
		TmdbID:        "12345",
		TvdbID:        "54321",
		PosterURL:     "https://images.test/p.webp",
		PosterPath:    "posters/" + contentID + ".webp",
		UpdatedAt:     time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
		Cast: []catalog.CastCredit{{
			PersonID:  "42",
			Name:      "Lead Actor",
			Character: "Hero",
		}},
		Videos: []catalog.ItemVideoInfo{{
			Kind:    "trailer",
			Site:    "YouTube",
			SiteKey: "abc123",
			Name:    "Trailer",
		}},
		Versions: []catalog.FileVersion{{
			FileID:    77,
			FilePath:  "/media/" + contentID + ".mkv",
			Container: "mkv",
			FileSize:  4_000_000_000,
			Duration:  5700,
			Bitrate:   12000,
			AddedAt:   time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
			VideoTracks: []models.VideoTrack{{
				Codec:   "hevc",
				Width:   3840,
				Height:  2160,
				Bitrate: 11000,
			}},
			AudioTracks: []models.AudioTrack{{
				Codec:    "eac3",
				Language: "eng",
				Channels: 6,
				Layout:   "5.1(side)",
				Default:  true,
			}},
			SubtitleTracks: []catalog.VersionSubtitleTrack{{
				Index:    0,
				Codec:    "subrip",
				Language: "eng",
				Default:  true,
			}},
			Chapters: []catalog.VersionChapter{{
				Index:        0,
				Title:        "Opening",
				StartSeconds: 0,
				EndSeconds:   300,
			}},
		}},
	}
}

func decodeRawMap(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("unmarshal object: %v\nbody=%s", err, data)
	}
	return out
}

func TestItemFromDetailWithFieldsHonorsRequestedFields(t *testing.T) {
	m := newMapper(NewResourceIDCodec(), &config.Config{})
	detail := richTestDetail("movie-1", "movie", "Sample Film")

	// List upgrade requesting only MediaSources must omit unrequested detail fields.
	mediaSourcesOnly := decodeRawMap(t, []byte(marshalItemJSON(t, m.itemFromDetailWithFields(detail, false, nil, map[string]bool{"mediasources": true}))))
	if _, ok := mediaSourcesOnly["MediaSources"]; !ok {
		t.Fatalf("expected MediaSources when requested: %v", mediaSourcesOnly)
	}
	for _, forbidden := range []string{
		"ChannelId", "Overview", "Genres", "GenreItems", "Studios", "Taglines",
		"ProductionLocations", "ProviderIds", "RemoteTrailers", "OriginalTitle",
		"SortName", "ForcedSortName", "Path", "DateCreated", "Etag",
		"DisplayPreferencesId", "PlayAccess", "ImageBlurHashes", "People",
		"Chapters", "MediaStreams", "ExternalUrls", "LockedFields",
	} {
		if _, exists := mediaSourcesOnly[forbidden]; exists {
			t.Errorf("unrequested field %q present on Fields=MediaSources response", forbidden)
		}
	}

	// Explicitly requesting optional fields populates every one of them.
	explicitFields := parseRequestedFields("Overview,Genres,Studios,Taglines,ProductionLocations,ProviderIds,RemoteTrailers,OriginalTitle,SortName,Path,DateCreated,Etag,DisplayPreferencesId,PlayAccess,People,Chapters,MediaStreams,MediaSources")
	withAllRequested := decodeRawMap(t, []byte(marshalItemJSON(t, m.itemFromDetailWithFields(detail, false, nil, explicitFields))))
	for _, want := range []string{
		"Overview", "Genres", "GenreItems", "Studios", "Taglines",
		"ProductionLocations", "ProviderIds", "RemoteTrailers", "OriginalTitle",
		"SortName", "ForcedSortName", "Path", "DateCreated", "Etag",
		"DisplayPreferencesId", "PlayAccess", "People", "Chapters",
		"MediaStreams", "MediaSources",
	} {
		if _, exists := withAllRequested[want]; !exists {
			t.Errorf("explicitly requested field %q missing", want)
		}
	}

	// Single-item detail (requestedFields == nil) keeps all fields except ChannelId.
	fullDetail := decodeRawMap(t, []byte(marshalItemJSON(t, m.itemFromDetail(detail, false, nil))))
	if _, exists := fullDetail["ChannelId"]; exists {
		t.Errorf("ChannelId should be omitted when nil")
	}
	for _, want := range []string{"Overview", "Genres", "Studios", "ProviderIds", "OriginalTitle", "SortName", "Path", "DateCreated", "PlayAccess", "People", "Chapters", "MediaSources", "MediaStreams"} {
		if _, exists := fullDetail[want]; !exists {
			t.Errorf("single-item detail missing %q", want)
		}
	}

	// Playable item without versions still returns [] for explicitly requested empty lists.
	noVersions := upstreamItemDetail{ContentID: "movie-2", Type: "movie", Title: "No Versions"}
	emptyLists := marshalItemJSON(t, m.itemFromDetailWithFields(noVersions, false, nil, parseRequestedFields("MediaSources,MediaStreams,Chapters,ExternalUrls,Settings")))
	for _, want := range []string{`"MediaSources":[]`, `"MediaStreams":[]`, `"Chapters":[]`, `"ExternalUrls":[]`, `"LockedFields":[]`} {
		if !strings.Contains(emptyLists, want) {
			t.Errorf("missing %s in %s", want, emptyLists)
		}
	}
}

func TestHandleItemsSpecificIDsHonorsFields(t *testing.T) {
	codec := NewResourceIDCodec()
	detail := richTestDetail("movie-1", "movie", "Sample Film")
	content := &equivalencePageContent{
		details: map[string]*upstreamItemDetail{"movie-1": &detail},
	}
	h := &ItemsHandler{
		content:  content,
		userData: &mockUserDataService{},
		codec:    codec,
		mapper:   newMapper(codec, &config.Config{}),
	}
	encodedID := codec.EncodeStringID(EncodedIDItem, "movie-1")

	serve := func(rawURL string) map[string]any {
		req := httptest.NewRequest(http.MethodGet, rawURL, nil)
		req = req.WithContext(context.WithValue(req.Context(), compatSessionKey, collectionsTestSession()))
		rec := httptest.NewRecorder()
		h.HandleItems(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", rawURL, rec.Code, rec.Body.String())
		}
		var env struct {
			Items []map[string]any `json:"Items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || len(env.Items) != 1 {
			t.Fatalf("%s decode=%v items=%d", rawURL, err, len(env.Items))
		}
		return env.Items[0]
	}

	withoutFields := serve("/Items?Ids=" + encodedID)
	for _, forbidden := range []string{"People", "Chapters", "MediaSources", "MediaStreams", "Overview", "Genres", "Studios", "ProviderIds", "Path", "DateCreated", "OriginalTitle", "SortName", "ChannelId"} {
		if _, exists := withoutFields[forbidden]; exists {
			t.Errorf("/Items?Ids without Fields included %q", forbidden)
		}
	}

	withFields := serve("/Items?Ids=" + encodedID + "&Fields=MediaSources,Overview")
	for _, want := range []string{"MediaSources", "Overview"} {
		if _, exists := withFields[want]; !exists {
			t.Errorf("/Items?Ids&Fields=MediaSources,Overview missing %q", want)
		}
	}
	for _, forbidden := range []string{"People", "Chapters", "MediaStreams", "Genres"} {
		if _, exists := withFields[forbidden]; exists {
			t.Errorf("/Items?Ids&Fields=MediaSources,Overview included unrequested %q", forbidden)
		}
	}
}

func TestEpisodeListAndUpcomingHonorFields(t *testing.T) {
	codec := NewResourceIDCodec()
	seriesID := codec.EncodeStringID(EncodedIDItem, "series-1")
	ep := &models.Episode{
		ContentID:     "ep-1",
		SeriesID:      "series-1",
		SeasonID:      "season-1",
		SeasonNumber:  1,
		EpisodeNumber: 1,
		Title:         "Pilot",
		Overview:      "Pilot synopsis.",
		ImdbID:        "tt9999999",
		TmdbID:        "77777",
	}
	epRepo := &upcomingContractRepo{
		fakeSeasonEpisodeRepo: fakeSeasonEpisodeRepo{
			bySeason: map[string][]*models.Episode{episodeBySeasonKey("series-1", 1): {ep}},
		},
		hasFiles: map[string]bool{"ep-1": true},
	}
	svc := &countingContentService{
		seasons: []upstreamSeason{{ContentID: "season-1", SeasonNumber: 1, Title: "Season 1", EpisodeCount: 1}},
	}
	h := &ItemsHandler{
		content:     svc,
		episodeRepo: epRepo,
		userData:    &mockUserDataService{},
		codec:       codec,
		mapper:      newMapper(codec, &config.Config{}),
	}

	noFields := performEpisodesRequest(t, h, "/Shows/"+seriesID+"/Episodes", seriesID)
	if len(noFields.Items) != 1 || noFields.Items[0].Overview != "" || len(noFields.Items[0].ProviderIDs) != 0 {
		t.Fatalf("/Shows/Episodes without Fields leaked Overview/ProviderIds: %+v", noFields.Items)
	}

	withOverview := performEpisodesRequest(t, h, "/Shows/"+seriesID+"/Episodes?Fields=Overview", seriesID)
	if len(withOverview.Items) != 1 || withOverview.Items[0].Overview != "Pilot synopsis." || len(withOverview.Items[0].ProviderIDs) != 0 {
		t.Fatalf("/Shows/Episodes?Fields=Overview mismatch: %+v", withOverview.Items)
	}

	// Verify /Shows/Upcoming gates Overview and ProviderIds too.
	upcomingRepo := &upcomingContractRepo{hasFiles: map[string]bool{"future": true}}
	upcomingH := &ItemsHandler{
		episodeRepo: upcomingRepo,
		userData:    &mockUserDataService{},
		codec:       codec,
		mapper:      newMapper(codec, &config.Config{}),
	}
	req := httptest.NewRequest(http.MethodGet, "/Shows/Upcoming", nil)
	req = req.WithContext(context.WithValue(req.Context(), compatSessionKey, collectionsTestSession()))
	rec := httptest.NewRecorder()
	upcomingH.HandleUpcoming(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("upcoming status=%d", rec.Code)
	}
	var upResult queryResultDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &upResult); err != nil || len(upResult.Items) != 1 {
		t.Fatalf("upcoming decode=%v items=%d", err, len(upResult.Items))
	}
	if upResult.Items[0].Overview != "" || len(upResult.Items[0].ProviderIDs) != 0 {
		t.Fatalf("upcoming without Fields leaked Overview/ProviderIds: %+v", upResult.Items[0])
	}
}

type testPersonSearchSource struct {
	people []models.Person
}

func (s *testPersonSearchSource) SearchVisible(_ context.Context, _ string, _ bool, limit, offset int, _ catalog.AccessFilter, _ bool) ([]models.Person, int, error) {
	return slicePage(s.people, offset, limit), len(s.people), nil
}

func (s *testPersonSearchSource) SearchVisibleWithOptions(_ context.Context, opts catalog.PersonSearchOptions) ([]models.Person, int, error) {
	return slicePage(s.people, opts.Offset, opts.Limit), len(s.people), nil
}

func TestPersonsHandlerHonorsFieldsEnableImagesAndETag(t *testing.T) {
	codec := NewResourceIDCodec()
	h := &PersonsHandler{
		personRepo: &testPersonSearchSource{
			people: []models.Person{{
				ID:        10,
				Name:      "Jane Doe",
				Bio:       "Long biography text.",
				PhotoPath: "tmdb/people/10/original.jpg",
			}},
		},
		codec:     codec,
		serverID:  "srv-1",
		imageTags: newImageTagSigner("test-secret"),
	}
	session := collectionsTestSession()

	doList := func(target string, headers map[string]string, withAuth bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		if withAuth {
			req = req.WithContext(context.WithValue(req.Context(), compatSessionKey, session))
		}
		rec := httptest.NewRecorder()
		h.HandleGetPersons(rec, req)
		return rec
	}

	// Default /Persons omits Overview (Bio) and includes Primary image tag + weak ETag.
	rec := doList("/Persons", nil, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	etag := rec.Header().Get("ETag")
	if !strings.HasPrefix(etag, `W/"`) || rec.Header().Get("Cache-Control") != "private, no-cache" || !compatHeaderContains(rec.Header().Values("Vary"), "Accept-Encoding") {
		t.Fatalf("unexpected headers: ETag=%q Cache-Control=%q Vary=%v", etag, rec.Header().Get("Cache-Control"), rec.Header().Values("Vary"))
	}
	var res queryResultDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || len(res.Items) != 1 {
		t.Fatalf("decode=%v items=%d", err, len(res.Items))
	}
	if res.Items[0].Overview != "" {
		t.Errorf("/Persons without Fields=Overview leaked Bio: %q", res.Items[0].Overview)
	}
	if res.Items[0].ImageTags["Primary"] == "" {
		t.Errorf("/Persons default omitted Primary image tag")
	}

	// Warm conditional GET returns 304; unauthenticated conditional GET returns 401.
	warm := doList("/Persons", map[string]string{"If-None-Match": etag}, true)
	if warm.Code != http.StatusNotModified || warm.Body.Len() != 0 {
		t.Fatalf("warm /Persons status=%d len=%d, want 304/0", warm.Code, warm.Body.Len())
	}
	unauth := doList("/Persons", map[string]string{"If-None-Match": "*"}, false)
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /Persons with If-None-Match:* returned %d, want 401", unauth.Code)
	}

	// Fields=Overview restores Bio; EnableImages=false / ImageTypeLimit=0 omit ImageTags.
	withBio := doList("/Persons?Fields=Overview&EnableImages=false", nil, true)
	if err := json.Unmarshal(withBio.Body.Bytes(), &res); err != nil || len(res.Items) != 1 {
		t.Fatalf("decode=%v", err)
	}
	if res.Items[0].Overview != "Long biography text." {
		t.Errorf("Fields=Overview did not return Bio: %q", res.Items[0].Overview)
	}
	if len(res.Items[0].ImageTags) != 0 {
		t.Errorf("EnableImages=false still emitted ImageTags: %v", res.Items[0].ImageTags)
	}

	limitZero := doList("/Persons?ImageTypeLimit=0", nil, true)
	if err := json.Unmarshal(limitZero.Body.Bytes(), &res); err != nil || len(res.Items) != 1 || len(res.Items[0].ImageTags) != 0 {
		t.Fatalf("ImageTypeLimit=0 still emitted ImageTags: %+v", res.Items)
	}

	// Single-person detail /Persons/{name} still returns Bio.
	singleReq := httptest.NewRequest(http.MethodGet, "/Persons/Jane%20Doe", nil)
	rc := chi.NewRouteContext()
	rc.URLParams.Add("name", "Jane Doe")
	singleReq = singleReq.WithContext(context.WithValue(context.WithValue(singleReq.Context(), chi.RouteCtxKey, rc), compatSessionKey, session))
	singleRec := httptest.NewRecorder()
	h.HandleGetPerson(singleRec, singleReq)
	var person baseItemDTO
	if singleRec.Code != http.StatusOK || json.Unmarshal(singleRec.Body.Bytes(), &person) != nil || person.Overview != "Long biography text." {
		t.Fatalf("single person detail status=%d person=%+v", singleRec.Code, person)
	}
}

func TestSessionsNowPlayingItemIsLightweight(t *testing.T) {
	now := time.Now()
	store := NewPlaybackSessionStore(time.Hour, func() time.Time { return now })
	store.Put(PlaybackSession{ID: "play-1", CompatToken: "caller", ClientDeviceID: "dev-1", UpstreamSessionID: "native-1", ItemID: "movie-1", UpdatedAt: now})
	native := &playback.Session{ID: "native-1", UserID: 1, ProfileID: "profile-1", Position: 60, PlayMethod: playback.PlayDirect, LastActivityAt: now}
	detail := richTestDetail("movie-1", "movie", "Sample Film")
	h := &PlaybackHandler{
		playbackStore: store,
		sessionMgr:    &testCompatSessionManager{sessions: map[string]*playback.Session{"native-1": native}},
		codec:         NewResourceIDCodec(),
		cfg:           &config.Config{},
		content:       &stubContentService{detail: &detail},
	}
	session := &Session{Token: "caller", StreamAppUserID: 1, ProfileID: "profile-1", PseudoUserID: uuid.New()}
	rec := httptest.NewRecorder()
	h.HandleSessions(rec, viewerRequest(http.MethodGet, "/Sessions", "", "", "", session))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var sessions []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &sessions); err != nil || len(sessions) != 1 {
		t.Fatalf("decode=%v len=%d", err, len(sessions))
	}
	npi, _ := sessions[0]["NowPlayingItem"].(map[string]any)
	if npi == nil || npi["Name"] != "Sample Film" || npi["Container"] != "mkv" || npi["RunTimeTicks"] == nil {
		t.Fatalf("NowPlayingItem missing core playback metadata: %v", npi)
	}
	for _, heavy := range []string{"People", "Chapters", "MediaSources", "MediaStreams", "Overview", "Genres", "Studios", "ProviderIds", "Path", "ChannelId"} {
		if _, exists := npi[heavy]; exists {
			t.Errorf("NowPlayingItem should omit heavy field %q", heavy)
		}
	}
}

func TestMediaStreamDTOOmitsZeroAndInactiveFields(t *testing.T) {
	version := catalog.FileVersion{
		VideoTracks: []models.VideoTrack{{Codec: "h264", Width: 1920, Height: 1080, Bitrate: 8000}},
		AudioTracks: []models.AudioTrack{
			{Codec: "eac3", Profile: "LC", Language: "eng", Channels: 6, Default: true},
			{Codec: "aac", Profile: "LC", Language: "spa", Channels: 2},
		},
		SubtitleTracks: []catalog.VersionSubtitleTrack{
			{Index: 0, Codec: "subrip", Language: "eng", External: true},
			{Index: 1, Codec: "subrip", Language: "fra", Forced: true, HearingImpaired: true},
			{Index: 2, Codec: "subrip", Language: ""},
			{Index: 3, Codec: "subrip", Language: "deu"},
		},
	}
	streams := buildMediaStreams("item-id", "source-id", version)
	raw, err := json.Marshal(streams)
	if err != nil {
		t.Fatal(err)
	}
	var got []map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 7 {
		t.Fatalf("len=%d, want 7", len(got))
	}

	// Video: keeps Width/Height/IsAVC/IsInterlaced, omits AudioSpatialFormat and Localized*.
	vid := got[0]
	if vid["Width"] != float64(1920) || vid["Height"] != float64(1080) || vid["IsAVC"] != true || vid["IsInterlaced"] != false {
		t.Errorf("video stream fields unexpected: %v", vid)
	}
	for _, absent := range []string{"AudioSpatialFormat", "LocalizedDefault", "LocalizedExternal", "LocalizedForced"} {
		if _, exists := vid[absent]; exists {
			t.Errorf("video stream should omit %q", absent)
		}
	}

	// Non-default audio (got[2]): keeps IsInterlaced & AudioSpatialFormat, omits video dims & inactive Localized*.
	aud := got[2]
	if _, ok := aud["IsInterlaced"]; !ok {
		t.Errorf("audio stream must keep IsInterlaced for Kotlin SDK")
	}
	if aud["AudioSpatialFormat"] != "None" {
		t.Errorf("audio AudioSpatialFormat=%v, want None", aud["AudioSpatialFormat"])
	}
	for _, absent := range []string{"Width", "Height", "IsAVC", "IsAnamorphic", "LocalizedDefault", "LocalizedExternal", "LocalizedUndefined", "LocalizedForced", "LocalizedHearingImpaired"} {
		if _, exists := aud[absent]; exists {
			t.Errorf("non-default audio stream should omit %q", absent)
		}
	}

	// External English subtitle (got[3]): keeps LocalizedExternal for Wholphin, omits others.
	extSub := got[3]
	if extSub["LocalizedExternal"] != "External" {
		t.Errorf("external subtitle must keep LocalizedExternal for Wholphin: %v", extSub)
	}
	for _, absent := range []string{"Width", "Height", "IsAVC", "IsAnamorphic", "AudioSpatialFormat", "LocalizedDefault", "LocalizedUndefined", "LocalizedForced", "LocalizedHearingImpaired"} {
		if _, exists := extSub[absent]; exists {
			t.Errorf("external subtitle should omit %q", absent)
		}
	}

	// Forced + HI subtitle (got[4]): keeps only LocalizedForced and LocalizedHearingImpaired.
	forcedHI := got[4]
	if forcedHI["LocalizedForced"] != "Forced" || forcedHI["LocalizedHearingImpaired"] != "Hearing Impaired" {
		t.Errorf("forced+HI subtitle missing labels: %v", forcedHI)
	}
	for _, absent := range []string{"LocalizedDefault", "LocalizedExternal", "LocalizedUndefined", "AudioSpatialFormat", "Width", "Height"} {
		if _, exists := forcedHI[absent]; exists {
			t.Errorf("forced+HI subtitle should omit %q", absent)
		}
	}

	// Undetermined-language subtitle (got[5]): keeps LocalizedUndefined.
	if got[5]["LocalizedUndefined"] != "Undefined" {
		t.Errorf("undetermined subtitle missing LocalizedUndefined: %v", got[5])
	}

	// Plain embedded German subtitle (got[6]): omits all 5 Localized* labels and AudioSpatialFormat.
	plainSub := got[6]
	for _, absent := range []string{"Width", "Height", "IsAVC", "IsAnamorphic", "AudioSpatialFormat", "LocalizedDefault", "LocalizedExternal", "LocalizedUndefined", "LocalizedForced", "LocalizedHearingImpaired"} {
		if _, exists := plainSub[absent]; exists {
			t.Errorf("plain embedded subtitle should omit %q", absent)
		}
	}
}

type etagTestContentService struct {
	stubContentService
	libraries []upstreamUserLibrary
	browse    []upstreamListItem
	details   map[string]*upstreamItemDetail
	seasons   []upstreamSeason
	filters   *upstreamItemFiltersResponse
}

func (c *etagTestContentService) ListUserLibraries(context.Context, *Session) ([]upstreamUserLibrary, error) {
	return c.libraries, nil
}
func (c *etagTestContentService) BrowseItems(context.Context, *Session, url.Values) (*upstreamBrowseResponse, error) {
	return &upstreamBrowseResponse{Items: c.browse, Total: len(c.browse)}, nil
}
func (c *etagTestContentService) GetItemDetail(_ context.Context, _ *Session, id string, _ *int) (*upstreamItemDetail, error) {
	if d, ok := c.details[id]; ok {
		cp := *d
		return &cp, nil
	}
	return nil, &HTTPError{StatusCode: http.StatusNotFound, Message: "not found"}
}
func (c *etagTestContentService) ListSeasons(context.Context, *Session, string, *int) ([]upstreamSeason, error) {
	return c.seasons, nil
}
func (c *etagTestContentService) ListItemFilters(context.Context, *Session, url.Values) (*upstreamItemFiltersResponse, error) {
	return c.filters, nil
}

func countVaryAcceptEncoding(values []string) int {
	n := 0
	for _, v := range values {
		for part := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), "Accept-Encoding") {
				n++
			}
		}
	}
	return n
}

type compatHTTPResult struct {
	statusCode    int
	contentLength int64
	header        http.Header
	body          []byte
}

func doCompatTestRequest(t *testing.T, client *http.Client, baseURL, method, path string, headers map[string]string) compatHTTPResult {
	t.Helper()
	req, err := http.NewRequest(method, baseURL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return compatHTTPResult{
		statusCode:    resp.StatusCode,
		contentLength: resp.ContentLength,
		header:        resp.Header.Clone(),
		body:          body,
	}
}

func newETagRouterTestServer(t *testing.T) (*httptest.Server, *http.Client, *ResourceIDCodec, Session, string) {
	t.Helper()
	codec := NewResourceIDCodec()
	cfg, err := config.LoadFromDB(map[string]string{
		"jellyfin_compat.server_name": "Silo ETag Test",
		"jellyfin_compat.public_url":  "https://silo.example.test",
	})
	if err != nil {
		t.Fatal(err)
	}
	session := Session{
		Token:           "etag-test-token",
		StreamAppUserID: 1,
		ProfileID:       "profile-1",
		PseudoUserID:    uuid.MustParse("11111111-2222-3333-4444-555555555555"),
		Username:        "viewer",
	}
	sessStore := NewSessionStore(time.Hour, time.Now)
	if err := sessStore.Put(session); err != nil {
		t.Fatal(err)
	}

	movieDetail := richTestDetail("movie-1", "movie", "ETag Feature")
	content := &etagTestContentService{
		libraries: []upstreamUserLibrary{{ID: 1, Name: "Movies", Type: "movies"}},
		browse:    []upstreamListItem{{ContentID: "movie-1", Type: "movie", Title: "ETag Feature", Year: 2025}},
		details:   map[string]*upstreamItemDetail{"movie-1": &movieDetail},
		seasons:   []upstreamSeason{{ContentID: "season-1", SeasonNumber: 1, Title: "Season 1", EpisodeCount: 10}},
		filters: &upstreamItemFiltersResponse{
			Genres:            []string{"Drama", "Sci-Fi"},
			Studios:           []string{"Warner Bros."},
			OfficialRatings:   []string{"PG-13"},
			Years:             []int{2025},
			AudioLanguages:    []string{"eng"},
			SubtitleLanguages: []string{"eng"},
		},
	}

	indexHTML := "<!doctype html><html><body>" + strings.Repeat("<p>Jellyfin Web UI</p>", 30) + "</body></html>"
	webFS := fstest.MapFS{
		"index.html":  {Data: []byte(indexHTML)},
		"app.js":      {Data: []byte(strings.Repeat("console.log('jellyfin');\n", 100))},
		"app.css":     {Data: []byte(strings.Repeat(".card{display:flex;margin:8px}\n", 100))},
		"icon.svg":    {Data: []byte("<svg>" + strings.Repeat("<rect width='10' height='10'/>", 40) + "</svg>")},
		"poster.webp": {Data: []byte("RIFF" + strings.Repeat("\x00\x01\x02\x03", 200))},
	}

	router := NewRouter(Dependencies{
		Config:          cfg,
		SessionStore:    sessStore,
		IDCodec:         codec,
		ContentService:  content,
		UserDataService: &mockUserDataService{},
		WebFS:           webFS,
	})
	srv := httptest.NewServer(router)
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	t.Cleanup(func() {
		client.CloseIdleConnections()
		srv.Close()
	})
	return srv, client, codec, session, indexHTML
}

func TestCompatRouterWebCompressionAndIndexETag(t *testing.T) {
	srv, client, _, _, indexHTML := newETagRouterTestServer(t)

	for _, tc := range []struct {
		path         string
		wantCompress bool
	}{
		{"/web/app.js", true},
		{"/web/app.css", true},
		{"/web/icon.svg", true},
		{"/web/poster.webp", false},
	} {
		res := doCompatTestRequest(t, client, srv.URL, http.MethodGet, tc.path, map[string]string{"Accept-Encoding": "gzip"})
		if res.statusCode != http.StatusOK {
			t.Fatalf("%s status=%d", tc.path, res.statusCode)
		}
		gotEnc := res.header.Get("Content-Encoding")
		if tc.wantCompress && gotEnc != "gzip" {
			t.Errorf("%s Content-Encoding=%q, want gzip", tc.path, gotEnc)
		}
		if !tc.wantCompress && gotEnc != "" {
			t.Errorf("%s Content-Encoding=%q, want uncompressed", tc.path, gotEnc)
		}
	}

	for _, webPath := range []string{"/web/", "/web/index.html", "/web/home"} {
		cold := doCompatTestRequest(t, client, srv.URL, http.MethodGet, webPath, map[string]string{"Accept-Encoding": "gzip"})
		etag := cold.header.Get("ETag")
		if cold.statusCode != http.StatusOK || cold.header.Get("Content-Encoding") != "gzip" || !strings.HasPrefix(etag, `W/"`) {
			t.Fatalf("%s cold: status=%d enc=%q etag=%q", webPath, cold.statusCode, cold.header.Get("Content-Encoding"), etag)
		}
		if countVaryAcceptEncoding(cold.header.Values("Vary")) != 1 {
			t.Errorf("%s cold Vary=%v, want single Accept-Encoding", webPath, cold.header.Values("Vary"))
		}
		warm := doCompatTestRequest(t, client, srv.URL, http.MethodGet, webPath, map[string]string{"Accept-Encoding": "gzip", "If-None-Match": etag})
		if warm.statusCode != http.StatusNotModified || len(warm.body) != 0 || warm.header.Get("ETag") != etag {
			t.Fatalf("%s warm: status=%d len=%d etag=%q", webPath, warm.statusCode, len(warm.body), warm.header.Get("ETag"))
		}
		if countVaryAcceptEncoding(warm.header.Values("Vary")) != 1 {
			t.Errorf("%s warm Vary=%v, want single Accept-Encoding", webPath, warm.header.Values("Vary"))
		}
	}

	headIndex := doCompatTestRequest(t, client, srv.URL, http.MethodHead, "/web/index.html", map[string]string{"Accept-Encoding": "gzip"})
	if headIndex.statusCode != http.StatusOK || len(headIndex.body) != 0 || headIndex.contentLength != int64(len(indexHTML)) || headIndex.header.Get("Content-Encoding") != "" {
		t.Fatalf("HEAD /web/index.html: status=%d body=%d CL=%d enc=%q", headIndex.statusCode, len(headIndex.body), headIndex.contentLength, headIndex.header.Get("Content-Encoding"))
	}
	headInfo := doCompatTestRequest(t, client, srv.URL, http.MethodHead, "/System/Info/Public", map[string]string{"Accept-Encoding": "gzip"})
	if headInfo.statusCode != http.StatusOK || len(headInfo.body) != 0 || headInfo.contentLength <= 0 || !strings.HasPrefix(headInfo.header.Get("ETag"), `W/"`) {
		t.Fatalf("HEAD /System/Info/Public: status=%d body=%d CL=%d etag=%q", headInfo.statusCode, len(headInfo.body), headInfo.contentLength, headInfo.header.Get("ETag"))
	}
}

func TestCompatFontAttachmentCompression(t *testing.T) {
	payload := []byte(strings.Repeat("SFNT_FONT_TABLE_BYTES_0123456789", 40))
	r := chi.NewRouter()
	r.Use(httpstream.CompressExcept(skipCompatMediaCompression, compatCompressibleTypes...))
	r.Get("/Videos/{id}/{source}/Attachments/{index}", func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("name")
		w.Header().Set("Content-Type", playback.SubtitleFontMIMEType(name))
		http.ServeContent(w, r, name, time.Time{}, strings.NewReader(string(payload)))
	})
	srv := httptest.NewServer(r)
	defer srv.Close()
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	defer client.CloseIdleConnections()

	for _, tc := range []struct {
		name         string
		wantCompress bool
	}{
		{"sub.ttf", true},
		{"sub.otf", true},
		{"sub.ttc", true},
		{"sub.woff", false},
		{"sub.woff2", false},
	} {
		res := doCompatTestRequest(t, client, srv.URL, http.MethodGet, "/Videos/m1/s1/Attachments/2?name="+tc.name, map[string]string{"Accept-Encoding": "gzip"})
		if res.statusCode != http.StatusOK {
			t.Fatalf("%s status=%d", tc.name, res.statusCode)
		}
		if res.contentLength != int64(len(res.body)) {
			t.Errorf("%s Content-Length=%d, want %d", tc.name, res.contentLength, len(res.body))
		}
		gotEnc := res.header.Get("Content-Encoding")
		if tc.wantCompress && gotEnc != "gzip" {
			t.Errorf("%s Content-Encoding=%q, want gzip", tc.name, gotEnc)
		}
		if !tc.wantCompress && gotEnc != "" {
			t.Errorf("%s Content-Encoding=%q, want uncompressed", tc.name, gotEnc)
		}
	}
}

func TestCompatRouterJSONConditionalETags(t *testing.T) {
	srv, client, codec, session, _ := newETagRouterTestServer(t)

	uid := session.PseudoUserID.String()
	seriesRoute := codec.EncodeStringID(EncodedIDItem, "series-1")
	movieRoute := codec.EncodeStringID(EncodedIDItem, "movie-1")
	libRoute := codec.EncodeIntID(EncodedIDLibrary, 1)

	endpoints := []struct {
		path string
		auth bool
	}{
		{"/System/Info", false},
		{"/System/Info/Public", false},
		{"/Branding/Configuration", false},
		{"/Users/" + uid + "/Views", true},
		{"/Items/Filters", true},
		{"/Items/Filters2", true},
		{"/Genres", true},
		{"/Studios", true},
		{"/Shows/" + seriesRoute + "/Seasons", true},
		{"/Items/" + movieRoute, true},
		{"/Items?ParentId=" + libRoute, true},
	}

	for _, ep := range endpoints {
		hdrs := map[string]string{"Accept-Encoding": "gzip"}
		if ep.auth {
			hdrs["X-Emby-Token"] = session.Token
		}
		cold := doCompatTestRequest(t, client, srv.URL, http.MethodGet, ep.path, hdrs)
		etag := cold.header.Get("ETag")
		if cold.statusCode != http.StatusOK || !strings.HasPrefix(etag, `W/"`) {
			t.Fatalf("%s cold: status=%d etag=%q", ep.path, cold.statusCode, etag)
		}
		if cold.header.Get("Cache-Control") != "private, no-cache" {
			t.Errorf("%s Cache-Control=%q, want private, no-cache", ep.path, cold.header.Get("Cache-Control"))
		}
		if countVaryAcceptEncoding(cold.header.Values("Vary")) != 1 {
			t.Errorf("%s cold Vary=%v, want single Accept-Encoding", ep.path, cold.header.Values("Vary"))
		}

		// Warm repeat with exact weak ETag and with strong-form ETag (RFC 9110 weak comparison).
		for _, inm := range []string{etag, `"other", ` + strings.TrimPrefix(etag, "W/")} {
			warmHdrs := map[string]string{"Accept-Encoding": "gzip", "If-None-Match": inm}
			if ep.auth {
				warmHdrs["X-Emby-Token"] = session.Token
			}
			warm := doCompatTestRequest(t, client, srv.URL, http.MethodGet, ep.path, warmHdrs)
			if warm.statusCode != http.StatusNotModified || len(warm.body) != 0 || warm.header.Get("ETag") != etag {
				t.Fatalf("%s warm (%s): status=%d len=%d etag=%q", ep.path, inm, warm.statusCode, len(warm.body), warm.header.Get("ETag"))
			}
			if countVaryAcceptEncoding(warm.header.Values("Vary")) != 1 {
				t.Errorf("%s warm Vary=%v, want single Accept-Encoding", ep.path, warm.header.Values("Vary"))
			}
		}

		// Authenticated endpoints MUST reject unauthenticated conditional GETs with 401 before 304.
		if ep.auth {
			for _, inm := range []string{etag, "*"} {
				unauth := doCompatTestRequest(t, client, srv.URL, http.MethodGet, ep.path, map[string]string{"If-None-Match": inm})
				if unauth.statusCode != http.StatusUnauthorized {
					t.Errorf("%s unauthenticated If-None-Match=%s returned %d, want 401", ep.path, inm, unauth.statusCode)
				}
			}
		}
	}
}

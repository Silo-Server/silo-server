package jellycompat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"

	"github.com/go-chi/chi/v5"
)

func TestVideoStreamTokenAuthRouteIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, route, source, psid string
		seeded                    bool
		status                    int
	}{
		{"correct negotiated route", "item", "source", "server-ps", true, 200},
		{"foreign item with own session", "foreign", "source", "server-ps", true, 404},
		{"offered source ID as item route", "source", "source", "server-ps", true, 200},
		{"offered source ID with contradicting MediaSourceId", "source", "unknown", "server-ps", true, 404},
		{"foreign source ID as item route", "foreign-source", "foreign-source", "server-ps", true, 404},
		{"unknown source with own session", "item", "unknown", "server-ps", true, 400},
		{"unknown source with route reuse", "item", "unknown", "client-ps", true, 400},
		{"correct source with route reuse", "item", "source", "client-ps", true, 200},
		{"item source alias", "item", "item", "server-ps", true, 200},
		{"direct file without PlaybackInfo", "item", "source", "client-ps", false, 200},
		{"unknown source without PlaybackInfo", "item", "unknown", "client-ps", false, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, item, wantBody := newStaticDirectPlayHandler(t)
			source := h.codec.EncodeIntID(EncodedIDMediaSource, 42)
			ids := map[string]string{
				"item":           item,
				"source":         source,
				"foreign":        h.codec.EncodeStringID(EncodedIDItem, "movie-2"),
				"foreign-source": h.codec.EncodeIntID(EncodedIDMediaSource, 99),
				"unknown":        "unknown",
			}
			if tc.seeded {
				session, _, err := h.createStaticPlaySession(t.Context(), &Session{Token: "token-1", StreamAppUserID: 1}, item, source, "")
				if err != nil {
					t.Fatal(err)
				}
				session.ID = "server-ps"
				h.playbackStore.Put(*session)
			}
			sessions := NewSessionStore(time.Hour, nil)
			if err := sessions.Put(Session{Token: "token-1", StreamAppUserID: 1, ProfileID: "profile-1"}); err != nil {
				t.Fatal(err)
			}
			router := chi.NewRouter()
			router.With(PlaybackSessionAuth(sessions, h.playbackStore, nil, nil)).Get("/Videos/{id}/stream", h.HandleVideoStream)
			query := url.Values{"Static": {"true"}, "MediaSourceId": {ids[tc.source]}, "PlaySessionId": {tc.psid}}
			req := httptest.NewRequest("GET", "/Videos/"+ids[tc.route]+"/stream?"+query.Encode(), nil)
			req.Header.Set("X-Emby-Token", "token-1")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status %d want %d: %s", rec.Code, tc.status, rec.Body.String())
			}
			if tc.status == 200 && rec.Body.String() != wantBody {
				t.Fatalf("wrong media: %q", rec.Body.String())
			}
			if tc.status != 200 && rec.Body.String() == wantBody {
				t.Fatal("rejected route served media")
			}
			if tc.seeded && tc.status != 200 {
				session, _ := h.playbackStore.Get("server-ps")
				if session.ClientPlaySessionID != "" {
					t.Fatal("rejected route mutated client session binding")
				}
			}
			if !tc.seeded && tc.status != 200 {
				if _, _, ok := h.playbackStore.FindByRoute("token-1", item); ok {
					t.Fatal("invalid source created playback session")
				}
			}
		})
	}
}

func TestSubtitleTokenAuthRouteIdentity(t *testing.T) {
	const body = "1\n00:00:00,000 --> 00:00:01,000\nHello\n"
	path := filepath.Join(t.TempDir(), "movie.srt")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	store := NewPlaybackSessionStore(time.Hour, nil)
	store.Put(PlaybackSession{ID: "ps", CompatToken: "token", RouteItemID: "item", MediaSources: []PlaybackMediaSource{{ID: "source", FileID: 42}}})
	h := &PlaybackHandler{playbackStore: store, fileResolver: testCompatFileResolver{file: &models.MediaFile{ID: 42, ExternalSubtitles: []models.ExternalSubtitle{{Path: path, Format: "srt"}}}}}
	sessions := NewSessionStore(time.Hour, nil)
	if err := sessions.Put(Session{Token: "token", StreamAppUserID: 1}); err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	router.With(PlaybackSessionAuth(sessions, store, nil, nil)).Get("/Videos/{routeItemId}/{routeMediaSourceId}/Subtitles/{routeIndex}/stream.{routeFormat}", h.HandleSubtitleStream)
	for _, tc := range []struct {
		item, source string
		status       int
	}{{"item", "source", 200}, {"foreign", "source", 404}, {"item", "unknown", 404}, {"item", "item", 404}} {
		t.Run(tc.item+"/"+tc.source, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/Videos/"+tc.item+"/"+tc.source+"/Subtitles/1/stream.srt?PlaySessionId=ps", nil)
			req.Header.Set("X-Emby-Token", "token")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status %d want %d: %s", rec.Code, tc.status, rec.Body.String())
			}
			if tc.status == 200 && rec.Body.String() != body {
				t.Fatalf("subtitle %q", rec.Body.String())
			}
		})
	}
}

type multiFileCompatResolver map[int]*models.MediaFile

func (m multiFileCompatResolver) GetByID(_ context.Context, id int) (*models.MediaFile, error) {
	file, ok := m[id]
	if !ok {
		return nil, os.ErrNotExist
	}
	return file, nil
}

// TestVideoStreamMediaSourceRouteWithPlaySessionGrant exercises the JellyCon
// playback sequence: PlaybackInfo negotiated on the item ID, followed by
// credential-less HEAD/GET on /Videos/{mediaSourceId}/stream with static=True,
// PlaySessionId, and MediaSourceId={mediaSourceId}.
func TestVideoStreamMediaSourceRouteWithPlaySessionGrant(t *testing.T) {
	dir := t.TempDir()
	path1, path2 := filepath.Join(dir, "movie-4k.mkv"), filepath.Join(dir, "movie-1080p.mkv")
	if err := os.WriteFile(path1, []byte("4k-stream-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path2, []byte("1080p-stream-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	codec := NewResourceIDCodec()
	itemID := codec.EncodeStringID(EncodedIDItem, "movie-1")
	h := &PlaybackHandler{
		codec: codec,
		content: &stubContentService{detail: &upstreamItemDetail{
			ContentID: "movie-1",
			Type:      "movie",
			Versions: []catalog.FileVersion{
				{FileID: 42, FilePath: path1, Container: "mkv", Duration: 3600, AddedAt: time.Now()},
				{FileID: 43, FilePath: path2, Container: "mkv", Duration: 3600, AddedAt: time.Now()},
			},
		}},
		fileResolver:   multiFileCompatResolver{42: {ID: 42, FilePath: path1}, 43: {ID: 43, FilePath: path2}},
		playbackStore:  NewPlaybackSessionStore(time.Hour, nil),
		deviceProfiles: NewDeviceProfileStore(time.Hour, nil),
		sessionMgr:     &testCompatSessionManager{},
	}
	sessions := NewSessionStore(time.Hour, nil)
	if err := sessions.Put(Session{Token: "token-1", StreamAppUserID: 1, ProfileID: "profile-1"}); err != nil {
		t.Fatal(err)
	}

	router := chi.NewRouter()
	router.With(PlaybackSessionAuth(sessions, nil, nil, nil)).Post("/Items/{id}/PlaybackInfo", h.HandlePlaybackInfo)
	router.With(PlaybackSessionAuth(sessions, h.playbackStore, nil, nil)).Method(http.MethodHead, "/Videos/{id}/stream", http.HandlerFunc(h.HandleVideoStream))
	router.With(PlaybackSessionAuth(sessions, h.playbackStore, nil, nil)).Get("/Videos/{id}/stream", h.HandleVideoStream)

	infoReq := httptest.NewRequest(http.MethodPost, "/Items/"+itemID+"/PlaybackInfo", strings.NewReader(`{}`))
	infoReq.Header.Set("X-Emby-Token", "token-1")
	infoRec := httptest.NewRecorder()
	router.ServeHTTP(infoRec, infoReq)
	if infoRec.Code != http.StatusOK {
		t.Fatalf("PlaybackInfo status = %d: %s", infoRec.Code, infoRec.Body.String())
	}
	var info playbackInfoResponseDTO
	if err := json.Unmarshal(infoRec.Body.Bytes(), &info); err != nil {
		t.Fatalf("unmarshal PlaybackInfo: %v", err)
	}
	if len(info.MediaSources) != 2 || info.PlaySessionID == "" {
		t.Fatalf("unexpected PlaybackInfo response: %+v", info)
	}
	src1, src2 := info.MediaSources[0].ID, info.MediaSources[1].ID
	foreignSrc := codec.EncodeIntID(EncodedIDMediaSource, 99)

	// JellyCon HEAD (CCurlFile::Stat) and GET (CCurlFile::Open) with no auth header.
	for _, method := range []string{http.MethodHead, http.MethodGet} {
		q := url.Values{"static": {"True"}, "PlaySessionId": {info.PlaySessionID}, "MediaSourceId": {src2}}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(method, "/Videos/"+src2+"/stream?"+q.Encode(), nil))
		if rec.Code != http.StatusOK || (method == http.MethodGet && rec.Body.String() != "1080p-stream-bytes") {
			t.Fatalf("%s /Videos/%s/stream status=%d body=%q", method, src2, rec.Code, rec.Body.String())
		}
	}

	// Omitting MediaSourceId when routing by an offered media-source ID still selects that version.
	recNoSource := httptest.NewRecorder()
	router.ServeHTTP(recNoSource, httptest.NewRequest(http.MethodGet, "/Videos/"+src2+"/stream?static=True&PlaySessionId="+url.QueryEscape(info.PlaySessionID), nil))
	if recNoSource.Code != http.StatusOK || recNoSource.Body.String() != "1080p-stream-bytes" {
		t.Fatalf("no-MediaSourceId status=%d body=%q want 200 1080p-stream-bytes", recNoSource.Code, recNoSource.Body.String())
	}

	// Contradicting or foreign media-source IDs are rejected without a token (401) and with one (404).
	for _, tc := range []struct{ name, route, querySource string }{
		{"contradicting sibling version", src2, src1},
		{"foreign media source", foreignSrc, foreignSrc},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := url.Values{"static": {"True"}, "PlaySessionId": {info.PlaySessionID}, "MediaSourceId": {tc.querySource}}
			u := "/Videos/" + tc.route + "/stream?" + q.Encode()
			unauthRec := httptest.NewRecorder()
			router.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, u, nil))
			if unauthRec.Code != http.StatusUnauthorized {
				t.Fatalf("unauthenticated status = %d want 401: %s", unauthRec.Code, unauthRec.Body.String())
			}
			authReq := httptest.NewRequest(http.MethodGet, u, nil)
			authReq.Header.Set("X-Emby-Token", "token-1")
			authRec := httptest.NewRecorder()
			router.ServeHTTP(authRec, authReq)
			if authRec.Code != http.StatusNotFound {
				t.Fatalf("authenticated status = %d want 404: %s", authRec.Code, authRec.Body.String())
			}
		})
	}
}

// TestStaticPlaySessionRejectsUnselectedSourceRouteAlias ensures a Static=true
// play that skipped PlaybackInfo only accepts its reserved source as a route
// alias, not unselected versions that remain in MediaSources.
func TestStaticPlaySessionRejectsUnselectedSourceRouteAlias(t *testing.T) {
	dir := t.TempDir()
	path1, path2 := filepath.Join(dir, "movie-4k.mkv"), filepath.Join(dir, "movie-1080p.mkv")
	if err := os.WriteFile(path1, []byte("4k-stream-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path2, []byte("1080p-stream-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	codec := NewResourceIDCodec()
	itemID := codec.EncodeStringID(EncodedIDItem, "movie-1")
	src1 := codec.EncodeIntID(EncodedIDMediaSource, 42)
	src2 := codec.EncodeIntID(EncodedIDMediaSource, 43)
	h := &PlaybackHandler{
		codec: codec,
		content: &stubContentService{detail: &upstreamItemDetail{
			ContentID: "movie-1",
			Type:      "movie",
			Versions: []catalog.FileVersion{
				{FileID: 42, FilePath: path1, Container: "mkv", Duration: 3600, AddedAt: time.Now()},
				{FileID: 43, FilePath: path2, Container: "mkv", Duration: 3600, AddedAt: time.Now()},
			},
		}},
		fileResolver:  multiFileCompatResolver{42: {ID: 42, FilePath: path1}, 43: {ID: 43, FilePath: path2}},
		playbackStore: NewPlaybackSessionStore(time.Hour, nil),
		sessionMgr:    &testCompatSessionManager{},
	}
	ps, _, err := h.createStaticPlaySession(t.Context(), &Session{Token: "token-1", StreamAppUserID: 1}, itemID, src1, "client-ps")
	if err != nil {
		t.Fatal(err)
	}
	ps.UpstreamSessionID = "up-1"
	ps.UpstreamMediaFileID = 42
	h.playbackStore.Put(*ps)

	sessions := NewSessionStore(time.Hour, nil)
	if err := sessions.Put(Session{Token: "token-1", StreamAppUserID: 1, ProfileID: "profile-1"}); err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	router.With(PlaybackSessionAuth(sessions, h.playbackStore, nil, nil)).Get("/Videos/{id}/stream", h.HandleVideoStream)

	// Reserved source route works without a query MediaSourceId.
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/Videos/"+src1+"/stream?static=True&PlaySessionId="+url.QueryEscape(ps.ID), nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "4k-stream-bytes" {
		t.Fatalf("reserved source status=%d body=%q want 200 4k-stream-bytes", rec.Code, rec.Body.String())
	}

	// Unselected version is rejected as a route alias both with and without MediaSourceId.
	for _, query := range []string{
		"static=True&PlaySessionId=" + url.QueryEscape(ps.ID),
		"static=True&PlaySessionId=" + url.QueryEscape(ps.ID) + "&MediaSourceId=" + url.QueryEscape(src2),
	} {
		unauthRec := httptest.NewRecorder()
		router.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "/Videos/"+src2+"/stream?"+query, nil))
		if unauthRec.Code != http.StatusUnauthorized {
			t.Fatalf("unselected source unauthenticated (%s) status=%d want 401", query, unauthRec.Code)
		}
		authReq := httptest.NewRequest(http.MethodGet, "/Videos/"+src2+"/stream?"+query, nil)
		authReq.Header.Set("X-Emby-Token", "token-1")
		authRec := httptest.NewRecorder()
		router.ServeHTTP(authRec, authReq)
		if authRec.Code != http.StatusNotFound {
			t.Fatalf("unselected source authenticated (%s) status=%d want 404", query, authRec.Code)
		}
	}

	// ID-less, route, and client-session alias lookups for the unselected version
	// must not match src1's static session.
	matched, err := h.playbackStore.FindUnidentifiedPlayback("token-1", src2, "")
	if err != nil || matched != nil {
		t.Fatalf("FindUnidentifiedPlayback(%s) = (%v, %v), want (nil, nil)", src2, matched, err)
	}
	if s, _, ok := h.playbackStore.FindByRoute("token-1", src2); ok {
		t.Fatalf("FindByRoute(%s) matched unselected static session %q", src2, s.ID)
	}
	if s, ok := h.playbackStore.FindFinalizableByClientPlaySessionID("token-1", "client-ps", "", src2); ok {
		t.Fatalf("FindFinalizableByClientPlaySessionID(source=%s) matched unselected static session %q", src2, s.ID)
	}
	if s, ok := h.playbackStore.FindFinalizableByClientPlaySessionID("token-1", "client-ps", "", src1); !ok || s.ID != ps.ID {
		t.Fatalf("FindFinalizableByClientPlaySessionID(source=%s) = (%v, %v), want %q", src1, s, ok, ps.ID)
	}
}

// TestMasterManifestMediaSourceRouteWithoutQuerySource verifies that an
// offered-source master.m3u8 request omitting MediaSourceId resolves the source
// from the route id instead of answering 400.
func TestMasterManifestMediaSourceRouteWithoutQuerySource(t *testing.T) {
	dir := t.TempDir()
	path1, path2 := filepath.Join(dir, "movie-4k.mkv"), filepath.Join(dir, "movie-1080p.mkv")
	if err := os.WriteFile(path1, []byte("4k"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path2, []byte("1080p"), 0o644); err != nil {
		t.Fatal(err)
	}

	codec := NewResourceIDCodec()
	itemID := codec.EncodeStringID(EncodedIDItem, "movie-1")
	src1 := codec.EncodeIntID(EncodedIDMediaSource, 42)
	src2 := codec.EncodeIntID(EncodedIDMediaSource, 43)
	store := NewPlaybackSessionStore(time.Hour, nil)
	store.Put(PlaybackSession{
		ID:          "play-1",
		CompatToken: "token-1",
		ItemID:      "movie-1",
		RouteItemID: itemID,
		MediaSources: []PlaybackMediaSource{
			{ID: src1, FileID: 42, SupportsTranscoding: true},
			{ID: src2, FileID: 43, SupportsTranscoding: true},
		},
	})
	h := &PlaybackHandler{
		codec:         codec,
		playbackStore: store,
		fileResolver:  multiFileCompatResolver{42: {ID: 42, FilePath: path1}, 43: {ID: 43, FilePath: path2}},
	}
	sessions := NewSessionStore(time.Hour, nil)
	if err := sessions.Put(Session{Token: "token-1", StreamAppUserID: 1}); err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	router.With(PlaybackSessionAuth(sessions, store, nil, nil)).Method(http.MethodHead, "/Videos/{id}/master.m3u8", http.HandlerFunc(h.HandleMasterManifest))

	// Offered source route without MediaSourceId query resolves src2 and answers 200.
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/Videos/"+src2+"/master.m3u8?PlaySessionId=play-1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("HEAD offered source master.m3u8 status=%d want 200: %s", rec.Code, rec.Body.String())
	}

	// Item route without MediaSourceId still requires a source (400).
	itemRec := httptest.NewRecorder()
	router.ServeHTTP(itemRec, httptest.NewRequest(http.MethodHead, "/Videos/"+itemID+"/master.m3u8?PlaySessionId=play-1", nil))
	if itemRec.Code != http.StatusBadRequest {
		t.Fatalf("HEAD item route without MediaSourceId status=%d want 400: %s", itemRec.Code, itemRec.Body.String())
	}

	// Contradicting source route and query MediaSourceId is rejected (401 unauth, 404 auth).
	badURL := "/Videos/" + src2 + "/master.m3u8?PlaySessionId=play-1&MediaSourceId=" + src1
	unauthRec := httptest.NewRecorder()
	router.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodHead, badURL, nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("contradicting unauth status=%d want 401", unauthRec.Code)
	}
	authReq := httptest.NewRequest(http.MethodHead, badURL, nil)
	authReq.Header.Set("X-Emby-Token", "token-1")
	authRec := httptest.NewRecorder()
	router.ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusNotFound {
		t.Fatalf("contradicting auth status=%d want 404", authRec.Code)
	}
}

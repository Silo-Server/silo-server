package jellycompat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// newStaticDirectPlayHandler builds a PlaybackHandler wired for an end-to-end
// HandleVideoStream direct-play serve: a real temp file (so ServeDirectPlay
// returns 200), an empty playback store (so resolvePlaybackRoute fails and the
// Static fallback is exercised), and a stub session manager (HandleVideoStream
// calls ensureUpstreamPlayback after the static session is created).
//
// NodePlanner/JWTSecret are left as zero values so the proxy-redirect branch is
// skipped and the handler serves directly. An empty DeviceProfile yields
// SupportsDirectPlay=true (no DirectPlayProfiles to reject), so the serve path
// stays "direct".
func newStaticDirectPlayHandler(t *testing.T) (*PlaybackHandler, string, string) {
	t.Helper()
	dir := t.TempDir()
	filePath := filepath.Join(dir, "movie.mkv")
	if err := os.WriteFile(filePath, []byte("fake media bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	codec := NewResourceIDCodec()
	contentID := "movie-1"
	detail := &upstreamItemDetail{
		ContentID: contentID,
		Type:      "movie",
		Versions: []catalog.FileVersion{{
			FileID:    42,
			FilePath:  filePath,
			Container: "mkv",
			Duration:  3600,
			AddedAt:   time.Now(),
		}},
	}
	handler := &PlaybackHandler{
		codec:         codec,
		content:       &stubContentService{detail: detail},
		fileResolver:  testCompatFileResolver{file: &models.MediaFile{ID: 42, FilePath: filePath}},
		playbackStore: NewPlaybackSessionStore(time.Hour, nil),
		sessionMgr:    &testCompatSessionManager{},
	}
	encodedID := codec.EncodeStringID(EncodedIDItem, contentID)
	return handler, encodedID, "fake media bytes"
}

// TestHandleVideoStream_StaticBypassesNegotiatedCapabilityRejection covers
// clients that explicitly request the static/original file after PlaybackInfo
// created a session whose selected source was marked non-direct-playable by
// codec negotiation. Static=true is a direct-file request, so it must not be
// rejected with "Media source requires transcoding".
func TestHandleVideoStream_StaticBypassesNegotiatedCapabilityRejection(t *testing.T) {
	handler, encodedID, body := newStaticDirectPlayHandler(t)
	sourceID := NewResourceIDCodec().EncodeIntID(EncodedIDMediaSource, 42)
	handler.playbackStore.Put(PlaybackSession{
		ID:          "play-1",
		CompatToken: "token-1",
		ItemID:      "movie-1",
		RouteItemID: encodedID,
		UserID:      "user-1",
		MediaSources: []PlaybackMediaSource{{
			ID:                   sourceID,
			FileID:               42,
			Version:              catalog.FileVersion{FileID: 42, Container: "mkv", Duration: 3600},
			SupportsDirectPlay:   false,
			SupportsDirectStream: false,
			SupportsTranscoding:  true,
		}},
	})

	queries := []string{
		"Static=true&PlaySessionId=play-1&MediaSourceId=" + url.QueryEscape(sourceID),
		"static=true&PlaySessionId=play-1&MediaSourceId=" + url.QueryEscape(sourceID),
	}
	for _, rawQuery := range queries {
		rec := serveStaticStream(handler, encodedID, rawQuery)
		if rec.Code != 200 {
			t.Fatalf("query %q: expected status 200; got %d, body=%s", rawQuery, rec.Code, rec.Body.String())
		}
		if got := rec.Body.String(); got != body {
			t.Errorf("query %q: expected file content %q; got %q", rawQuery, body, got)
		}
	}
}

func TestStaticStreamUsesNegotiatedProgressiveRemux(t *testing.T) {
	for _, tc := range []struct {
		sessionQuery string
		capKbps      int
		wantStatus   int
		wantType     string
	}{
		{"&PlaySessionId=play-1", 0, 200, "video/mp4"},
		{"&PlaySessionId=play-1", 10000, 200, "video/mp4"},
		// A route lookup can find the same source for a client that skipped PlaybackInfo.
		{"", 0, 200, "video/x-matroska"},
		{"&Tag=0123456789abcdef", 0, 200, "video/x-matroska"},
		{"&PlaySessionId=client-generated", 0, 200, "video/x-matroska"},
		{"&PlaySessionId=client-generated", 10000, 400, ""},
	} {
		handler, itemID, _ := newStaticDirectPlayHandler(t)
		source := testCompatSource(handler.codec, testCompatVersion())
		source.SupportsDirectPlay = false
		source.SupportsTranscoding = false
		source.ServerBitrateCapKbps = tc.capKbps
		handler.playbackStore.Put(PlaybackSession{
			ID: "play-1", CompatToken: "token-1", RouteItemID: itemID, MediaSources: []PlaybackMediaSource{source},
		})

		query := "Static=true&MediaSourceId=" + source.ID + tc.sessionQuery
		rec := requestStaticStream(handler, "HEAD", itemID, query)
		if rec.Code != tc.wantStatus || (tc.wantType != "" && rec.Header().Get("Content-Type") != tc.wantType) {
			t.Errorf("%s cap %d = %d %q, want %d %s", query, tc.capKbps, rec.Code, rec.Header().Get("Content-Type"), tc.wantStatus, tc.wantType)
		}
	}
}

// serveStaticStream is requestStaticStream for a GET.
func serveStaticStream(handler *PlaybackHandler, encodedID, rawQuery string) *httptest.ResponseRecorder {
	return requestStaticStream(handler, "GET", encodedID, rawQuery)
}

// requestStaticStream requests /Videos/{id}/stream with the given raw query
// (no leading "?"), the chi "id" route param, and a compat session in context.
func requestStaticStream(handler *PlaybackHandler, method, encodedID, rawQuery string) *httptest.ResponseRecorder {
	target := "/Videos/" + encodedID + "/stream"
	if rawQuery != "" {
		target += "?" + rawQuery
	}
	req := httptest.NewRequest(method, target, nil)
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("id", encodedID)
	ctx := context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx)
	ctx = context.WithValue(ctx, compatSessionKey, &Session{Token: "token-1", StreamAppUserID: 1, ProfileID: "profile-1"})
	req = req.WithContext(ctx)

	rec := httptest.NewRecorder()
	handler.HandleVideoStream(rec, req)
	return rec
}

// The bytes of a progressive response are the play's progress. Opening one that
// delivers nothing, as a HEAD does, is not.
func TestHandleVideoStreamDeliveryIsPlaybackProgress(t *testing.T) {
	handler, encodedID, _ := newStaticDirectPlayHandler(t)
	sourceID := NewResourceIDCodec().EncodeIntID(EncodedIDMediaSource, 42)
	sessions := &testCompatSessionManager{sessions: map[string]*playback.Session{
		"upstream-1": {ID: "upstream-1", MediaFileID: 42, PlayMethod: playback.PlayDirect, BasePlayMethod: playback.PlayDirect},
	}}
	handler.sessionMgr = sessions
	handler.playbackStore.Put(PlaybackSession{
		ID: "play-1", CompatToken: "token-1", ItemID: "movie-1", RouteItemID: encodedID, UserID: "user-1",
		UpstreamSessionID: "upstream-1", UpstreamPlayMethod: "direct", UpstreamMediaFileID: 42,
		MediaSources: []PlaybackMediaSource{{
			ID: sourceID, FileID: 42, Version: catalog.FileVersion{FileID: 42, Container: "mkv", Duration: 3600},
			SupportsDirectPlay: true, SupportsDirectStream: true,
		}},
	})
	query := "Static=true&PlaySessionId=play-1&MediaSourceId=" + url.QueryEscape(sourceID)
	if rec := requestStaticStream(handler, "HEAD", encodedID, query); rec.Code != 200 || len(sessions.delivered) != 0 {
		t.Fatalf("HEAD = %d, delivered %v; want 200 and nothing", rec.Code, sessions.delivered)
	}
	if rec := serveStaticStream(handler, encodedID, query); rec.Code != 200 {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if len(sessions.delivered) != 1 || sessions.delivered[0] != playback.WholeStream {
		t.Fatalf("delivered %v, want one whole stream", sessions.delivered)
	}
	handler.sessionMgr = &lostTransportManager{sessions}
	sessions.delivered = nil
	if rec := serveStaticStream(handler, encodedID, query); rec.Code != 200 || len(sessions.delivered) != 1 {
		t.Fatalf("delivery after local copy disappeared: status %d, reported %v", rec.Code, sessions.delivered)
	}
}

// The copy may disappear between route selection and opening the response.
// The bytes still need to reach the shared progress clock.
type lostTransportManager struct{ *testCompatSessionManager }

func (*lostTransportManager) BeginTransport(string) error { return playback.ErrSessionNotFound }

func TestStaticStreamTagSelectsNegotiatedPlay(t *testing.T) {
	const playID = "f23606be-e720-40a4-8fd1-c149823dbeeb"
	h, item, _ := newStaticDirectPlayHandler(t)
	source := testCompatSource(h.codec, testCompatVersion())
	source.SupportsDirectPlay = false
	source.SupportsTranscoding = false
	source.ETag = compatPlayTag(playID, source.ETag)
	h.playbackStore.Put(PlaybackSession{ID: playID, CompatToken: "token-1", RouteItemID: item, MediaSources: []PlaybackMediaSource{source}})
	// A later negotiation accepts the original MKV for the same item.
	direct := testCompatSource(h.codec, testCompatVersion())
	h.playbackStore.Put(PlaybackSession{ID: "other", CompatToken: "token-1", RouteItemID: item, MediaSources: []PlaybackMediaSource{direct}})

	sessions := NewSessionStore(time.Hour, nil)
	if err := sessions.Put(Session{Token: "token-1", StreamAppUserID: 1, ProfileID: "profile-1"}); err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	router.With(PlaybackSessionAuth(sessions, h.playbackStore, nil, nil)).Head("/Videos/{id}/stream.{container}", h.HandleVideoStream)
	target := "/Videos/" + item + "/stream.mkv?Static=true&mediaSourceId=" + source.ID + "&Tag=" + source.ETag
	if err := sessions.Put(Session{Token: "token-2", StreamAppUserID: 2}); err != nil {
		t.Fatal(err)
	}
	for _, markers := range []string{
		"Static=true&MediaSourceId=" + source.ID + "&mediaSourceId[]=&Tag=" + source.ETag + "&PlaySessionId=F23606BEE72040A48FD1C149823DBEEB",
		"Static=false&MediaSourceId=" + source.ID + "&PlaySessionId=" + playID + "&tag=one&tag=two",
	} {
		rec := requestStaticStream(h, "HEAD", item, markers)
		if rec.Code != 200 || rec.Header().Get("Content-Type") != "video/mp4" {
			t.Errorf("%s got %d %q, want remux", markers, rec.Code, rec.Header().Get("Content-Type"))
		}
	}
	for _, tc := range []struct {
		token string
		want  int
	}{
		{"token-1", 200},
		{"", 200},
		{"token-2", 404},
	} {
		req := httptest.NewRequest("HEAD", target, nil)
		if tc.token != "" {
			req.Header.Set("X-Emby-Token", tc.token)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != tc.want || (tc.want == 200 && rec.Header().Get("Content-Type") != "video/mp4") {
			t.Errorf("token %q: got %d %q, want %d", tc.token, rec.Code, rec.Header().Get("Content-Type"), tc.want)
		}
	}
	h.tm = &playback.TranscodeManager{}
	checkStaticReports(t, h, "F23606BEE72040A48FD1C149823DBEEB")
}

func TestStaticStreamRejectsConflictingPlayMarkers(t *testing.T) {
	h, item, _ := newStaticDirectPlayHandler(t)
	const playID = "f23606be-e720-40a4-8fd1-c149823dbeeb"
	source := testCompatSource(h.codec, testCompatVersion())
	source.ETag = compatPlayTag(playID, source.ETag)
	h.playbackStore.Put(PlaybackSession{ID: playID, CompatToken: "token-1", RouteItemID: item, MediaSources: []PlaybackMediaSource{source}})
	query := "Static=true&MediaSourceId=" + source.ID + "&Tag=" + source.ETag
	for _, extra := range []string{"&PlaySessionId=other", "&tag=other", "&static=false", "&mediasourceid=other", "&PlaySessionId=" + playID + "&playsessionid=other"} {
		if rec := requestStaticStream(h, "HEAD", item, query+extra); rec.Code != 400 {
			t.Errorf("%s got %d, want 400", extra, rec.Code)
		}
	}
}

func TestStaticRemuxFollowupWithCap(t *testing.T) {
	h, item, _ := newStaticDirectPlayHandler(t)
	h.tm = &playback.TranscodeManager{}
	v := testCompatVersion()
	v.FileID = 43
	direct := testCompatSource(h.codec, v)
	direct.ServerBitrateCapKbps = 10000
	remux := testCompatSource(h.codec, testCompatVersion())
	remux.SupportsDirectPlay = false
	remux.SupportsTranscoding = false
	remux.ServerBitrateCapKbps = 10000
	h.playbackStore.Put(PlaybackSession{
		ID: "play-1", CompatToken: "token-1", RouteItemID: item,
		MediaSources: []PlaybackMediaSource{direct, remux},
	})
	for _, selection := range []string{"&MediaSourceId=" + remux.ID, ""} {
		rec := requestStaticStream(h, "HEAD", item, "Static=true&PlaySessionId=play-1"+selection)
		if rec.Code != 200 || rec.Header().Get("Content-Type") != "video/mp4" {
			t.Fatalf("selection %q got %d %q, want remux", selection, rec.Code, rec.Header().Get("Content-Type"))
		}
	}
}

func TestStaticStreamReplacedNegotiation(t *testing.T) {
	const first = "f23606be-e720-40a4-8fd1-c149823dbeeb"
	const second = "a23606be-e720-40a4-8fd1-c149823dbeeb"
	for _, direct := range []bool{true, false} {
		h, item, _ := newStaticDirectPlayHandler(t)
		h.tm = &playback.TranscodeManager{}
		source := testCompatSource(h.codec, testCompatVersion())
		source.SupportsDirectPlay = direct
		source.SupportsTranscoding = false
		oldTag := compatPlayTag(first, source.ETag)
		v := testCompatVersion()
		v.FileID = 43
		other := testCompatSource(h.codec, v)
		for _, id := range []string{first, second} {
			next := source
			next.ETag = compatPlayTag(id, source.ETag)
			if err := h.playbackStore.PutNegotiated(PlaybackSession{ID: id, CompatToken: "token-1", ClientDeviceID: "web-device", RouteItemID: item, MediaSources: []PlaybackMediaSource{other, next}}); err != nil {
				t.Fatal(err)
			}
		}
		marker := "&Tag=" + oldTag
		if direct {
			marker = "&PlaySessionId=" + first
		}
		rec := requestStaticStream(h, "HEAD", item, "Static=true&deviceId=web-device&mediaSourceId="+source.ID+marker)
		if wrong := requestStaticStream(h, "HEAD", item, "Static=true&MediaSourceId="+other.ID+"&Tag="+oldTag); wrong.Code != 404 {
			t.Errorf("replaced tag switched version: %d", wrong.Code)
		}
		want := "video/mp4"
		if direct {
			want = "video/x-matroska"
		}
		if rec.Code != 200 || rec.Header().Get("Content-Type") != want {
			t.Errorf("direct %v got %d %q want %s", direct, rec.Code, rec.Header().Get("Content-Type"), want)
		}
		if direct {
			store := h.playbackStore
			for _, failID := range []bool{true, false} {
				h.playbackStore = unavailableStaticLookup{store, failID}
				retry := requestStaticStream(h, "HEAD", item, "Static=true&mediaSourceId="+source.ID+marker)
				if retry.Code != 200 {
					t.Errorf("displaced retry failID=%v: got %d", failID, retry.Code)
				}
			}
			h.playbackStore = store
		}
		checkStaticReports(t, h, first)
	}
}

func TestStaticStreamExpiredTagUsesCurrentOriginal(t *testing.T) {
	h, item, body := newStaticDirectPlayHandler(t)
	source := testCompatSource(h.codec, testCompatVersion())
	const id = "f23606be-e720-40a4-8fd1-c149823dbeeb"
	h.playbackStore.Put(PlaybackSession{ID: id, CompatToken: "token-1", RouteItemID: item, ExpiresAt: time.Now().Add(-time.Hour)})
	query := "Static=true&MediaSourceId=" + source.ID
	tag := "&Tag=" + compatPlayTag(id, source.ETag)
	for _, marker := range []string{tag, tag, ""} {
		rec := serveStaticStream(h, item, query+marker)
		if rec.Code != 200 || rec.Body.String() != body {
			t.Fatalf("expired tag retry %q: got %d %q, want original file", marker, rec.Code, rec.Body.String())
		}
	}
}

func TestStaticStreamClientIDReports(t *testing.T) {
	h, item, _ := newStaticDirectPlayHandler(t)
	h.tm = &playback.TranscodeManager{}
	const id = "F23606BEE72040A48FD1C149823DBEEB"
	if rec := serveStaticStream(h, item, "Static=true&PlaySessionId="+id); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	checkStaticReports(t, h, id)
}

func checkStaticReports(t *testing.T, h *PlaybackHandler, id string) {
	t.Helper()
	post := func(handler http.HandlerFunc, token string, ticks string) int {
		req := httptest.NewRequest("POST", "/?PlaySessionId="+id, strings.NewReader(`{"PlaySessionId":"`+id+`","PositionTicks":`+ticks+`}`))
		rec := httptest.NewRecorder()
		handler(rec, req.WithContext(context.WithValue(req.Context(), compatSessionKey, &Session{Token: token, StreamAppUserID: 1, ProfileID: "profile-1"})))
		return rec.Code
	}
	mgr := h.sessionMgr.(*testCompatSessionManager)
	if post(h.HandleSessionPlayingPing, "other", "0") != 404 {
		t.Error("foreign ping succeeded")
	}
	post(h.HandleSessionPlayingStopped, "other", "0")
	if code := post(h.HandleSessionPlayingPing, "token-1", "0"); code != 204 {
		t.Errorf("ping = %d", code)
	}
	post(h.HandleSessionPlayingProgress, "token-1", "110000000")
	post(h.HandleSessionPlayingStopped, "token-1", "230000000")
	if got := mgr.progressUpdates; len(got) != 2 || got[0].position != 11 || got[1].position != 23 || len(mgr.stopCalls) != 1 {
		t.Errorf("progress = %+v, stops = %v", got, mgr.stopCalls)
	}
	if post(h.HandleSessionPlayingPing, "token-1", "0") != 404 {
		t.Error("ended play still active")
	}
}

type unavailableStaticLookup struct {
	CompatPlaybackStore
	failID bool
}

func (s unavailableStaticLookup) Lookup(id string) (*PlaybackSession, bool, error) {
	if s.failID {
		return nil, false, context.DeadlineExceeded
	}
	return s.CompatPlaybackStore.Lookup(id)
}

func (s unavailableStaticLookup) LookupReplacement(string, string) (*PlaybackSession, error) {
	return nil, context.DeadlineExceeded
}

func TestStaticStreamCachedAliasDuringOutage(t *testing.T) {
	h, item, _ := newStaticDirectPlayHandler(t)
	const id = "F23606BEE72040A48FD1C149823DBEEB"
	query := "Static=true&PlaySessionId=" + id
	if rec := serveStaticStream(h, item, query); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	store := h.playbackStore
	for _, failID := range []bool{true, false} {
		h.playbackStore = unavailableStaticLookup{store, failID}
		if rec := requestStaticStream(h, "HEAD", item, query); rec.Code != 200 {
			t.Errorf("failID=%v: retry = %d", failID, rec.Code)
		}
		for _, bad := range []string{query + "&MediaSourceId=another", query + "&Tag=" + compatPlayTag(id, "0123456789abcdef"), "Static=true&PlaySessionId=other"} {
			if rec := requestStaticStream(h, "HEAD", item, bad); rec.Code != 503 {
				t.Errorf("failID=%v: %s = %d, want 503", failID, bad, rec.Code)
			}
		}
	}
}

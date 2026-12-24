package jellycompat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-chi/chi/v5"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/playbacktest"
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

// stalledDirectPlay serves a direct play of a large file to a client that
// reads a little and then stops, as the compat session would have authenticated
// it, and returns the handler and a builder of the play's request.
func stalledDirectPlay(t *testing.T, size int64, compat *Session) (*PlaybackHandler, func() *http.Request, *httptest.Server) {
	t.Helper()
	handler, encodedID, _ := newStaticDirectPlayHandler(t)
	handler.fileResolver = testCompatFileResolver{file: &models.MediaFile{ID: 42, FilePath: playbacktest.SparseMedia(t, "movie.mkv", size)}}
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	handler.StreamDeny = playback.NewStreamDeny(rdb)
	handler.OpenStreams = playback.NewOpenStreams()
	handler.StreamDeny.SetOpenStreams(handler.OpenStreams)

	sourceID := NewResourceIDCodec().EncodeIntID(EncodedIDMediaSource, 42)
	handler.sessionMgr = &testCompatSessionManager{sessions: map[string]*playback.Session{
		"upstream-1": {ID: "upstream-1", MediaFileID: 42, PlayMethod: playback.PlayDirect, BasePlayMethod: playback.PlayDirect},
	}}
	handler.playbackStore.Put(PlaybackSession{
		ID: "play-1", CompatToken: "token-1", ItemID: "movie-1", RouteItemID: encodedID, UserID: "user-1",
		UpstreamSessionID: "upstream-1", UpstreamPlayMethod: "direct", UpstreamMediaFileID: 42,
		MediaSources: []PlaybackMediaSource{{
			ID: sourceID, FileID: 42, Version: catalog.FileVersion{FileID: 42, Container: "mkv", Duration: 3600},
			SupportsDirectPlay: true, SupportsDirectStream: true,
		}},
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// What the router's route match and authentication would have set.
		routeCtx := chi.NewRouteContext()
		routeCtx.URLParams.Add("id", encodedID)
		ctx := context.WithValue(r.Context(), chi.RouteCtxKey, routeCtx)
		ctx = context.WithValue(ctx, compatSessionKey, compat)
		handler.HandleVideoStream(w, r.WithContext(ctx))
	}))
	// After the response's own cleanup: Close waits for the handler, and a
	// handler whose client stopped reading waits for its client.
	t.Cleanup(server.Close)
	request := func() *http.Request {
		target := server.URL + "/Videos/" + encodedID + "/stream?Static=true&PlaySessionId=play-1&MediaSourceId=" + url.QueryEscape(sourceID)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		return req
	}
	return handler, request, server
}

// An administrator's terminate denies a direct play's upstream session and
// keeps its row. The response the API is writing ends mid-write, and the
// play's next request is refused: rebuilding the session under the same id
// would serve a stream that the deny cuts again, for as long as the marker
// lives.
func TestHandleVideoStreamDenyEndsAnOpenDirectPlayAndRefusesTheNext(t *testing.T) {
	const size = 256 << 20
	handler, request, server := stalledDirectPlay(t, size, &Session{Token: "token-1", StreamAppUserID: 1, ProfileID: "profile-1"})

	brokenShort := playbacktest.OpenStalled(t, server.Client(), request(), size)
	handler.StreamDeny.Deny(t.Context(), "upstream-1")
	if !brokenShort() {
		t.Fatal("the API went on writing a direct play whose upstream session was denied")
	}
	resp, err := server.Client().Do(request())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusGone {
		t.Fatalf("the ended play's next request = %d, want 410: it would be served and cut again", resp.StatusCode)
	}
}

// Signing out ends a Jellyfin client's direct play already being written,
// as it ends a native one: the response is bound to the Silo login session
// the compat sign-in opened, so the end of that login cuts it.
func TestHandleVideoStreamSignOutEndsAnOpenDirectPlay(t *testing.T) {
	const size = 256 << 20
	handler, request, server := stalledDirectPlay(t, size, &Session{Token: "token-1", StreamAppUserID: 1, ProfileID: "profile-1", LoginSessionID: "login-1"})

	brokenShort := playbacktest.OpenStalled(t, server.Client(), request(), size)
	if cut := handler.OpenStreams.CutLogin(1, "login-1"); cut != 1 {
		t.Fatalf("the sign-out cut %d responses, want the open direct play", cut)
	}
	if !brokenShort() {
		t.Fatal("the API went on writing a direct play after its login session ended")
	}
}

// An upstream session that expires is denied too, but its play was not ended
// by anyone: the client was only silent for a while. The expiry retires the
// play, so the next request starts a new one. Left routable, the play would
// be refused like an administrator's end, at every attempt, because a
// Static=true request that names no play is matched to the same row again.
func TestHandleVideoStreamStartsANewPlayAfterItsUpstreamSessionExpired(t *testing.T) {
	handler, encodedID, body := newStaticDirectPlayHandler(t)
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	handler.StreamDeny = playback.NewStreamDeny(rdb)
	sourceID := NewResourceIDCodec().EncodeIntID(EncodedIDMediaSource, 42)
	sessions := &testCompatSessionManager{sessions: map[string]*playback.Session{
		"upstream-1": {ID: "upstream-1", MediaFileID: 42, PlayMethod: playback.PlayDirect, BasePlayMethod: playback.PlayDirect},
	}}
	handler.sessionMgr = sessions
	handler.playbackStore.Put(PlaybackSession{
		ID: "play-1", CompatToken: "token-1", ItemID: "movie-1", RouteItemID: encodedID, UserID: "user-1",
		UpstreamSessionID: "upstream-1", UpstreamPlayMethod: "direct", UpstreamMediaFileID: 42, TranscodeStarted: true,
		MediaSources: []PlaybackMediaSource{{
			ID: sourceID, FileID: 42, Version: catalog.FileVersion{FileID: 42, Container: "mkv", Duration: 3600},
			SupportsDirectPlay: true, SupportsDirectStream: true,
		}},
	})
	// A Static=true request that names no play, as Infuse sends.
	query := "Static=true&MediaSourceId=" + url.QueryEscape(sourceID)
	if rec := serveStaticStream(handler, encodedID, query); rec.Code != http.StatusOK || sessions.startCalls != 0 {
		t.Fatalf("live play = %d with %d new upstream sessions, want it served by the play's own (body %s)", rec.Code, sessions.startCalls, rec.Body.String())
	}

	// The session manager reaps the idle session and runs the expiry hooks:
	// this handler's, and the native one that writes the deny marker.
	expired := *sessions.sessions["upstream-1"]
	delete(sessions.sessions, "upstream-1")
	handler.handleExpiredSession(&expired)
	handler.StreamDeny.Deny(t.Context(), "upstream-1")

	for attempt := 1; attempt <= 2; attempt++ {
		rec := serveStaticStream(handler, encodedID, query)
		if rec.Code != http.StatusOK || rec.Body.String() != body {
			t.Fatalf("attempt %d after the expiry = %d %q, want the file under a new play", attempt, rec.Code, rec.Body.String())
		}
	}
	if _, stillRoutable := handler.playbackStore.Get("play-1"); stillRoutable || sessions.startCalls != 1 {
		t.Fatalf("expired play still routable: %v; new upstream sessions: %d, want the two attempts to share one new play", stillRoutable, sessions.startCalls)
	}
}

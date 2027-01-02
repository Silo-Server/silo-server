package handlers

import (
	"cmp"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/playbacktest"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

type hookedSessionManager struct {
	*playback.SessionManager
	beginTransportHook func()
}

type errStreamFileResolver struct {
	err error
}

type countingStreamFileResolver struct {
	calls int
}

func (r *countingStreamFileResolver) GetByID(context.Context, int) (*models.MediaFile, error) {
	r.calls++
	return nil, errors.New("file lookup must not run")
}

func (r errStreamFileResolver) GetByID(context.Context, int) (*models.MediaFile, error) {
	return nil, r.err
}

func (m *hookedSessionManager) BeginTransport(sessionID string) error {
	if m.beginTransportHook != nil {
		m.beginTransportHook()
	}
	return m.SessionManager.BeginTransport(sessionID)
}

func TestHandleStreamRejectsProxyRecipeBeforeSessionReconstruction(t *testing.T) {
	const secret = "test-secret"
	card := playback.NewDirectRecipeCard("lost-proxy-stream", 1, "profile-1", 42)
	card.RoutingWorkload = string(noderouting.WorkloadDirectPlay)
	card.RoutingExecution = string(noderouting.ExecutionNone)
	card.RoutingEgress = string(noderouting.EgressProxy)
	token, err := streamtoken.Sign(card.ToClaims(), secret, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	manager := playback.NewSessionManager(0, 0)
	resolver := &countingStreamFileResolver{}
	handler := NewStreamHandler(manager, resolver)
	handler.JWTSecret = secret
	recorder := httptest.NewRecorder()
	handler.HandleStream(recorder, playbackTestRequest(
		http.MethodGet, "/api/v1/stream/lost-proxy-stream?st="+token, nil,
		map[string]string{"session_id": "lost-proxy-stream"},
	))

	if recorder.Code != http.StatusServiceUnavailable || !strings.Contains(recorder.Body.String(), `"error":"routing_policy_unsatisfied"`) {
		t.Fatalf("response = %d %s, want proxy-egress refusal", recorder.Code, recorder.Body.String())
	}
	if resolver.calls != 0 {
		t.Fatalf("file resolver calls = %d, want 0", resolver.calls)
	}
	if _, err := manager.GetSession(card.SessionID); !errors.Is(err, playback.ErrSessionNotFound) {
		t.Fatalf("proxy recipe reconstructed a native session: %v", err)
	}
}

func TestHandleStream_AbortsSessionWhenDirectPlayFileDisappearsAfterPreflight(t *testing.T) {
	filePath := writePlaybackTestMediaFile(t, "movie.mkv")
	file := &models.MediaFile{
		ID:        42,
		ContentID: "movie-1",
		FilePath:  filePath,
		Duration:  3600,
	}
	baseMgr := playback.NewSessionManager(0, 0)
	session, err := baseMgr.StartSession(1, "profile-1", 42, playback.PlayDirect, false)
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	adminStore := &recordingPlaybackAdminStore{}
	syncer := &recordingSessionSyncer{}
	marker := &recordingMissingMarker{}
	sessionMgr := &hookedSessionManager{
		SessionManager: baseMgr,
		beginTransportHook: func() {
			_ = os.Remove(filePath)
		},
	}
	handler := NewStreamHandler(sessionMgr, testPlaybackFileResolver{file: file})
	handler.AdminStore = adminStore
	handler.SessionSyncer = syncer
	handler.MissingMarker = marker

	req := httptest.NewRequest(http.MethodGet, "/api/v1/stream/"+session.ID, nil)
	req = req.WithContext(newAuthorizedPlaybackContext())
	req = withPlaybackRouteParam(req, "session_id", session.ID)

	rr := httptest.NewRecorder()
	handler.HandleStream(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if _, err := baseMgr.GetSession(session.ID); !errors.Is(err, playback.ErrSessionNotFound) {
		t.Fatalf("GetSession error = %v, want %v", err, playback.ErrSessionNotFound)
	}
	if len(marker.ids) != 1 || marker.ids[0] != 42 {
		t.Fatalf("marked ids = %v, want [42]", marker.ids)
	}
	if len(adminStore.deleted) != 1 || adminStore.deleted[0] != session.ID {
		t.Fatalf("deleted sessions = %v, want [%s]", adminStore.deleted, session.ID)
	}
	if len(adminStore.history) != 0 {
		t.Fatalf("history entries = %d, want 0", len(adminStore.history))
	}
	if syncer.calls == 0 {
		t.Fatal("expected session sync after abort")
	}
}

// replanningFileResolver runs replan while a request looks its file up.
type replanningFileResolver struct {
	testPlaybackFileResolver
	replan func()
}

func (r replanningFileResolver) GetByID(ctx context.Context, id int) (*models.MediaFile, error) {
	r.replan()
	return r.testPlaybackFileResolver.GetByID(ctx, id)
}

// TestStreamAbortStopsTheTranscode: once a stream abort removes the session,
// no stop or expiry finds it again, so the abort itself must close the
// session's local transcode and stop its transport on a node.
func TestStreamAbortStopsTheTranscode(t *testing.T) {
	stopped := make(chan string, 4)
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			stopped <- r.URL.Path
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer node.Close()

	manager := playback.NewSessionManager(0, 0)
	manager.RegisterReconstructed(&playback.Session{
		ID: "transcoded", UserID: 1, MediaFileID: 42, PlayMethod: playback.PlayTranscode,
		TranscodeNodeURL: node.URL, TranscodeTransportID: "transcoded-plan1",
	})
	playbackHandler := newKeyedPlaybackHandler(manager)
	outputDir := t.TempDir()
	if !playbackHandler.TranscodeManager().RegisterTranscodeSession("transcoded", playback.NewTranscodeSessionForTest(outputDir)) {
		t.Fatal("could not register the local transcode")
	}
	missing := &models.MediaFile{ID: 42, FilePath: filepath.Join(t.TempDir(), "gone.mkv")}
	// A replan moves the play to another transport while the request runs.
	handler := NewStreamHandler(manager, replanningFileResolver{testPlaybackFileResolver{file: missing}, func() {
		if err := manager.SetTranscodeRoute("transcoded", playback.TranscodeRoute{NodeURL: node.URL, TransportID: "transcoded-plan2"}); err != nil {
			t.Error(err)
		}
	}})
	handler.TM = playbackHandler.TranscodeManager()
	handler.TeardownSession = playbackHandler.TeardownSession

	rr := httptest.NewRecorder()
	handler.HandleStream(rr, playbackTestRequest(http.MethodGet, "/api/v2/stream/transcoded", nil, map[string]string{"session_id": "transcoded"}))

	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if playbackHandler.TranscodeManager().GetTranscodeSession("transcoded") != nil {
		t.Fatal("the local transcode outlived its session")
	}
	if _, err := os.Stat(outputDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the transcode output was left behind: %v", err)
	}
	select {
	case path := <-stopped:
		if path != "/transcode/transcoded-plan2" {
			t.Fatalf("stopped %q on the node, want the transport the play moved to", path)
		}
	default:
		t.Fatal("the node was not told to stop the session's transport")
	}
}

func TestHandleStream_KeepsSessionWhenLookupFailsForNonMissingReason(t *testing.T) {
	baseMgr := playback.NewSessionManager(0, 0)
	session, err := baseMgr.StartSession(1, "profile-1", 42, playback.PlayDirect, false)
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	adminStore := &recordingPlaybackAdminStore{}
	syncer := &recordingSessionSyncer{}
	handler := NewStreamHandler(baseMgr, errStreamFileResolver{err: errors.New("db unavailable")})
	handler.AdminStore = adminStore
	handler.SessionSyncer = syncer

	req := httptest.NewRequest(http.MethodGet, "/api/v1/stream/"+session.ID, nil)
	req = req.WithContext(newAuthorizedPlaybackContext())
	req = withPlaybackRouteParam(req, "session_id", session.ID)

	rr := httptest.NewRecorder()
	handler.HandleStream(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if _, err := baseMgr.GetSession(session.ID); err != nil {
		t.Fatalf("GetSession error = %v, want live session", err)
	}
	if len(adminStore.deleted) != 0 {
		t.Fatalf("deleted sessions = %v, want none", adminStore.deleted)
	}
	if syncer.calls != 0 {
		t.Fatalf("sync calls = %d, want 0", syncer.calls)
	}
}

// A progressive remux can only stream from its seek origin. A URL that opted in
// with remux_range=refuse answers a range past byte 0 with 409 before ffmpeg
// starts, and leaves the session for the client's reopen. Every other request,
// and every request without the opt-in, streams from the origin as before.
func TestHandleStream_RemuxRangeRefusal(t *testing.T) {
	const optIn = "?" + playback.RemuxRangeQueryParam + "=" + playback.RemuxRangeRefuse
	for _, tc := range []struct {
		name, method, query, rangeHeader string
		wantStatus                       int
	}{
		{name: "resumed range", method: http.MethodGet, query: optIn, rangeHeader: "bytes=1048576-", wantStatus: http.StatusConflict},
		{name: "range set reaching past the origin", method: http.MethodGet, query: optIn, rangeHeader: "bytes=0-1,5000-", wantStatus: http.StatusConflict},
		{name: "range from the origin", method: http.MethodGet, query: optIn, rangeHeader: "bytes=0-", wantStatus: http.StatusOK},
		{name: "head", method: http.MethodHead, query: optIn, rangeHeader: "bytes=1048576-", wantStatus: http.StatusOK},
		{name: "resumed range without the opt-in", method: http.MethodGet, rangeHeader: "bytes=1048576-", wantStatus: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := models.MediaFile{
				ID: 42, ContentID: "movie-1", CodecVideo: "h264", CodecAudio: "aac",
				VideoTracks: []models.VideoTrack{{Codec: "h264"}}, Duration: 3600,
				FilePath: writePlaybackTestMediaFile(t, "source.mkv"),
			}
			sessionMgr := playback.NewSessionManager(0, 0)
			session, err := sessionMgr.StartSession(1, "profile-1", file.ID, playback.PlayRemux, false)
			if err != nil {
				t.Fatalf("StartSession: %v", err)
			}
			ffmpeg := filepath.Join(t.TempDir(), "ffmpeg")
			if err := os.WriteFile(ffmpeg, []byte("#!/bin/sh\nprintf muxed\n"), 0o755); err != nil {
				t.Fatalf("write fake ffmpeg: %v", err)
			}
			handler := NewStreamHandler(sessionMgr, testPlaybackFileResolver{file: &file})
			handler.PlaybackConfig = func() config.PlaybackConfig {
				return config.PlaybackConfig{FFmpegPath: ffmpeg}
			}

			req := httptest.NewRequest(tc.method, "/api/v2/stream/"+session.ID+tc.query, nil)
			if tc.rangeHeader != "" {
				req.Header.Set("Range", tc.rangeHeader)
			}
			ctx := WithNativeAPIV2(newAuthorizedPlaybackContext())
			req = req.WithContext(ctx)
			req = withPlaybackRouteParam(req, "session_id", session.ID)
			rr := httptest.NewRecorder()
			handler.HandleStream(rr, req)

			if rr.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d, body = %s", rr.Code, tc.wantStatus, rr.Body.String())
			}
			if tc.wantStatus == http.StatusConflict {
				if strings.Contains(rr.Body.String(), "muxed") {
					t.Fatal("a refused range started the remux")
				}
				if _, err := sessionMgr.GetSession(session.ID); err != nil {
					t.Fatalf("a refused range ended the session: %v", err)
				}
			} else if tc.method == http.MethodGet && rr.Body.String() != "muxed" {
				t.Fatalf("body = %q, want the remux from its origin", rr.Body.String())
			}
		})
	}
}

func TestSubtitleSourceFileIDPinsURLAcrossEffectiveFileSwitch(t *testing.T) {
	session := &playback.Session{MediaFileID: 200, RequestedMediaFileID: 100}

	request := httptest.NewRequest(http.MethodGet, "/subtitles/4.vtt?file_id=100", nil)
	fileID, err := subtitleSourceFileID(request, session)
	if err != nil {
		t.Fatalf("subtitleSourceFileID: %v", err)
	}
	if fileID != 100 {
		t.Fatalf("fileID = %d, want original subtitle source 100", fileID)
	}

	request = httptest.NewRequest(http.MethodGet, "/subtitles/4.vtt?file_id=300", nil)
	if _, err := subtitleSourceFileID(request, session); err == nil {
		t.Fatal("expected unrelated subtitle source file to be rejected")
	}
}

func TestEmbeddedSubtitleExtractionFailures(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		// codec is the track's, subrip when empty; busy makes the node
		// admit no more whole-track reads.
		codec       string
		busy        bool
		status      int
		interrupted bool
	}{
		{name: "before_output", script: "exit 1", status: http.StatusInternalServerError},
		{name: "after_output", script: "printf 'WEBVTT\\n\\n00:00:01.000 --> 00:00:02.000\\nPartial\\n\\n'; exit 1", status: http.StatusOK, interrupted: true},
		{name: "complete", script: "printf 'WEBVTT\\n\\n00:20:01.000 --> 00:20:02.000\\nComplete\\n\\n'", status: http.StatusOK},
		// A busy node answers before any byte, without a demux (the script
		// would fail it).
		{name: "busy_text", script: "exit 1", busy: true, status: http.StatusServiceUnavailable},
		{name: "busy_sup", script: "exit 1", codec: "hdmv_pgs_subtitle", busy: true, status: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ffmpeg := filepath.Join(t.TempDir(), "ffmpeg")
			if err := os.WriteFile(ffmpeg, []byte("#!/bin/sh\n"+tc.script+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			handler := NewStreamHandler(nil, nil)
			handler.PlaybackConfig = func() config.PlaybackConfig { return config.PlaybackConfig{FFmpegPath: ffmpeg} }
			if tc.busy {
				dir := t.TempDir()
				handler.SubtitleCache = playback.NewSubtitleCache(func() string { return dir })
				handler.SubtitleCache.SetEmbeddedSource(busySubtitleSource{})
			}
			codec, format := cmp.Or(tc.codec, "subrip"), []string{"vtt"}
			if playback.IsPGS(codec) {
				format = nil
			}
			file := &models.MediaFile{ID: 42, FilePath: "/synthetic/media.mkv", SubtitleTracks: []models.SubtitleTrack{{Codec: codec, Index: 2}}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				handler.streamEmbeddedSubtitle(w, r, file, 0, format...)
			}))
			defer server.Close()
			response, err := server.Client().Get(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = response.Body.Close() }()
			_, err = io.ReadAll(response.Body)
			if response.StatusCode != tc.status {
				t.Fatalf("status=%d, want %d", response.StatusCode, tc.status)
			}
			if retry := response.Header.Get("Retry-After"); tc.busy && retry != strconv.Itoa(playback.SubtitleReadsRetryAfter) {
				t.Fatalf("Retry-After %q on a busy answer", retry)
			}
			if tc.interrupted && err == nil {
				t.Fatal("failed extraction ended with successful EOF")
			}
			if !tc.interrupted && err != nil {
				t.Fatal(err)
			}
		})
	}
}

// busySubtitleSource is the embedded subtitle source of a node that admits
// no more whole-track reads.
type busySubtitleSource struct{}

func (busySubtitleSource) WholeTrack(context.Context, string, playback.EmbeddedSubtitleRef) (*playback.SubtitlePacketInput, error) {
	return nil, playback.ErrSubtitleReadsBusy
}

func (busySubtitleSource) Window(context.Context, string, playback.EmbeddedSubtitleRef, time.Duration, time.Duration) (*playback.SubtitlePacketInput, error) {
	return nil, playback.ErrSubtitleReadsBusy
}

func (busySubtitleSource) DemuxCopy(context.Context, string, playback.EmbeddedSubtitleRef) (playback.DemuxCopy, error) {
	return playback.DemuxCopy{}, playback.ErrSubtitleReadsBusy
}

func (busySubtitleSource) KeepDemuxed(context.Context, string, playback.EmbeddedSubtitleRef, playback.DemuxCopy, int64, time.Time) error {
	return playback.ErrSubtitleReadsBusy
}

// A direct-play response on the API is one request for the rest of the file.
// A deny of its playback session ends it mid-write, and so does the end of
// the login session whose access token opened it. A response of the same
// account's other login session is left alone.
func TestHandleStreamRevocationEndsOpenDirectPlayResponses(t *testing.T) {
	const size = 256 << 20
	file := &models.MediaFile{ID: 42, CodecVideo: "h264", FilePath: playbacktest.SparseMedia(t, "source.mkv", size)}
	sessionMgr := playback.NewSessionManager(0, 0)
	start := func() string {
		session, err := sessionMgr.StartSession(1, "profile-1", file.ID, playback.PlayDirect, false)
		if err != nil {
			t.Fatal(err)
		}
		return session.ID
	}
	handler := NewStreamHandler(sessionMgr, testPlaybackFileResolver{file: file})
	handler.StreamDeny = relayStreamDeny(t)
	handler.OpenStreams = playback.NewOpenStreams()
	handler.StreamDeny.SetOpenStreams(handler.OpenStreams)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// What the router's authentication and route match would have set.
		sessionID, loginSessionID := r.URL.Query().Get("session"), r.URL.Query().Get("login")
		ctx := apimw.SetClaims(r.Context(), &auth.Claims{UserID: 1, Role: "user", TokenType: auth.TokenTypeAccess, SessionID: loginSessionID})
		handler.HandleStream(w, withPlaybackRouteParam(r.WithContext(apimw.SetProfileID(ctx, "profile-1")), "session_id", sessionID))
	}))
	// After the responses' own cleanups: Close waits for the handlers, and a
	// handler whose client stopped reading waits for its client.
	t.Cleanup(server.Close)
	open := func(sessionID, loginSessionID string) func() bool {
		target := server.URL + "/?session=" + sessionID + "&login=" + loginSessionID
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		return playbacktest.OpenStalled(t, server.Client(), req, size)
	}

	deniedID := start()
	denied := open(deniedID, "login-kept")
	signedOut := open(start(), "login-ended")
	untouched := open(start(), "login-kept")

	handler.StreamDeny.Deny(t.Context(), deniedID)
	if !denied() {
		t.Fatal("the API went on writing a response of a denied session")
	}
	ended := handler.OpenStreams.CutEndedLogins(t.Context(), 1, func(_ context.Context, loginSessionID string, _ int) (bool, error) {
		return loginSessionID != "login-ended", nil
	})
	if ended != 1 || !signedOut() {
		t.Fatalf("the ended login session lost %d responses, want its one broken off", ended)
	}
	if untouched() {
		t.Fatal("a response nobody revoked was broken")
	}
}

type countingSuccessFileResolver struct {
	file  *models.MediaFile
	calls int
}

func (r *countingSuccessFileResolver) GetByID(context.Context, int) (*models.MediaFile, error) {
	r.calls++
	return r.file, nil
}

func TestHandleStreamSkipsFileLookupOnCachedLiveSessionAndEnforcesDeny(t *testing.T) {
	filePath := writePlaybackTestMediaFile(t, "range-cached.mkv")
	file := &models.MediaFile{
		ID:        77,
		ContentID: "movie-77",
		Container: "mkv",
		FilePath:  filePath,
		Duration:  120,
	}
	sessionMgr := playback.NewSessionManager(0, 0)
	session, err := sessionMgr.StartSession(1, "profile-1", file.ID, playback.PlayDirect, false)
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	resolver := &countingSuccessFileResolver{file: file}
	handler := NewStreamHandler(sessionMgr, resolver)
	handler.StreamDeny = relayStreamDeny(t)

	doRange := func(rangeHdr string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v2/stream/"+session.ID, nil)
		req.Header.Set("Range", rangeHdr)
		req = req.WithContext(WithNativeAPIV2(newAuthorizedPlaybackContext()))
		req = withPlaybackRouteParam(req, "session_id", session.ID)
		rr := httptest.NewRecorder()
		handler.HandleStream(rr, req)
		return rr
	}

	if rr := doRange("bytes=0-3"); rr.Code != http.StatusPartialContent {
		t.Fatalf("first range status = %d, want 206; body=%s", rr.Code, rr.Body.String())
	}
	if resolver.calls != 1 {
		t.Fatalf("resolver calls after first range = %d, want 1", resolver.calls)
	}
	if rr := doRange("bytes=4-7"); rr.Code != http.StatusPartialContent {
		t.Fatalf("second range status = %d, want 206; body=%s", rr.Code, rr.Body.String())
	}
	if resolver.calls != 1 {
		t.Fatalf("resolver calls after second range = %d, want 1 (cached)", resolver.calls)
	}

	// Revocation must still deny immediately even when the file metadata is cached.
	handler.StreamDeny.Deny(t.Context(), session.ID)
	if rr := doRange("bytes=0-3"); rr.Code != http.StatusNotFound {
		t.Fatalf("denied range status = %d, want 404", rr.Code)
	}

	// Priming from startPlannedPlaybackV3 avoids even the first GetByID lookup.
	primedSession, err := sessionMgr.StartSession(1, "profile-1", file.ID, playback.PlayDirect, false)
	if err != nil {
		t.Fatalf("StartSession primed: %v", err)
	}
	primeLiveSessionFile(sessionMgr, primedSession.ID, file)
	req := httptest.NewRequest(http.MethodGet, "/api/v2/stream/"+primedSession.ID, nil)
	req.Header.Set("Range", "bytes=0-3")
	req = req.WithContext(WithNativeAPIV2(newAuthorizedPlaybackContext()))
	req = withPlaybackRouteParam(req, "session_id", primedSession.ID)
	rr := httptest.NewRecorder()
	handler.HandleStream(rr, req)
	if rr.Code != http.StatusPartialContent {
		t.Fatalf("primed range status = %d, want 206", rr.Code)
	}
	if resolver.calls != 1 {
		t.Fatalf("primed request hit fileResolver (calls = %d, want 1)", resolver.calls)
	}
}

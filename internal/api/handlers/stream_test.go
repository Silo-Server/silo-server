package handlers

import (
	"cmp"
	"context"
	"encoding/json"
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

	"github.com/go-chi/chi/v5"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/playbacktest"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
	"github.com/Silo-Server/silo-server/internal/subtitles"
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

func TestHandleStreamRejectsCommittedProxyEgressBeforeFileLookup(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			manager := playback.NewSessionManager(0, 0)
			manager.RegisterReconstructed(&playback.Session{
				ID: "proxy-stream", UserID: 1, MediaFileID: 42, PlayMethod: playback.PlayDirect,
				RoutingWorkload: string(noderouting.WorkloadDirectPlay), RoutingExecution: string(noderouting.ExecutionNone),
				RoutingEgress: string(noderouting.EgressProxy),
			})
			resolver := &countingStreamFileResolver{}
			handler := NewStreamHandler(manager, resolver)
			recorder := httptest.NewRecorder()
			handler.HandleStream(recorder, playbackTestRequest(method, "/api/v1/stream/proxy-stream", nil, map[string]string{"session_id": "proxy-stream"}))

			if recorder.Code != http.StatusServiceUnavailable || !strings.Contains(recorder.Body.String(), `"error":"routing_policy_unsatisfied"`) {
				t.Fatalf("response = %d %s, want proxy-egress refusal", recorder.Code, recorder.Body.String())
			}
			if resolver.calls != 0 {
				t.Fatalf("file resolver calls = %d, want 0", resolver.calls)
			}
		})
	}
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

func TestHandleStreamLiveAPIRouteOverridesStaleProxyRecipe(t *testing.T) {
	const secret = "test-secret"
	filePath := writePlaybackTestMediaFile(t, "movie.mp4")
	manager := playback.NewSessionManager(0, 0)
	manager.RegisterReconstructed(&playback.Session{
		ID: "replanned-stream", UserID: 1, MediaFileID: 42, PlayMethod: playback.PlayDirect,
		RoutingWorkload: string(noderouting.WorkloadDirectPlay), RoutingExecution: string(noderouting.ExecutionNone),
		RoutingEgress: string(noderouting.EgressAPI),
	})
	stale := playback.NewDirectRecipeCard("replanned-stream", 1, "profile-1", 42)
	stale.RoutingWorkload = string(noderouting.WorkloadDirectPlay)
	stale.RoutingExecution = string(noderouting.ExecutionNone)
	stale.RoutingEgress = string(noderouting.EgressProxy)
	token, err := streamtoken.Sign(stale.ToClaims(), secret, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	handler := NewStreamHandler(manager, testPlaybackFileResolver{file: &models.MediaFile{ID: 42, FilePath: filePath}})
	handler.JWTSecret = secret
	recorder := httptest.NewRecorder()
	handler.HandleStream(recorder, playbackTestRequest(
		http.MethodGet, "/api/v1/stream/replanned-stream?st="+token, nil,
		map[string]string{"session_id": "replanned-stream"},
	))

	if recorder.Code != http.StatusOK || recorder.Body.String() != "video" {
		t.Fatalf("response = %d %q, want live API route", recorder.Code, recorder.Body.String())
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

// replanDuringStopManager lets a replan, which commits under the lifecycle
// lock, try to move the play while the abort removes its session.
type replanDuringStopManager struct {
	*playback.SessionManager
	replan func()
}

func (m *replanDuringStopManager) StopSession(id string) error {
	committed := make(chan struct{})
	go func() {
		defer close(committed)
		m.replan()
	}()
	// The replan commits here only if the abort does not hold the lock.
	select {
	case <-committed:
	case <-time.After(100 * time.Millisecond):
	}
	return m.SessionManager.StopSession(id)
}

// TestStreamAbortWaitsForAReplan: a replan that commits between the abort's
// read of the session and its removal would start a transcode nothing stops.
func TestStreamAbortWaitsForAReplan(t *testing.T) {
	manager := playback.NewSessionManager(0, 0)
	manager.RegisterReconstructed(&playback.Session{ID: "moving", UserID: 1, MediaFileID: 42, TranscodeTransportID: "plan1"})
	playbackHandler := newKeyedPlaybackHandler(manager)
	replanned := make(chan error, 1)
	stream := NewStreamHandler(&replanDuringStopManager{SessionManager: manager, replan: func() {
		defer playbackHandler.TranscodeManager().LockSessionLifecycle("moving")()
		replanned <- manager.SetTranscodeRoute("moving", playback.TranscodeRoute{TransportID: "plan2"})
	}}, testPlaybackFileResolver{})
	stream.TM = playbackHandler.TranscodeManager()

	stream.abortPlaybackSession(context.Background(), &playback.Session{ID: "moving", MediaFileID: 42})

	if err := <-replanned; !errors.Is(err, playback.ErrSessionNotFound) {
		t.Fatalf("a replan moved the play while it was being ended: %v", err)
	}
}

// TestStreamAbortSparesAPlayMovedToAnotherFile: a late request for a version
// that is gone must not end the play a replan has moved to another version.
func TestStreamAbortSparesAPlayMovedToAnotherFile(t *testing.T) {
	manager := playback.NewSessionManager(0, 0)
	manager.RegisterReconstructed(&playback.Session{ID: "recovered", UserID: 1, MediaFileID: 43})

	NewStreamHandler(manager, testPlaybackFileResolver{}).
		abortPlaybackSession(context.Background(), &playback.Session{ID: "recovered", MediaFileID: 42})

	if _, err := manager.GetSession("recovered"); err != nil {
		t.Fatalf("a request for the old file ended the play: %v", err)
	}
}

// contextPlanStore refuses a canceled request, as PostgreSQL does.
type contextPlanStore struct{ *playback.MemoryPlanStoreV3 }

func (s contextPlanStore) GetAttempt(ctx context.Context, id string) (*playback.AttemptRecordV3, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.MemoryPlanStoreV3.GetAttempt(ctx, id)
}

// TestStreamAbortEndsTheAttemptAfterItsClientLeft: the abort tears the
// transcode down, so the attempt other servers read must end with it.
func TestStreamAbortEndsTheAttemptAfterItsClientLeft(t *testing.T) {
	f := newPlaybackServiceFixture(t)
	memory, ok := f.handler.PlanStoreV3.(*playback.MemoryPlanStoreV3)
	if !ok {
		t.Fatalf("plan store = %T", f.handler.PlanStoreV3)
	}
	stream := NewStreamHandler(f.manager, f.handler.fileResolver)
	stream.PlanStoreV3 = contextPlanStore{memory}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	stream.abortPlaybackSession(ctx, f.session)

	record, err := memory.GetAttempt(context.Background(), f.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if record.StopID != abortStopID(f.session.ID) {
		t.Fatalf("stop ID = %q, want the abort's", record.StopID)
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

// A v3 plan for an audio-only source promises audio/mp4, because a
// declared-tier client probes the advertised MIME with isTypeSupported before
// it will attach a source buffer and "video/mp4" for a stream carrying no video
// track is exactly the mismatch that makes that probe lie. The remux response
// has to keep the promise the plan made.
func TestHandleStream_AudioOnlyRemuxServesAudioContentType(t *testing.T) {
	for _, tc := range []struct {
		name        string
		file        *models.MediaFile
		wantContent string
	}{
		{
			name: "audio only source",
			file: &models.MediaFile{
				ID:         42,
				ContentID:  "audiobook-1",
				BaseType:   "audiobook",
				CodecAudio: "flac",
				Duration:   39600,
			},
			wantContent: playback.AudioOnlyRemuxMIMEV3,
		},
		{
			name: "video source",
			file: &models.MediaFile{
				ID:          42,
				ContentID:   "movie-1",
				CodecVideo:  "h264",
				CodecAudio:  "flac",
				VideoTracks: []models.VideoTrack{{Codec: "h264"}},
				Duration:    3600,
			},
			wantContent: "video/mp4",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := *tc.file
			file.FilePath = writePlaybackTestMediaFile(t, "source.mkv")

			sessionMgr := playback.NewSessionManager(0, 0)
			session, err := sessionMgr.StartSession(1, "profile-1", file.ID, playback.PlayRemux, true)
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

			req := httptest.NewRequest(http.MethodGet, "/api/v1/stream/"+session.ID, nil)
			req = req.WithContext(newAuthorizedPlaybackContext())
			req = withPlaybackRouteParam(req, "session_id", session.ID)

			rr := httptest.NewRecorder()
			handler.HandleStream(rr, req)

			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
			}
			if got := rr.Header().Get("Content-Type"); got != tc.wantContent {
				t.Fatalf("Content-Type = %q, want %q", got, tc.wantContent)
			}
		})
	}
}

// Sending a direct or remux stream's bytes is what keeps its session, so each
// must move the progress clock. A request that sends none must not.
func TestHandleStream_OnlySentMediaIsProgress(t *testing.T) {
	ffmpeg := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(ffmpeg, []byte("#!/bin/sh\nprintf muxed\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, rangeHeader string
		method            playback.PlayMethod
		wantProgress      bool
	}{
		{"direct", "", playback.PlayDirect, true},
		{"direct range", "bytes=0-1", playback.PlayDirect, true},
		{"unsatisfiable range", "bytes=999999999-", playback.PlayDirect, false},
		{"remux", "", playback.PlayRemux, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := &models.MediaFile{ID: 42, CodecVideo: "h264", FilePath: writePlaybackTestMediaFile(t, "source.mkv")}
			sessionMgr := playback.NewSessionManager(0, 0)
			session, err := sessionMgr.StartSession(1, "profile-1", file.ID, tc.method, false)
			if err != nil {
				t.Fatal(err)
			}
			started := session.LastPlaybackAt
			handler := NewStreamHandler(sessionMgr, testPlaybackFileResolver{file: file})
			handler.PlaybackConfig = func() config.PlaybackConfig {
				return config.PlaybackConfig{FFmpegPath: ffmpeg}
			}
			req := httptest.NewRequest(http.MethodGet, "/stream/"+session.ID, nil)
			if tc.rangeHeader != "" {
				req.Header.Set("Range", tc.rangeHeader)
			}
			req = withPlaybackRouteParam(req.WithContext(newAuthorizedPlaybackContext()), "session_id", session.ID)
			rr := httptest.NewRecorder()
			handler.HandleStream(rr, req)

			current, err := sessionMgr.GetSession(session.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got := current.LastPlaybackAt.After(started); got != tc.wantProgress {
				t.Fatalf("status %d, %d bytes: progress = %v, want %v", rr.Code, rr.Body.Len(), got, tc.wantProgress)
			}
		})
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
		v1                               bool
		wantStatus                       int
	}{
		{name: "resumed range", method: http.MethodGet, query: optIn, rangeHeader: "bytes=1048576-", wantStatus: http.StatusConflict},
		{name: "suffix range", method: http.MethodGet, query: optIn, rangeHeader: "bytes=-500", wantStatus: http.StatusConflict},
		{name: "range set reaching past the origin", method: http.MethodGet, query: optIn, rangeHeader: "bytes=0-1,5000-", wantStatus: http.StatusConflict},
		{name: "range from the origin", method: http.MethodGet, query: optIn, rangeHeader: "bytes=0-", wantStatus: http.StatusOK},
		{name: "byte-range probe", method: http.MethodGet, query: optIn, rangeHeader: "bytes=0-1", wantStatus: http.StatusOK},
		{name: "no range", method: http.MethodGet, query: optIn, wantStatus: http.StatusOK},
		{name: "unparseable range", method: http.MethodGet, query: optIn, rangeHeader: "items=5-", wantStatus: http.StatusOK},
		{name: "head", method: http.MethodHead, query: optIn, rangeHeader: "bytes=1048576-", wantStatus: http.StatusOK},
		{name: "resumed range without the opt-in", method: http.MethodGet, rangeHeader: "bytes=1048576-", wantStatus: http.StatusOK},
		{name: "resumed range on the v1 route", v1: true, method: http.MethodGet, query: optIn, rangeHeader: "bytes=1048576-", wantStatus: http.StatusOK},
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
			ctx := newAuthorizedPlaybackContext()
			if !tc.v1 {
				ctx = WithNativeAPIV2(ctx)
			}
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

// TestHandleSubtitle_ListDownloadedSubtitlesErrorReturns500 pins the fix for
// issue #248: a failure listing downloaded subtitles must surface as a 500 with
// an "internal_error" code, not be swallowed and reported to the client as a
// generic "Subtitle track not found" 404 (which made a real backing-store
// failure look like an intermittent client-side subtitle bug).
func TestHandleSubtitle_ListDownloadedSubtitlesErrorReturns500(t *testing.T) {
	// No external or embedded tracks, so track index 0 falls through to the
	// downloaded-subtitle branch that queries the repository.
	file := &models.MediaFile{
		ID:        42,
		ContentID: "movie-1",
		FilePath:  "/tmp/movie.mkv",
		Duration:  3600,
	}
	baseMgr := playback.NewSessionManager(0, 0)
	session, err := baseMgr.StartSession(1, "profile-1", 42, playback.PlayDirect, false)
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	handler := NewStreamHandler(baseMgr, testPlaybackFileResolver{file: file})
	handler.SubtitleRepo = &handlerMockSubtitleRepo{listErr: errors.New("db unavailable")}
	handler.SubtitleBlobs = newMockBlobStoreForHandler()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/stream/"+session.ID+"/subtitles/0.vtt", nil)
	req = req.WithContext(newAuthorizedPlaybackContext())
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("session_id", session.ID)
	routeCtx.URLParams.Add("track", "0.vtt")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx))

	rr := httptest.NewRecorder()
	handler.HandleSubtitle(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body: %v (body = %s)", err, rr.Body.String())
	}
	if body.Error != "internal_error" {
		t.Fatalf("error code = %q, want %q (body = %s)", body.Error, "internal_error", rr.Body.String())
	}
}

func TestHandleSubtitleUsesBoundDownloadedIdentityAfterInventoryReorder(t *testing.T) {
	file := &models.MediaFile{ID: 42, ContentID: "movie-1", FilePath: "/tmp/movie.mkv", Duration: 3600}
	baseMgr := playback.NewSessionManager(0, 0)
	session, err := baseMgr.StartSession(1, "profile-1", 42, playback.PlayDirect, false)
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	repo := newMockSubtitleRepoForHandler()
	repo.subtitles[71] = &subtitles.DownloadedSubtitle{ID: 71, MediaFileID: 42, Format: subtitles.FormatVTT, S3Key: "selected-71.vtt"}
	// The mutable ordinal now points at a different subtitle. An ID-bound URL
	// must still fetch 71 without consulting this reordered list.
	repo.list = []subtitles.DownloadedSubtitle{
		{ID: 72, MediaFileID: 42, Format: subtitles.FormatVTT, S3Key: "other-72.vtt"},
		{ID: 71, MediaFileID: 42, Format: subtitles.FormatVTT, S3Key: "selected-71.vtt"},
	}
	handler := NewStreamHandler(baseMgr, testPlaybackFileResolver{file: file})
	handler.SubtitleRepo = repo
	handler.SubtitleBlobs = subtitleContentBlobStore{objects: map[string][]byte{
		"selected-71.vtt": []byte("WEBVTT\n\n00:00.000 --> 00:01.000\nselected-71\n"),
		"other-72.vtt":    []byte("WEBVTT\n\n00:00.000 --> 00:01.000\nother-72\n"),
	}}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/stream/"+session.ID+"/subtitles/0.vtt?file_id=42&downloaded_subtitle_id=71", nil)
	req = req.WithContext(newAuthorizedPlaybackContext())
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("session_id", session.ID)
	routeCtx.URLParams.Add("track", "0.vtt")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx))

	rr := httptest.NewRecorder()
	handler.HandleSubtitle(rr, req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "selected-71") || strings.Contains(rr.Body.String(), "other-72") {
		t.Fatalf("status = %d, body = %q", rr.Code, rr.Body.String())
	}
}

// A downloaded SRT row with a stored timing correction is retimed before the
// WebVTT conversion, on the ID-bound and ordinal URLs, and the original SRT
// representation carries the same correction.
func TestHandleSubtitleAppliesDownloadedSubtitleTiming(t *testing.T) {
	const stored = "1\n00:00:01,000 --> 00:00:02,000\nHello\n"
	file := &models.MediaFile{ID: 42, ContentID: "movie-1", FilePath: "/tmp/movie.mkv", Duration: 3600}
	baseMgr := playback.NewSessionManager(0, 0)
	session, err := baseMgr.StartSession(1, "profile-1", 42, playback.PlayDirect, false)
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	repo := newMockSubtitleRepoForHandler()
	row := subtitles.DownloadedSubtitle{ID: 71, MediaFileID: 42, Format: subtitles.FormatSRT, S3Key: "timed-71.srt",
		Timing: subtitles.Timing{OffsetMS: 2500, Scale: 1}}
	repo.subtitles[71] = &row
	repo.list = []subtitles.DownloadedSubtitle{row}
	handler := NewStreamHandler(baseMgr, testPlaybackFileResolver{file: file})
	handler.SubtitleRepo = repo
	handler.SubtitleBlobs = subtitleContentBlobStore{objects: map[string][]byte{"timed-71.srt": []byte(stored)}}
	plays := &recordedPlays{}
	handler.PlaySync = plays

	serve := func(prefix, track, query string, native bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, prefix+session.ID+"/subtitles/"+track+"?"+query, nil)
		ctx := newAuthorizedPlaybackContext()
		if native {
			ctx = WithNativeAPIV2(ctx)
		}
		routeCtx := chi.NewRouteContext()
		routeCtx.URLParams.Add("session_id", session.ID)
		routeCtx.URLParams.Add("track", track)
		req = req.WithContext(context.WithValue(ctx, chi.RouteCtxKey, routeCtx))
		rr := httptest.NewRecorder()
		handler.HandleSubtitle(rr, req)
		return rr
	}
	for _, query := range []string{"file_id=42&downloaded_subtitle_id=71", "file_id=42"} {
		rr := serve("/api/v1/stream/", "0.vtt", query, false)
		body := rr.Body.String()
		if rr.Code != http.StatusOK || !strings.HasPrefix(body, "WEBVTT") || !strings.Contains(body, "00:00:03.500 --> 00:00:04.500") {
			t.Fatalf("?%s = %d %q", query, rr.Code, body)
		}
		if got := rr.Header().Get("Cache-Control"); got != "private, no-cache" {
			t.Fatalf("?%s Cache-Control = %q", query, got)
		}
	}
	rr := serve("/api/v2/stream/", "0.srt", "file_id=42&original=1&downloaded_subtitle_id=71", true)
	if want := "1\n00:00:03,500 --> 00:00:04,500\nHello\n"; rr.Code != http.StatusOK || rr.Body.String() != want {
		t.Fatalf("original SRT = %d %q, want %q", rr.Code, rr.Body.String(), want)
	}
	// Both routes to the stored row, the pinned ID and the ordinal, are plays.
	played := subtitles.SyncTarget{MediaFileID: 42, StoredID: 71}
	if len(plays.targets) != 3 || plays.targets[0] != played || plays.targets[1] != played || plays.targets[2] != played {
		t.Fatalf("played %+v", plays.targets)
	}
}

type sidecarTimings map[string]*subtitles.ExternalTiming

func (s sidecarTimings) ExternalTiming(_ context.Context, _ int, sha string) (*subtitles.ExternalTiming, error) {
	return s[sha], nil
}

// A sidecar on disk is served with the correction stored for its bytes, on
// every representation, and revalidated because the correction can change.
// recordedPlays stands in for the sync service and records played subtitles.
type recordedPlays struct{ targets []subtitles.SyncTarget }

func (p *recordedPlays) SubtitlePlayed(_ context.Context, target subtitles.SyncTarget) {
	p.targets = append(p.targets, target)
}

func TestHandleSubtitleAppliesSidecarTiming(t *testing.T) {
	const onDisk = "1\n00:00:01,000 --> 00:00:02,000\nHello\n"
	path := filepath.Join(t.TempDir(), "movie.en.srt")
	if err := os.WriteFile(path, []byte(onDisk), 0o600); err != nil {
		t.Fatal(err)
	}
	file := &models.MediaFile{ID: 42, ContentID: "movie-1", FilePath: "/tmp/movie.mkv", Duration: 3600,
		ExternalSubtitles: []models.ExternalSubtitle{{Path: path, Language: "eng", Format: "srt"}}}
	baseMgr := playback.NewSessionManager(0, 0)
	session, err := baseMgr.StartSession(1, "profile-1", 42, playback.PlayDirect, false)
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	handler := NewStreamHandler(baseMgr, testPlaybackFileResolver{file: file})
	handler.ExternalTimings = sidecarTimings{subtitles.ContentSHA256([]byte(onDisk)): {Timing: subtitles.Timing{OffsetMS: 2500, Scale: 1}, Revision: 2}}
	plays := &recordedPlays{}
	handler.PlaySync = plays
	method := http.MethodGet

	serve := func(prefix, track, query string, native bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, prefix+session.ID+"/subtitles/"+track+"?"+query, nil)
		ctx := newAuthorizedPlaybackContext()
		if native {
			ctx = WithNativeAPIV2(ctx)
		}
		routeCtx := chi.NewRouteContext()
		routeCtx.URLParams.Add("session_id", session.ID)
		routeCtx.URLParams.Add("track", track)
		req = req.WithContext(context.WithValue(ctx, chi.RouteCtxKey, routeCtx))
		rr := httptest.NewRecorder()
		handler.HandleSubtitle(rr, req)
		return rr
	}
	rr := serve("/api/v1/stream/", "0.vtt", "file_id=42&external_subtitle_key="+playback.ExternalSubtitlePathKeyV3(path), false)
	if body := rr.Body.String(); rr.Code != http.StatusOK || !strings.HasPrefix(body, "WEBVTT") || !strings.Contains(body, "00:00:03.500 --> 00:00:04.500") {
		t.Fatalf("vtt = %d %q", rr.Code, body)
	}
	if got := rr.Header().Get("Cache-Control"); got != "private, no-cache" {
		t.Fatalf("Cache-Control = %q", got)
	}
	rr = serve("/api/v2/stream/", "0.srt", "file_id=42&original=1", true)
	if want := "1\n00:00:03,500 --> 00:00:04,500\nHello\n"; rr.Code != http.StatusOK || rr.Body.String() != want {
		t.Fatalf("original SRT = %d %q, want %q", rr.Code, rr.Body.String(), want)
	}
	// Each delivery tells the sync service the sidecar is being played; a
	// HEAD request only asks about it.
	method = http.MethodHead
	serve("/api/v2/stream/", "0.srt", "file_id=42&original=1", true)
	method = http.MethodGet
	played := subtitles.SyncTarget{MediaFileID: 42, ExternalPath: path}
	if len(plays.targets) != 2 || plays.targets[0] != played || plays.targets[1] != played {
		t.Fatalf("played %+v", plays.targets)
	}

	// Edited on disk, the sidecar no longer matches its old correction.
	if err := os.WriteFile(path, []byte("1\n00:00:01,000 --> 00:00:02,000\nHello there\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rr = serve("/api/v1/stream/", "0.vtt", "file_id=42", false); !strings.Contains(rr.Body.String(), "00:00:01.000 --> 00:00:02.000") {
		t.Fatalf("edited sidecar = %d %q", rr.Code, rr.Body.String())
	}
}

type subtitleContentBlobStore struct {
	objects map[string][]byte
}

func (subtitleContentBlobStore) Put(context.Context, string, []byte) error { return nil }
func (c subtitleContentBlobStore) Get(_ context.Context, key string) ([]byte, error) {
	return append([]byte(nil), c.objects[key]...), nil
}
func (subtitleContentBlobStore) Delete(context.Context, string) error { return nil }

// A .vtt request for a bitmap (PGS) embedded track must be rejected up front:
// PGS passes the burn-in guard because it is deliverable as .sup, but it has
// no text to convert, so forcing WebVTT would spawn an ffmpeg that always
// fails after the 200 and headers are committed.
func TestHandleSubtitle_BitmapTrackVTTRequestReturns415(t *testing.T) {
	file := &models.MediaFile{
		ID:        42,
		ContentID: "movie-1",
		FilePath:  "/tmp/movie.mkv",
		Duration:  3600,
		SubtitleTracks: []models.SubtitleTrack{
			{Index: 0, Language: "eng", Codec: "hdmv_pgs_subtitle"},
		},
	}
	baseMgr := playback.NewSessionManager(0, 0)
	session, err := baseMgr.StartSession(1, "profile-1", 42, playback.PlayDirect, false)
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	handler := NewStreamHandler(baseMgr, testPlaybackFileResolver{file: file})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/stream/"+session.ID+"/subtitles/0.vtt", nil)
	req = req.WithContext(newAuthorizedPlaybackContext())
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("session_id", session.ID)
	routeCtx.URLParams.Add("track", "0.vtt")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx))

	rr := httptest.NewRecorder()
	handler.HandleSubtitle(rr, req)

	if rr.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, body = %s; want 415", rr.Code, rr.Body.String())
	}
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body: %v (body = %s)", err, rr.Body.String())
	}
	if body.Error != "unsupported_media_type" {
		t.Fatalf("error code = %q, want %q", body.Error, "unsupported_media_type")
	}
}

func TestHandleSubtitle_ExternalASSTrackASSRequestReturnsRawASS(t *testing.T) {
	const assBody = "[Script Info]\nTitle: Test\n"
	subtitlePath := filepath.Join(t.TempDir(), "movie.en.ass")
	if err := os.WriteFile(subtitlePath, []byte(assBody), 0o644); err != nil {
		t.Fatal(err)
	}
	file := &models.MediaFile{
		ID:                42,
		ContentID:         "movie-1",
		FilePath:          "/tmp/movie.mkv",
		Duration:          3600,
		ExternalSubtitles: []models.ExternalSubtitle{{Path: subtitlePath, Language: "eng", Format: "ass"}},
	}
	baseMgr := playback.NewSessionManager(0, 0)
	session, err := baseMgr.StartSession(1, "profile-1", 42, playback.PlayDirect, false)
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	handler := NewStreamHandler(baseMgr, testPlaybackFileResolver{file: file})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/stream/"+session.ID+"/subtitles/0.ass", nil)
	req = req.WithContext(newAuthorizedPlaybackContext())
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("session_id", session.ID)
	routeCtx.URLParams.Add("track", "0.ass")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx))
	rr := httptest.NewRecorder()
	handler.HandleSubtitle(rr, req)
	if rr.Code != http.StatusOK || rr.Body.String() != assBody {
		t.Fatalf("status = %d, content-type = %q, body = %q; want raw ASS", rr.Code, rr.Header().Get("Content-Type"), rr.Body.String())
	}
	if got := rr.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/x-ssa") {
		t.Fatalf("content type = %q, want raw ASS", got)
	}
}

func TestHandleSubtitleAllowsAPIAuxiliaryResourceForProxyRoutedSession(t *testing.T) {
	file := &models.MediaFile{
		ID:                42,
		ContentID:         "movie-1",
		FilePath:          "/missing/movie.mkv",
		ExternalSubtitles: []models.ExternalSubtitle{{Path: "/missing/movie.en.srt", Language: "eng", Format: "srt"}},
	}
	manager := playback.NewSessionManager(0, 0)
	manager.RegisterReconstructed(&playback.Session{
		ID: "proxy-subtitle", UserID: 1, MediaFileID: file.ID, PlayMethod: playback.PlayDirect,
		RoutingWorkload: string(noderouting.WorkloadDirectPlay), RoutingExecution: string(noderouting.ExecutionNone),
		RoutingEgress: string(noderouting.EgressProxy),
	})
	handler := NewStreamHandler(manager, testPlaybackFileResolver{file: file})
	recorder := httptest.NewRecorder()
	handler.HandleSubtitle(recorder, playbackTestRequest(
		http.MethodHead,
		"/api/v1/stream/proxy-subtitle/subtitles/0.vtt",
		nil,
		map[string]string{"session_id": "proxy-subtitle", "track": "0.vtt"},
	))

	if recorder.Code != http.StatusOK || recorder.Body.Len() != 0 || !strings.HasPrefix(recorder.Header().Get("Content-Type"), "text/vtt") {
		t.Fatalf("HEAD status=%d type=%q body=%q", recorder.Code, recorder.Header().Get("Content-Type"), recorder.Body.String())
	}
}

func TestHandleSubtitle_EmbeddedPGSSupportsCachedHEADAndRange(t *testing.T) {
	file := &models.MediaFile{
		ID:        42,
		ContentID: "movie-1",
		FilePath:  writePlaybackTestMediaFile(t, "movie.mkv"),
		Duration:  3600,
		// The external track deliberately occupies combined ordinal 0. The PGS
		// container track is therefore addressed as ordinal 1, even though its
		// embedded subtitle-stream index is 0.
		ExternalSubtitles: []models.ExternalSubtitle{{Path: "/tmp/movie.en.srt", Format: "srt"}},
		SubtitleTracks:    []models.SubtitleTrack{{Index: 2, Language: "eng", Codec: "hdmv_pgs_subtitle"}},
	}
	baseMgr := playback.NewSessionManager(0, 0)
	session, err := baseMgr.StartSession(1, "profile-1", file.ID, playback.PlayDirect, false)
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	cacheRoot := t.TempDir()
	cache := playback.NewSubtitleCache(func() string { return cacheRoot })
	warmReq := httptest.NewRequest(http.MethodGet, "/sub.sup", nil)
	warmRR := httptest.NewRecorder()
	if err := cache.ServeSUPExtract(warmRR, warmReq, playback.StreamExtractOpts{
		InputPath: file.FilePath, TrackIndex: 0, SourceCodec: "hdmv_pgs_subtitle",
	}, func(_ context.Context, opts playback.StreamExtractOpts) error {
		_, err := opts.Writer.Write([]byte("SUP PAYLOAD"))
		return err
	}); err != nil {
		t.Fatalf("warm PGS cache: %v", err)
	}

	handler := NewStreamHandler(baseMgr, testPlaybackFileResolver{file: file})
	handler.SubtitleCache = cache
	request := func(method, rangeHeader string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1/stream/"+session.ID+"/subtitles/1.sup?file_id=42", nil)
		req = req.WithContext(newAuthorizedPlaybackContext())
		if rangeHeader != "" {
			req.Header.Set("Range", rangeHeader)
		}
		routeCtx := chi.NewRouteContext()
		routeCtx.URLParams.Add("session_id", session.ID)
		routeCtx.URLParams.Add("track", "1.sup")
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx))
		rr := httptest.NewRecorder()
		handler.HandleSubtitle(rr, req)
		return rr
	}

	head := request(http.MethodHead, "")
	if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("Content-Type") != "application/octet-stream" || head.Header().Get("Content-Length") != "11" {
		t.Fatalf("HEAD status=%d type=%q length=%q body=%q", head.Code, head.Header().Get("Content-Type"), head.Header().Get("Content-Length"), head.Body.String())
	}
	ranged := request(http.MethodGet, "bytes=4-10")
	if ranged.Code != http.StatusPartialContent || ranged.Body.String() != "PAYLOAD" || ranged.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("Range status=%d type=%q body=%q", ranged.Code, ranged.Header().Get("Content-Type"), ranged.Body.String())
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

func TestHandleTransportStartFailure_KeepsSessionForNonMissingError(t *testing.T) {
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
	handler := NewStreamHandler(baseMgr, testPlaybackFileResolver{file: file})
	handler.AdminStore = adminStore
	handler.SessionSyncer = syncer

	handler.handleTransportStartFailure(context.Background(), session, file, errors.New("ffmpeg unavailable"))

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

func TestSubtitleDefaultRequestReturnsWholeTrack(t *testing.T) {
	for _, query := range []string{"", "?file_id=42", "?duration=invalid", "?position=NaN", "?position=+Inf"} {
		req := httptest.NewRequest(http.MethodGet, "/subtitles/0.vtt"+query, nil)
		if got := subtitleSeekPosition(req); got != 0 {
			t.Errorf("query %q seek = %v, want full track from zero", query, got)
		}
		if got := subtitleWindowDuration(req); got != 0 {
			t.Errorf("query %q duration = %v, want complete track", query, got)
		}
	}
}

func TestSubtitleExplicitWindow(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/subtitles/0.vtt?position=1200&duration=600", nil)
	if got := subtitleSeekPosition(req); got != 1200 {
		t.Fatalf("seek = %v", got)
	}
	if got := subtitleWindowDuration(req); got != 600 {
		t.Fatalf("duration = %v", got)
	}
	req = httptest.NewRequest(http.MethodGet, "/subtitles/0.vtt?duration=600", nil)
	if got := subtitleSeekPosition(req); got != 0 {
		t.Fatalf("duration-only seek = %v, want zero", got)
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

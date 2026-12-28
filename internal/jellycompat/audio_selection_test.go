package jellycompat

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tonemap"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
)

type testCompatSessionManager struct {
	sessions            map[string]*playback.Session
	audioTrackCalls     []compatAudioTrackCall
	progressCalls       int
	progressUpdates     []compatProgressCall
	stopCalls           []string
	startCalls          int
	beginTransportCalls []string
	endTransportCalls   []string
	// detached records FinishDetached snapshots with their end reason.
	detached []compatDetachedEnd
	// startErr fails StartSession.
	startErr error
	// delivered records the segments TouchPlayback was told about.
	deliveredMu sync.Mutex
	delivered   []int
	// positionReports records the reports TouchPosition was told about.
	positionReports []playback.PositionReport
}

type compatDetachedEnd struct {
	session playback.Session
	reason  string
}

func (m *testCompatSessionManager) FinishDetached(ctx context.Context, s playback.Session) {
	m.detached = append(m.detached, compatDetachedEnd{session: s, reason: playback.EndReasonFromContext(ctx)})
}

type compatAudioTrackCall struct {
	sessionID       string
	audioTrackIndex int
	method          playback.PlayMethod
}

type compatProgressCall struct {
	sessionID string
	position  float64
	isPaused  bool
}

type failAfterMutationPlaybackStore struct {
	CompatPlaybackStore
	failNext bool
}

func (s *failAfterMutationPlaybackStore) Update(id string, fn func(*PlaybackSession) error) error {
	err := s.CompatPlaybackStore.Update(id, fn)
	if err == nil && s.failNext {
		s.failNext = false
		return errors.New("durable update failed after cache mutation")
	}
	return err
}

func (m *testCompatSessionManager) StartSession(userID int, profileID string, fileID int, method playback.PlayMethod, transcodeAudio bool) (*playback.Session, error) {
	m.startCalls++
	if m.startErr != nil {
		return nil, m.startErr
	}
	session := &playback.Session{
		ID:             "upstream-started",
		UserID:         userID,
		ProfileID:      profileID,
		MediaFileID:    fileID,
		PlayMethod:     method,
		BasePlayMethod: method,
		TranscodeAudio: transcodeAudio,
	}
	if m.sessions == nil {
		m.sessions = make(map[string]*playback.Session)
	}
	m.sessions[session.ID] = session
	return session, nil
}

func (m *testCompatSessionManager) MarkStopReported(sessionID string) error {
	if m.sessions != nil {
		session, ok := m.sessions[sessionID]
		if !ok {
			return playback.ErrSessionNotFound
		}
		session.StopReported = true
	}
	return nil
}

func (m *testCompatSessionManager) UpdateProgress(sessionID string, position float64, isPaused bool) error {
	m.progressCalls++
	m.progressUpdates = append(m.progressUpdates, compatProgressCall{
		sessionID: sessionID,
		position:  position,
		isPaused:  isPaused,
	})
	if m.sessions != nil {
		session, ok := m.sessions[sessionID]
		if !ok {
			return playback.ErrSessionNotFound
		}
		session.Position = position
		session.IsPaused = isPaused
		session.StopReported = false
	}
	return nil
}

func (m *testCompatSessionManager) TouchPlayback(_ string, segment int) {
	m.deliveredMu.Lock()
	defer m.deliveredMu.Unlock()
	m.delivered = append(m.delivered, segment)
}

func (m *testCompatSessionManager) TouchPosition(_ string, report playback.PositionReport) {
	m.positionReports = append(m.positionReports, report)
}

func (m *testCompatSessionManager) BeginTransport(sessionID string) error {
	m.beginTransportCalls = append(m.beginTransportCalls, sessionID)
	if m.sessions != nil {
		if _, ok := m.sessions[sessionID]; !ok {
			return playback.ErrSessionNotFound
		}
	}
	return nil
}

func (m *testCompatSessionManager) EndTransport(sessionID string) error {
	m.endTransportCalls = append(m.endTransportCalls, sessionID)
	if m.sessions != nil {
		if _, ok := m.sessions[sessionID]; !ok {
			return playback.ErrSessionNotFound
		}
	}
	return nil
}

func (m *testCompatSessionManager) UpdateAudioTrack(sessionID string, audioTrackIndex int, method playback.PlayMethod) error {
	m.audioTrackCalls = append(m.audioTrackCalls, compatAudioTrackCall{
		sessionID:       sessionID,
		audioTrackIndex: audioTrackIndex,
		method:          method,
	})
	if session, ok := m.sessions[sessionID]; ok {
		session.AudioTrackIndex = audioTrackIndex
		session.BasePlayMethod = method
		if session.PlayMethod != playback.PlayTranscode || method == playback.PlayTranscode {
			session.PlayMethod = method
		}
	}
	return nil
}

func (m *testCompatSessionManager) StopSession(sessionID string) error {
	m.stopCalls = append(m.stopCalls, sessionID)
	delete(m.sessions, sessionID)
	return nil
}

func (m *testCompatSessionManager) GetSession(sessionID string) (*playback.Session, error) {
	if session, ok := m.sessions[sessionID]; ok {
		return session, nil
	}
	return nil, playback.ErrSessionNotFound
}

func (m *testCompatSessionManager) SetTranscodeNodeURL(sessionID, url string) error {
	if session, ok := m.sessions[sessionID]; ok {
		session.TranscodeNodeURL = url
	}
	return nil
}

// SetTranscodeStreamDetails records the execution facts supplied by the compatibility handler.
func (m *testCompatSessionManager) SetTranscodeStreamDetails(sessionID, targetVideoCodec, targetAudioCodec string, transcodeAudio bool, hwAccel string, toneMapMode tonemap.Mode, targetResolution string, targetBitrateKbps int) error {
	session, ok := m.sessions[sessionID]
	if !ok {
		return playback.ErrSessionNotFound
	}
	session.TargetVideoCodec = targetVideoCodec
	session.TargetAudioCodec = targetAudioCodec
	session.TranscodeAudio = transcodeAudio
	session.TranscodeHWAccel = hwAccel
	session.ToneMapMode = toneMapMode
	session.TargetResolution = targetResolution
	session.TargetBitrateKbps = targetBitrateKbps
	return nil
}

type testCompatFileResolver struct {
	file *models.MediaFile
	err  error
}

func (r testCompatFileResolver) GetByID(context.Context, int) (*models.MediaFile, error) {
	return r.file, r.err
}

func writeCompatTestFFmpeg(t *testing.T) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "fake-ffmpeg.sh")
	script := "#!/bin/sh\n" +
		"case \"$2\" in\n" +
		"  -bsfs|-filters) exit 0;;\n" +
		"  -encoders) printf ' A....D aac AAC\\n'; exit 0;;\n" +
		"esac\n" +
		"case \" $* \" in\n" +
		"  *\" -f lavfi \"*) exit 0;;\n" +
		"esac\n" +
		"exec sleep 30\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}
	return path
}

func testCompatVersion() catalog.FileVersion {
	return catalog.FileVersion{
		FileID:    42,
		Duration:  3600,
		Container: "mkv",
		Bitrate:   8000,
		VideoTracks: []models.VideoTrack{
			{Codec: "h264", Width: 1920, Height: 1080},
		},
		AudioTracks: []models.AudioTrack{
			{Codec: "ac3", Default: true, Title: "Main"},
			{Codec: "aac", Title: "Commentary"},
		},
	}
}

func testCompatSource(codec *ResourceIDCodec, version catalog.FileVersion) PlaybackMediaSource {
	return PlaybackMediaSource{
		ID:                       codec.EncodeIntID(EncodedIDMediaSource, int64(version.FileID)),
		FileID:                   version.FileID,
		Version:                  version,
		SupportsDirectPlay:       true,
		SupportsDirectStream:     true,
		SupportsTranscoding:      true,
		DefaultAudioStreamIndex:  defaultAudioStreamIndex(version),
		SelectedAudioStreamIndex: intPtr(len(version.VideoTracks) + 1),
		ETag:                     mediaSourceETag(version),
	}
}

func TestPlaybackInfoRequest_DecodesLenientStreamIndexes(t *testing.T) {
	// Jellyfin reads an empty string as an unset nullable number, and Jellyfin
	// Web sends "SubtitleStreamIndex":"" when Play starts from a series page.
	describe := func(v compatIntValue) string {
		if index, ok := v.get(); ok {
			return strconv.Itoa(index)
		}
		return "unset"
	}
	for _, tc := range []struct {
		body, audio, subtitle string
	}{
		{body: `{"AudioStreamIndex":"1"}`, audio: "1", subtitle: "unset"},
		{body: `{"AudioStreamIndex":1,"SubtitleStreamIndex":"3"}`, audio: "1", subtitle: "3"},
		{body: `{"AudioStreamIndex":0,"SubtitleStreamIndex":null}`, audio: "0", subtitle: "unset"},
		{body: `{"AudioStreamIndex":" ","SubtitleStreamIndex":""}`, audio: "unset", subtitle: "unset"},
	} {
		var req playbackInfoRequest
		if err := json.Unmarshal([]byte(tc.body), &req); err != nil {
			t.Fatalf("%s: unmarshal playback request: %v", tc.body, err)
		}
		if got := describe(req.AudioStreamIndex); got != tc.audio {
			t.Errorf("%s: AudioStreamIndex = %s, want %s", tc.body, got, tc.audio)
		}
		if got := describe(req.SubtitleStreamIndex); got != tc.subtitle {
			t.Errorf("%s: SubtitleStreamIndex = %s, want %s", tc.body, got, tc.subtitle)
		}
	}
}

func TestHandlePlaybackReport_UpdatesSelectedAudioStreamAndUpstreamTrack(t *testing.T) {
	codec := NewResourceIDCodec()
	version := testCompatVersion()
	source := testCompatSource(codec, version)
	source.SelectedAudioStreamIndex = defaultAudioStreamIndex(version)

	playbackStore := NewPlaybackSessionStore(time.Hour, nil)
	playbackStore.Put(PlaybackSession{
		ID:                 "play-1",
		CompatToken:        "token-1",
		ItemID:             "movie-1",
		UpstreamSessionID:  "upstream-1",
		UpstreamPlayMethod: "remux",
		MediaSources:       []PlaybackMediaSource{source},
	})

	sessionMgr := &testCompatSessionManager{
		sessions: map[string]*playback.Session{
			"upstream-1": {
				ID:             "upstream-1",
				PlayMethod:     playback.PlayRemux,
				BasePlayMethod: playback.PlayRemux,
			},
		},
	}
	handler := &PlaybackHandler{
		playbackStore: playbackStore,
		sessionMgr:    sessionMgr,
		tm:            keyedTranscodeManager(),
	}

	req := httptest.NewRequest(http.MethodPost, "/Sessions/Playing/Progress", strings.NewReader(`{"PlaySessionId":"play-1","MediaSourceId":"`+source.ID+`","AudioStreamIndex":2,"PositionTicks":30000000}`))
	req = req.WithContext(context.WithValue(req.Context(), compatSessionKey, &Session{Token: "token-1"}))

	rr := httptest.NewRecorder()
	handler.HandleSessionPlayingProgress(rr, req)

	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}

	updated, ok := playbackStore.Get("play-1")
	if !ok {
		t.Fatal("expected playback session")
	}
	if updated.MediaSources[0].SelectedAudioStreamIndex == nil {
		t.Fatal("expected selected audio stream index to be stored")
	}
	if got := *updated.MediaSources[0].SelectedAudioStreamIndex; got != 2 {
		t.Fatalf("SelectedAudioStreamIndex = %d, want 2", got)
	}
	if len(sessionMgr.audioTrackCalls) != 1 {
		t.Fatalf("audio track update calls = %d, want 1", len(sessionMgr.audioTrackCalls))
	}
	if got := sessionMgr.audioTrackCalls[0].audioTrackIndex; got != 1 {
		t.Fatalf("upstream audio track index = %d, want 1", got)
	}
	if got := sessionMgr.audioTrackCalls[0].method; got != playback.PlayRemux {
		t.Fatalf("upstream play method = %q, want %q", got, playback.PlayRemux)
	}
}

func TestHandlePlaybackReportRollsBackRemoteAttestationFailureAndRetries(t *testing.T) {
	version := testCompatVersion()
	version.AudioTracks[0].Channels = 2
	version.AudioTracks[1].Channels = 6
	source := testCompatSource(NewResourceIDCodec(), version)
	source.SelectedAudioStreamIndex = intPtr(len(version.VideoTracks))
	var starts int
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/hw-capabilities":
			writeJSON(w, http.StatusOK, playback.HWAccelInfo{Transformations: []playback.TransformationV3{{
				Name: playback.TransformationAudioToAACV3, Executor: playback.ExecutorServerV3, RecipeVersion: playback.TransformationAudioToAACRecipeVersionV3,
			}}})
		case r.Method == http.MethodPost && r.URL.Path == "/transcode/start":
			starts++
			writeJSON(w, http.StatusAccepted, transcodenode.TranscodeStartResponse{Status: "started", RequireAudioTrack: true})
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer node.Close()

	store := NewPlaybackSessionStore(time.Hour, nil)
	store.Put(PlaybackSession{
		ID: "play-1", CompatToken: "token-1", UpstreamSessionID: "upstream-1", UpstreamPlayMethod: "transcode",
		MediaSources: []PlaybackMediaSource{source},
	})
	manager := &testCompatSessionManager{sessions: map[string]*playback.Session{
		"upstream-1": {
			ID: "upstream-1", UserID: 7, ProfileID: "profile-1", MediaFileID: version.FileID,
			PlayMethod: playback.PlayTranscode, BasePlayMethod: playback.PlayTranscode, TranscodeNodeURL: node.URL,
		},
	}}
	handler := &PlaybackHandler{
		JWTSecret:     "secret",
		NodeKeys:      nodeauthtest.SameKey("secret"),
		playbackStore: store,
		sessionMgr:    manager,
		fileResolver:  testCompatFileResolver{file: &models.MediaFile{ID: version.FileID, FilePath: "/media/movie.mkv"}},
		tm:            keyedTranscodeManager(),
	}

	for attempt := 1; attempt <= 2; attempt++ {
		req := httptest.NewRequest(http.MethodPost, "/Sessions/Playing/Progress", strings.NewReader(`{"PlaySessionId":"play-1","MediaSourceId":"`+source.ID+`","AudioStreamIndex":2}`))
		req = req.WithContext(context.WithValue(req.Context(), compatSessionKey, &Session{Token: "token-1"}))
		recorder := httptest.NewRecorder()
		handler.HandleSessionPlayingProgress(recorder, req)
		if recorder.Code != http.StatusNoContent {
			t.Fatalf("attempt %d status = %d body %s", attempt, recorder.Code, recorder.Body.String())
		}
		persisted, _ := store.Get("play-1")
		if got := *persisted.MediaSources[0].SelectedAudioStreamIndex; got != len(version.VideoTracks) {
			t.Fatalf("attempt %d persisted stream index = %d, want original stereo", attempt, got)
		}
		if got := manager.sessions["upstream-1"].AudioTrackIndex; got != 0 {
			t.Fatalf("attempt %d upstream track = %d, want rollback to 0", attempt, got)
		}
	}
	if starts != 2 {
		t.Fatalf("remote starts = %d, want identical report retried", starts)
	}
	if len(manager.audioTrackCalls) != 4 {
		t.Fatalf("upstream selection calls = %#v, want select+rollback twice", manager.audioTrackCalls)
	}
}

// The playlist lists an encoded stream's segment 62 at 124 seconds. A switch at
// 125.5 must start FFmpeg there, or segment 62 holds media from 125.5.
func TestRestartCompatAudioSelectionStartsAnEncodeOnItsSegmentBoundary(t *testing.T) {
	version := testCompatVersion()
	source := testCompatSource(NewResourceIDCodec(), version)
	source.SelectedAudioStreamIndex = intPtr(len(version.VideoTracks))
	inputPath := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(inputPath, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	store := NewPlaybackSessionStore(time.Hour, nil)
	store.Put(PlaybackSession{
		ID: "play-1", UpstreamSessionID: "upstream-1", UpstreamPlayMethod: "transcode",
		MediaSources: []PlaybackMediaSource{source},
	})
	handler := &PlaybackHandler{
		playbackStore: store,
		sessionMgr: &testCompatSessionManager{sessions: map[string]*playback.Session{
			"upstream-1": {ID: "upstream-1", UserID: 7, ProfileID: "profile-1", MediaFileID: version.FileID, PlayMethod: playback.PlayTranscode},
		}},
		fileResolver: testCompatFileResolver{file: &models.MediaFile{ID: version.FileID, FilePath: inputPath}},
		TranscodeDir: t.TempDir(),
		FFmpegPath:   writeCompatTestFFmpeg(t),
		HWAccel:      playback.HWAccelNone,
		tm:           keyedTranscodeManager(),
	}
	transcodeSession, err := handler.ensureTranscodeSession(t.Context(), "play-1", "upstream-1", source)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = transcodeSession.Close() })

	playSession, _ := store.Get("play-1")
	source.SelectedAudioStreamIndex = intPtr(len(version.VideoTracks) + 1)
	unlock := handler.tm.LockSessionLifecycle("upstream-1")
	restarted, err := handler.restartCompatTranscodeForAudioSelection(t.Context(), playSession, source, 125.5, transcodeSession)
	unlock()
	if err != nil || !restarted {
		t.Fatalf("audio restart = %t, %v; want restarted", restarted, err)
	}
	if opts := transcodeSession.Opts(); opts.AudioTrackIndex != 1 || opts.SeekSeconds != 124 || opts.StartSegmentNumber != 62 {
		t.Fatalf("restart = track %d, seek %v, segment %d; want track 1, seek 124, segment 62",
			opts.AudioTrackIndex, opts.SeekSeconds, opts.StartSegmentNumber)
	}
}

// An audio switch on a keyframe-planned copy session on a node must keep the
// planned playlist the player holds (#4044). The node starts the replacement
// in a new output directory and plans only a run from the beginning, so the
// restart sends the recipe's from-start start, as RecipeOpts does locally: the
// node plans the same segments, and the player's next segment request restarts
// FFmpeg at the planned segment for its position. A session the node kept on
// FFmpeg's playlist, though it asked for the keyframe playlist, or that
// resumed mid-stream, still restarts at the position: a from-start restart
// would hold the throttled run far behind the player. A planned session's
// replacement that the node can't plan is stopped and the switch fails, since
// its segments don't match the playlist the player holds.
func TestRestartCompatAudioSelectionKeepsANodeSessionsKeyframePlan(t *testing.T) {
	const position = 125.0
	timeline := 0.083
	for _, tc := range []struct {
		name             string
		planned          bool // the recipe's record of the running session
		nodePlanned      bool // the replacement's
		recipeSeek       float64
		recipeSegment    int
		wantSeek         float64
		wantStartSegment int
		wantPlanLost     bool
	}{
		{name: "planned from the start", planned: true, nodePlanned: true, wantSeek: 0, wantStartSegment: 0},
		{name: "replacement lost the plan", planned: true, wantSeek: 0, wantStartSegment: 0, wantPlanLost: true},
		{name: "kept FFmpeg's playlist", wantSeek: position, wantStartSegment: int(position) / compatSegmentDuration},
		{name: "resumed mid-stream", recipeSeek: 90, recipeSegment: 90 / compatSegmentDuration,
			wantSeek: position, wantStartSegment: int(position) / compatSegmentDuration},
	} {
		t.Run(tc.name, func(t *testing.T) {
			version := testCompatVersion()
			source := testCompatSource(NewResourceIDCodec(), version)
			source.HLSRemux, source.KeyframePlaylist = true, true
			source.SelectedAudioStreamIndex = intPtr(len(version.VideoTracks) + 1)

			var started []transcodenode.TranscodeStartRequest
			stopped := make(chan string, 1)
			node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					stopped <- r.URL.Path
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if r.Method != http.MethodPost || r.URL.Path != "/transcode/start" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				var req transcodenode.TranscodeStartRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Errorf("decode start request: %v", err)
				}
				started = append(started, req)
				writeJSON(w, http.StatusAccepted, transcodenode.TranscodeStartResponse{
					SessionID: req.SessionID, Status: "started",
					RequireAudioTrack:     req.RequireAudioTrack,
					CopyFMP4RecipeVersion: req.CopyFMP4RecipeVersion,
					ThrottleSeconds:       req.ThrottleSeconds,
					KeyframePlaylist:      req.KeyframePlaylist,
					KeyframePlanned:       tc.nodePlanned,
					KeyframePlanTimeline:  &timeline,
					CopyAudioCodec:        req.CopyAudioCodec,
				})
			}))
			defer node.Close()

			recipe := playback.NewRecipeCard(7, "profile-1", version.FileID, node.URL, playback.TranscodeOpts{
				SessionID: "upstream-1", InputPath: "/media/movie.mkv",
				TargetCodecVideo: compatCopyCodec, TargetCodecAudio: compatCopyCodec, CopyAudioCodec: "ac3",
				KeyframePlaylist: true, KeyframePlanned: tc.planned,
				SeekSeconds: tc.recipeSeek, StartSegmentNumber: tc.recipeSegment,
				SegmentDuration: compatSegmentDuration, AudioTrackIndex: 0, RequireAudioTrack: true,
			})
			store := NewPlaybackSessionStore(time.Hour, nil)
			store.Put(PlaybackSession{
				ID: "play-1", UpstreamSessionID: "upstream-1", UpstreamPlayMethod: "transcode", TranscodeStarted: true,
				MediaSources: []PlaybackMediaSource{source}, Recipe: &recipe,
			})
			handler := &PlaybackHandler{
				JWTSecret: "secret", NodeKeys: nodeauthtest.SameKey("secret"), playbackStore: store,
				sessionMgr: &testCompatSessionManager{sessions: map[string]*playback.Session{
					"upstream-1": {ID: "upstream-1", UserID: 7, ProfileID: "profile-1", MediaFileID: version.FileID, PlayMethod: playback.PlayTranscode, TranscodeNodeURL: node.URL},
				}},
				fileResolver: testCompatFileResolver{file: &models.MediaFile{ID: version.FileID, FilePath: "/media/movie.mkv"}},
				tm:           keyedTranscodeManager(),
			}
			playSession, _ := store.Get("play-1")
			restarted, err := handler.restartCompatTranscodeForAudioSelection(t.Context(), playSession, source, position, nil)
			if len(started) != 1 {
				t.Fatalf("node received %d starts, want 1", len(started))
			}
			req := started[0]
			if !req.KeyframePlaylist || req.AudioTrackIndex != 1 {
				t.Fatalf("node start = keyframe playlist %t, audio track %d; want the keyframe playlist on track 1", req.KeyframePlaylist, req.AudioTrackIndex)
			}
			if req.SeekSeconds != tc.wantSeek || req.StartSegmentNumber != tc.wantStartSegment {
				t.Fatalf("node start = seek %v, segment %d; want seek %v, segment %d",
					req.SeekSeconds, req.StartSegmentNumber, tc.wantSeek, tc.wantStartSegment)
			}
			persisted, ok := store.Get("play-1")
			if tc.wantPlanLost {
				checkKeyframePlanLossRefused(t, restarted, err, stopped, persisted.Recipe)
				return
			}
			if err != nil || !restarted {
				t.Fatalf("audio restart = %t, %v; want restarted", restarted, err)
			}
			if !ok || persisted.Recipe == nil || persisted.Recipe.AudioTrackIndex != 1 ||
				persisted.Recipe.SeekSeconds != tc.wantSeek || persisted.Recipe.StartSegmentNumber != tc.wantStartSegment ||
				persisted.Recipe.KeyframePlanned != tc.nodePlanned ||
				tc.nodePlanned && (persisted.Recipe.KeyframePlanTimeline == nil || *persisted.Recipe.KeyframePlanTimeline != timeline) ||
				!tc.nodePlanned && persisted.Recipe.KeyframePlanTimeline != nil {
				t.Fatalf("persisted recipe = %+v, want track 1 from seek %v, segment %d, planned %t",
					persisted.Recipe, tc.wantSeek, tc.wantStartSegment, tc.nodePlanned)
			}
		})
	}
}

// checkKeyframePlanLossRefused checks that an audio switch refused a node
// replacement that lost the keyframe plan: the switch failed, the node's job
// was stopped, and the recipe still records the planned session on track 0.
func checkKeyframePlanLossRefused(t *testing.T, restarted bool, err error, stopped <-chan string, recipe *playback.RecipeCard) {
	t.Helper()
	if restarted || !errors.Is(err, errRemoteKeyframePlanLost) || !errors.Is(err, errRemoteTranscodeStartFailed) {
		t.Fatalf("audio restart = %t, %v; want the lost plan refused", restarted, err)
	}
	select {
	case path := <-stopped:
		if path != "/transcode/upstream-1" {
			t.Fatalf("stopped %q, want /transcode/upstream-1", path)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the unplanned replacement was not stopped")
	}
	if recipe == nil || recipe.AudioTrackIndex != 0 || !recipe.KeyframePlanned {
		t.Fatalf("persisted recipe = %+v, want the planned recipe on track 0 kept", recipe)
	}
}

func TestEnsureTranscodeSessionReplacesRecipeForDifferentSelectedSourceFacts(t *testing.T) {
	version := testCompatVersion()
	version.AudioTracks[0].Channels = 2
	version.AudioTracks[1].Channels = 6
	source := testCompatSource(NewResourceIDCodec(), version)
	inputPath := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(inputPath, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	stale := playback.NewRecipeCard(7, "profile-1", version.FileID, "", playback.TranscodeOpts{
		SessionID:           "upstream-1",
		InputPath:           inputPath,
		TargetCodecVideo:    "h264",
		TargetCodecAudio:    "aac",
		AudioTrackIndex:     0,
		SourceAudioChannels: 0,
		SegmentDuration:     2,
	})
	store := NewPlaybackSessionStore(time.Hour, nil)
	store.Put(PlaybackSession{
		ID: "play-1", UpstreamSessionID: "upstream-1", MediaSources: []PlaybackMediaSource{source}, Recipe: &stale,
	})
	manager := &testCompatSessionManager{sessions: map[string]*playback.Session{
		"upstream-1": {ID: "upstream-1", UserID: 7, ProfileID: "profile-1", MediaFileID: version.FileID, PlayMethod: playback.PlayTranscode},
	}}
	ffmpegPath, _, _ := writeCompatAudioRecipeFFmpeg(t, true, "")
	tm := playback.NewTranscodeManager()
	tm.Config = func() playback.TranscodeRuntimeConfig {
		return playback.TranscodeRuntimeConfig{TranscodeDir: t.TempDir(), FFmpegPath: ffmpegPath, HWAccel: playback.HWAccelNone}
	}
	handler := &PlaybackHandler{
		playbackStore: store,
		sessionMgr:    manager,
		fileResolver:  testCompatFileResolver{file: &models.MediaFile{ID: version.FileID, FilePath: inputPath}},
		TranscodeDir:  t.TempDir(),
		FFmpegPath:    ffmpegPath,
		HWAccel:       playback.HWAccelNone,
		tm:            tm,
	}

	transcodeSession, err := handler.ensureTranscodeSession(t.Context(), "play-1", "upstream-1", source)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = transcodeSession.Close() })
	if opts := transcodeSession.Opts(); opts.AudioTrackIndex != 1 || opts.SourceAudioChannels != 6 || !opts.RequireAudioTrack {
		t.Fatalf("fresh opts = track %d channels %d, want track 1 channels 6", opts.AudioTrackIndex, opts.SourceAudioChannels)
	}
	persisted, ok := store.Get("play-1")
	if !ok || !compatRecipeMatchesSource(persisted.Recipe, source) {
		t.Fatalf("persisted recipe = %#v, want current selected source facts", persisted)
	}
}

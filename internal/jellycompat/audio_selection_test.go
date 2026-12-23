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
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/nodesource/nodesourcetest"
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

// TestRecordTranscodeStreamDetailsTargets checks that the session reports the
// resolution and bitrate the encoder runs with, and none when video is copied,
// replacing whatever an earlier recipe left on the session.
func TestRecordTranscodeStreamDetailsTargets(t *testing.T) {
	tests := []struct {
		name           string
		videoCodec     string
		audioCodec     string
		wantResolution string
		wantBitrate    int
	}{
		{name: "video encode", videoCodec: "h264", audioCodec: "aac", wantResolution: "720p", wantBitrate: 3608},
		{name: "video and audio copy", videoCodec: "copy", audioCodec: "copy"},
		{name: "video copy with audio encode", videoCodec: "copy", audioCodec: "aac"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mgr := playback.NewSessionManager(0, 0)
			mgr.RegisterReconstructed(&playback.Session{
				ID: "upstream-1", TargetResolution: "1080p", TargetBitrateKbps: 8000,
			})
			h := &PlaybackHandler{sessionMgr: mgr}
			opts := playback.TranscodeOpts{
				TargetCodecVideo: tt.videoCodec, TargetCodecAudio: tt.audioCodec,
				TargetResolution: "720p", TargetBitrateKbps: 3608,
			}
			h.recordTranscodeStreamDetails(t.Context(), "upstream-1", opts)

			session, err := mgr.GetSession("upstream-1")
			if err != nil {
				t.Fatal(err)
			}
			if session.TargetResolution != tt.wantResolution || session.TargetBitrateKbps != tt.wantBitrate {
				t.Fatalf("targets = %q/%d, want %q/%d", session.TargetResolution, session.TargetBitrateKbps, tt.wantResolution, tt.wantBitrate)
			}
			if session.TargetVideoCodec != tt.videoCodec || session.TargetAudioCodec != tt.audioCodec || session.TranscodeAudio != (tt.audioCodec == "aac") {
				t.Fatalf("codec decisions lost: %+v", session)
			}
		})
	}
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

func TestHandlePlaybackReportRetriesRejectedLocalSurroundSelectionWithoutMutation(t *testing.T) {
	version := testCompatVersion()
	version.AudioTracks[0].Channels = 2
	version.AudioTracks[1].Channels = 6
	source := testCompatSource(NewResourceIDCodec(), version)
	source.SelectedAudioStreamIndex = intPtr(len(version.VideoTracks))
	inputPath := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(inputPath, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	store := NewPlaybackSessionStore(time.Hour, nil)
	store.Put(PlaybackSession{
		ID: "play-1", CompatToken: "token-1", UpstreamSessionID: "upstream-1", UpstreamPlayMethod: "transcode",
		MediaSources: []PlaybackMediaSource{source},
	})
	manager := &testCompatSessionManager{sessions: map[string]*playback.Session{
		"upstream-1": {ID: "upstream-1", UserID: 7, ProfileID: "profile-1", MediaFileID: version.FileID, PlayMethod: playback.PlayTranscode, BasePlayMethod: playback.PlayTranscode},
	}}
	handler := &PlaybackHandler{
		playbackStore: store,
		sessionMgr:    manager,
		fileResolver:  testCompatFileResolver{file: &models.MediaFile{ID: version.FileID, FilePath: inputPath}},
		TranscodeDir:  t.TempDir(),
		FFmpegPath:    writeCompatTestFFmpeg(t),
		HWAccel:       playback.HWAccelNone,
		tm:            keyedTranscodeManager(),
	}
	transcodeSession, err := handler.ensureTranscodeSession(t.Context(), "play-1", "upstream-1", source)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = transcodeSession.Close() })
	var probes int
	handler.compatAudioRegistryProbe = func(context.Context, string, tonemap.Capabilities) (*playback.TransformationRegistryV3, error) {
		probes++
		return playback.NewTransformationRegistryV3(nil), context.DeadlineExceeded
	}

	for attempt := 1; attempt <= 2; attempt++ {
		req := httptest.NewRequest(http.MethodPost, "/Sessions/Playing/Progress", strings.NewReader(`{"PlaySessionId":"play-1","MediaSourceId":"`+source.ID+`","AudioStreamIndex":2}`))
		req = req.WithContext(context.WithValue(req.Context(), compatSessionKey, &Session{Token: "token-1"}))
		recorder := httptest.NewRecorder()
		handler.HandleSessionPlayingProgress(recorder, req)
		if recorder.Code != http.StatusNoContent {
			t.Fatalf("attempt %d status = %d body %s", attempt, recorder.Code, recorder.Body.String())
		}
	}
	if probes != 2 {
		t.Fatalf("capability probes = %d, want identical report retried", probes)
	}
	persisted, _ := store.Get("play-1")
	if got := *persisted.MediaSources[0].SelectedAudioStreamIndex; got != len(version.VideoTracks) {
		t.Fatalf("persisted stream index = %d, want original stereo", got)
	}
	if len(manager.audioTrackCalls) != 0 || manager.sessions["upstream-1"].AudioTrackIndex != 0 {
		t.Fatalf("upstream selection mutated: calls %#v session %#v", manager.audioTrackCalls, manager.sessions["upstream-1"])
	}
	if opts := transcodeSession.Opts(); opts.AudioTrackIndex != 0 || opts.SourceAudioChannels != 0 {
		t.Fatalf("live opts = track %d channels %d, want original stereo", opts.AudioTrackIndex, opts.SourceAudioChannels)
	}
}

func TestApplyCompatAudioSelectionRejectsUnsupportedRemoteHLSRemuxAudioCopy(t *testing.T) {
	version := testCompatVersion()
	version.VideoTracks[0].Codec = "hevc"
	version.AudioTracks[0].Codec = "eac3"
	version.AudioTracks[1].Codec = "truehd"
	defaultStreamIndex := len(version.VideoTracks)
	unsupportedStreamIndex := defaultStreamIndex + 1
	source := testCompatSource(NewResourceIDCodec(), version)
	source.HLSRemux = true
	source.HLSRemuxAudioStreamIndexes = []int{defaultStreamIndex}
	source.TranscodeAudio = false
	source.SelectedAudioStreamIndex = intPtr(defaultStreamIndex)
	store := NewPlaybackSessionStore(time.Hour, nil)
	store.Put(PlaybackSession{
		ID: "play-1", CompatToken: "token-1", UpstreamSessionID: "upstream-1", UpstreamPlayMethod: "transcode",
		MediaSources: []PlaybackMediaSource{source},
	})
	manager := &testCompatSessionManager{sessions: map[string]*playback.Session{
		"upstream-1": {
			ID: "upstream-1", UserID: 7, ProfileID: "profile-1", MediaFileID: version.FileID,
			PlayMethod: playback.PlayTranscode, BasePlayMethod: playback.PlayTranscode, TranscodeNodeURL: "http://remote-node.invalid",
		},
	}}
	handler := &PlaybackHandler{
		playbackStore: store,
		sessionMgr:    manager,
		fileResolver:  testCompatFileResolver{file: &models.MediaFile{ID: version.FileID, FilePath: "/media/movie.mkv"}},
		tm:            keyedTranscodeManager(),
	}

	playSession, _ := store.Get("play-1")
	_, _, restarted, err := handler.applyCompatAudioSelection(t.Context(), playSession, source.ID, unsupportedStreamIndex, 12)
	if !errors.Is(err, errCompatHLSRemuxAudioUnsupported) || restarted {
		t.Fatalf("selection = restarted %t error %v, want unsupported remux audio", restarted, err)
	}
	persisted, _ := store.Get("play-1")
	if got := *persisted.MediaSources[0].SelectedAudioStreamIndex; got != defaultStreamIndex {
		t.Fatalf("persisted stream index = %d, want %d", got, defaultStreamIndex)
	}
	if len(manager.audioTrackCalls) != 0 {
		t.Fatalf("upstream selection calls = %#v, want none", manager.audioTrackCalls)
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

func TestApplyCompatAudioSelectionRollsBackStoreMutationReportedAsFailure(t *testing.T) {
	version := testCompatVersion()
	source := testCompatSource(NewResourceIDCodec(), version)
	source.SelectedAudioStreamIndex = intPtr(len(version.VideoTracks))
	base := NewPlaybackSessionStore(time.Hour, nil)
	base.Put(PlaybackSession{
		ID: "play-1", UpstreamSessionID: "upstream-1", UpstreamPlayMethod: "remux",
		MediaSources: []PlaybackMediaSource{source},
	})
	store := &failAfterMutationPlaybackStore{CompatPlaybackStore: base, failNext: true}
	manager := &testCompatSessionManager{sessions: map[string]*playback.Session{
		"upstream-1": {ID: "upstream-1", PlayMethod: playback.PlayRemux, BasePlayMethod: playback.PlayRemux},
	}}
	handler := &PlaybackHandler{playbackStore: store, sessionMgr: manager, tm: playback.NewTranscodeManager()}
	playSession, _ := store.Get("play-1")

	restored, _, restarted, err := handler.applyCompatAudioSelection(t.Context(), playSession, source.ID, len(version.VideoTracks)+1, 0)
	if err == nil || restarted {
		t.Fatalf("selection result = restarted %t error %v, want durable failure", restarted, err)
	}
	if restored == nil || restored.MediaSources[0].SelectedAudioStreamIndex == nil ||
		*restored.MediaSources[0].SelectedAudioStreamIndex != len(version.VideoTracks) {
		t.Fatalf("restored session = %#v, want original stereo selection", restored)
	}
	persisted, _ := base.Get("play-1")
	if got := *persisted.MediaSources[0].SelectedAudioStreamIndex; got != len(version.VideoTracks) {
		t.Fatalf("cache selection = %d, want original after reported durable failure", got)
	}
	if got := manager.sessions["upstream-1"].AudioTrackIndex; got != 0 {
		t.Fatalf("upstream track = %d, want original", got)
	}
}

func TestRollbackCompatAudioSelectionDoesNotClobberNewerWinner(t *testing.T) {
	version := testCompatVersion()
	version.AudioTracks = append(version.AudioTracks, models.AudioTrack{Codec: "aac", Title: "New winner"})
	source := testCompatSource(NewResourceIDCodec(), version)
	original := source
	original.SelectedAudioStreamIndex = intPtr(len(version.VideoTracks))
	attempted := source
	attempted.SelectedAudioStreamIndex = intPtr(len(version.VideoTracks) + 1)
	newer := source
	newer.SelectedAudioStreamIndex = intPtr(len(version.VideoTracks) + 2)
	store := NewPlaybackSessionStore(time.Hour, nil)
	store.Put(PlaybackSession{
		ID: "play-1", UpstreamSessionID: "upstream-1", UpstreamPlayMethod: "remux",
		MediaSources: []PlaybackMediaSource{newer},
	})
	manager := &testCompatSessionManager{sessions: map[string]*playback.Session{
		"upstream-1": {ID: "upstream-1", AudioTrackIndex: 2, PlayMethod: playback.PlayRemux, BasePlayMethod: playback.PlayRemux},
	}}
	handler := &PlaybackHandler{playbackStore: store, sessionMgr: manager}

	restored, err := handler.rollbackCompatAudioSelection("play-1", source.ID, original, attempted)
	if err != nil {
		t.Fatal(err)
	}
	if got := *restored.MediaSources[0].SelectedAudioStreamIndex; got != len(version.VideoTracks)+2 {
		t.Fatalf("selection = %d, want newer winner", got)
	}
	if len(manager.audioTrackCalls) != 0 || manager.sessions["upstream-1"].AudioTrackIndex != 2 {
		t.Fatalf("rollback touched newer upstream winner: calls %#v session %#v", manager.audioTrackCalls, manager.sessions["upstream-1"])
	}
}

func TestRestartCompatAudioSelectionTreatsPublishedRemoteAsSuccess(t *testing.T) {
	version := testCompatVersion()
	source := testCompatSource(NewResourceIDCodec(), version)
	const nodeURL = "http://transcode-node"
	recipe := playback.NewRecipeCard(7, "profile-1", version.FileID, nodeURL, playback.TranscodeOpts{
		SessionID: "upstream-1", InputPath: "/media/movie.mkv", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
		AudioTrackIndex: 1, RequireAudioTrack: true, SegmentDuration: 2,
	})
	store := NewPlaybackSessionStore(time.Hour, nil)
	store.Put(PlaybackSession{
		ID: "play-1", UpstreamSessionID: "upstream-1", UpstreamPlayMethod: "transcode", TranscodeStarted: true,
		MediaSources: []PlaybackMediaSource{source}, Recipe: &recipe,
	})
	manager := &testCompatSessionManager{sessions: map[string]*playback.Session{
		"upstream-1": {ID: "upstream-1", UserID: 7, ProfileID: "profile-1", MediaFileID: version.FileID, PlayMethod: playback.PlayTranscode, TranscodeNodeURL: nodeURL},
	}}
	handler := &PlaybackHandler{
		playbackStore: store,
		sessionMgr:    manager,
		fileResolver:  testCompatFileResolver{file: &models.MediaFile{ID: version.FileID, FilePath: "/media/movie.mkv"}},
		tm:            keyedTranscodeManager(),
	}
	playSession, _ := store.Get("play-1")
	restarted, err := handler.restartCompatTranscodeForAudioSelection(t.Context(), playSession, source, 0)
	if err != nil || !restarted {
		t.Fatalf("published remote adoption = restarted %t error %v, want success", restarted, err)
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
	restarted, err := handler.restartCompatTranscodeForAudioSelection(t.Context(), playSession, source, 125.5)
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
			restarted, err := handler.restartCompatTranscodeForAudioSelection(t.Context(), playSession, source, position)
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

func TestPersistTranscodeRecipeCompensatesCacheMutationOnDurableFailure(t *testing.T) {
	oldRecipe := playback.NewRecipeCard(7, "profile-1", 42, "", playback.TranscodeOpts{
		SessionID: "upstream-1", InputPath: "/media/movie.mkv", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
		AudioTrackIndex: 0, SegmentDuration: 2,
	})
	base := NewPlaybackSessionStore(time.Hour, nil)
	base.Put(PlaybackSession{ID: "play-1", UpstreamSessionID: "upstream-1", TranscodeStarted: false, Recipe: &oldRecipe})
	store := &failAfterMutationPlaybackStore{CompatPlaybackStore: base, failNext: true}
	manager := &testCompatSessionManager{sessions: map[string]*playback.Session{
		"upstream-1": {ID: "upstream-1", UserID: 7, ProfileID: "profile-1", MediaFileID: 42, PlayMethod: playback.PlayTranscode},
	}}
	handler := &PlaybackHandler{playbackStore: store, sessionMgr: manager, tm: playback.NewTranscodeManager()}
	err := handler.persistTranscodeRecipe(t.Context(), "play-1", "upstream-1", playback.TranscodeOpts{
		SessionID: "upstream-1", InputPath: "/media/movie.mkv", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
		AudioTrackIndex: 1, SourceAudioChannels: 6, TargetAudioChannels: 2, SegmentDuration: 2,
	})
	if err == nil {
		t.Fatal("persistTranscodeRecipe succeeded despite durable failure")
	}
	persisted, _ := base.Get("play-1")
	if persisted.TranscodeStarted || persisted.Recipe == nil || persisted.Recipe.AudioTrackIndex != 0 || persisted.Recipe.SourceAudioChannels != 0 {
		t.Fatalf("compat cache was not compensated: started %t recipe %#v", persisted.TranscodeStarted, persisted.Recipe)
	}
}

func TestEnsureTranscodeSession_RejectsLocalSurroundDownmixWithoutAudioToAACV2(t *testing.T) {
	version := testCompatVersion()
	version.AudioTracks[1].Channels = 6
	source := testCompatSource(NewResourceIDCodec(), version)
	filePath := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(filePath, []byte("video"), 0o644); err != nil {
		t.Fatalf("write media file: %v", err)
	}
	ffmpegPath, probeMarker, executionMarker := writeCompatAudioRecipeFFmpeg(t, false, "")
	playbackStore := NewPlaybackSessionStore(time.Hour, nil)
	playbackStore.Put(PlaybackSession{ID: "play-1", MediaSources: []PlaybackMediaSource{source}})
	handler := &PlaybackHandler{
		playbackStore: playbackStore,
		fileResolver:  testCompatFileResolver{file: &models.MediaFile{ID: version.FileID, FilePath: filePath}},
		TranscodeDir:  t.TempDir(),
		FFmpegPath:    ffmpegPath,
		tm:            keyedTranscodeManager(),
	}

	transcodeSession, err := handler.ensureTranscodeSession(context.Background(), "play-1", "upstream-1", source)
	if transcodeSession != nil || !errors.Is(err, errAudioDownmixCapabilityUnavailable) {
		t.Fatalf("ensureTranscodeSession = (%v, %v), want nil capability unavailable", transcodeSession, err)
	}
	if _, err := os.Stat(probeMarker); err != nil {
		t.Fatalf("exact v2 filter smoke test was not run: %v", err)
	}
	if _, err := os.Stat(executionMarker); !os.IsNotExist(err) {
		t.Fatalf("incompatible FFmpeg execution marker error = %v, want not started", err)
	}
}

func TestEnsureTranscodeSessionRejectsLiveRuntimeForDifferentAudioFacts(t *testing.T) {
	version := testCompatVersion()
	version.AudioTracks[0].Channels = 2
	version.AudioTracks[1].Channels = 6
	stereo := testCompatSource(NewResourceIDCodec(), version)
	stereo.SelectedAudioStreamIndex = intPtr(len(version.VideoTracks))
	surround := stereo
	surround.SelectedAudioStreamIndex = intPtr(len(version.VideoTracks) + 1)
	inputPath := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(inputPath, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	store := NewPlaybackSessionStore(time.Hour, nil)
	store.Put(PlaybackSession{ID: "play-1", UpstreamSessionID: "upstream-1", MediaSources: []PlaybackMediaSource{stereo}})
	manager := &testCompatSessionManager{sessions: map[string]*playback.Session{
		"upstream-1": {ID: "upstream-1", UserID: 7, ProfileID: "profile-1", MediaFileID: version.FileID, PlayMethod: playback.PlayTranscode},
	}}
	handler := &PlaybackHandler{
		playbackStore: store,
		sessionMgr:    manager,
		fileResolver:  testCompatFileResolver{file: &models.MediaFile{ID: version.FileID, FilePath: inputPath}},
		TranscodeDir:  t.TempDir(),
		FFmpegPath:    writeCompatTestFFmpeg(t),
		HWAccel:       playback.HWAccelNone,
		tm:            keyedTranscodeManager(),
	}
	live, err := handler.ensureTranscodeSession(t.Context(), "play-1", "upstream-1", stereo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = live.Close() })

	got, err := handler.ensureTranscodeSession(t.Context(), "play-1", "upstream-1", surround)
	if got != nil || !errors.Is(err, errCompatRecipeSourceMismatch) {
		t.Fatalf("mismatched live runtime = (%v, %v), want fail-closed source mismatch", got, err)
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

func TestStartRemoteTranscode_IncludesSelectedAudioTrack(t *testing.T) {
	version := testCompatVersion()
	version.AudioTracks[1].Channels = 6
	codec := NewResourceIDCodec()
	source := testCompatSource(codec, version)
	filePath := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(filePath, []byte("video"), 0o644); err != nil {
		t.Fatalf("write media file: %v", err)
	}

	var remoteReq transcodenode.TranscodeStartRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(playback.HWAccelInfo{Transformations: []playback.TransformationV3{{
				Name: playback.TransformationAudioToAACV3, Executor: playback.ExecutorServerV3, RecipeVersion: playback.TransformationAudioToAACRecipeVersionV3,
			}}})
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&remoteReq); err != nil {
			t.Fatalf("decode remote request: %v", err)
		}
		writeJSON(w, http.StatusAccepted, transcodenode.TranscodeStartResponse{AudioRecipeVersion: remoteReq.AudioRecipeVersion, RequireAudioTrack: remoteReq.RequireAudioTrack})
	}))
	defer server.Close()

	// The node's own key names it: the start is granted to that node.
	nodeKey, err := nodepool.GenerateNodeKey(31)
	if err != nil {
		t.Fatal(err)
	}
	playbackStore := NewPlaybackSessionStore(time.Hour, nil)
	playbackStore.Put(PlaybackSession{ID: "play-1", UpstreamSessionID: "upstream-1"})
	handler := &PlaybackHandler{
		JWTSecret:     "secret",
		NodeKeys:      nodeauthtest.SameKey(nodeKey),
		SourceGrants:  nodesourcetest.Granter{},
		playbackStore: playbackStore,
		sessionMgr: &testCompatSessionManager{sessions: map[string]*playback.Session{
			"upstream-1": {ID: "upstream-1", UserID: 7, ProfileID: "profile-1", MediaFileID: version.FileID, PlayMethod: playback.PlayTranscode},
		}},
		tm: keyedTranscodeManager(),
	}
	if err := handler.startRemoteTranscode(
		context.Background(),
		"play-1",
		"upstream-1",
		source,
		&models.MediaFile{ID: version.FileID, FilePath: filePath},
		12,
		server.URL,
	); err != nil {
		t.Fatalf("startRemoteTranscode: %v", err)
	}

	if want := nodesourcetest.Grant(31, version.FileID, filePath); remoteReq.SourceGrant != want {
		t.Fatalf("remote SourceGrant = %q, want %q", remoteReq.SourceGrant, want)
	}
	if !remoteReq.RequireAudioTrack {
		t.Fatal("remote request omitted negotiated audio requirement")
	}
	if got := remoteReq.AudioTrackIndex; got != 1 {
		t.Fatalf("remote AudioTrackIndex = %d, want 1", got)
	}
	if got := remoteReq.SourceAudioChannels; got != 6 {
		t.Fatalf("remote SourceAudioChannels = %d, want 6", got)
	}
	if got := remoteReq.TargetAudioChannels; got != 2 {
		t.Fatalf("remote TargetAudioChannels = %d, want 2", got)
	}
	if !remoteReq.RequireReady {
		t.Fatal("remote surround downmix did not require recipe readiness")
	}
	if got := remoteReq.AudioRecipeVersion; got != playback.TransformationAudioToAACRecipeVersionV3 {
		t.Fatalf("remote AudioRecipeVersion = %q, want %q", got, playback.TransformationAudioToAACRecipeVersionV3)
	}
	persisted, ok := playbackStore.Get("play-1")
	if !ok || persisted.Recipe == nil || persisted.Recipe.SourceAudioChannels != 6 || !persisted.Recipe.RequireAudioTrack {
		t.Fatalf("persisted remote recipe = %#v, want six source channels", persisted)
	}
}

func TestStartRemoteTranscodeRejectsOldNodeWithoutRecipeAttestation(t *testing.T) {
	surround := testCompatVersion()
	surround.AudioTracks[1].Channels = 6
	tsCopy := testCompatSource(NewResourceIDCodec(), testCompatVersion())
	tsCopy.HLSRemux, tsCopy.HLSRemuxMPEGTS = true, true
	for _, tc := range []struct {
		name    string
		source  PlaybackMediaSource
		respond func(transcodenode.TranscodeStartRequest) transcodenode.TranscodeStartResponse
		want    error
	}{{
		// A pre-v2 replacement after a stale capability probe accepts the
		// unknown request fields but cannot return the audio recipe receipt.
		name:   "audio downmix",
		source: testCompatSource(NewResourceIDCodec(), surround),
		respond: func(transcodenode.TranscodeStartRequest) transcodenode.TranscodeStartResponse {
			return transcodenode.TranscodeStartResponse{Status: "started", RequireAudioTrack: true}
		},
		want: transcodenode.ErrAudioRecipeAttestationMismatch,
	}, {
		// A node built before MPEG-TS copies attests everything else and
		// packages the copy as fMP4.
		name:   "mpeg-ts copy",
		source: tsCopy,
		respond: func(req transcodenode.TranscodeStartRequest) transcodenode.TranscodeStartResponse {
			return transcodenode.TranscodeStartResponse{
				SessionID: req.SessionID, Status: "started",
				RequireAudioTrack:     req.RequireAudioTrack,
				CopyFMP4RecipeVersion: req.CopyFMP4RecipeVersion,
				ThrottleSeconds:       req.ThrottleSeconds,
				KeyframePlaylist:      req.KeyframePlaylist,
			}
		},
		want: transcodenode.ErrCopyVideoMPEGTSAttestationMismatch,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			deleted := make(chan string, 1)
			node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/hw-capabilities":
					writeJSON(w, http.StatusOK, playback.HWAccelInfo{Transformations: []playback.TransformationV3{{
						Name: playback.TransformationAudioToAACV3, Executor: playback.ExecutorServerV3, RecipeVersion: playback.TransformationAudioToAACRecipeVersionV3,
					}}})
				case r.Method == http.MethodPost && r.URL.Path == "/transcode/start":
					var req transcodenode.TranscodeStartRequest
					_ = json.NewDecoder(r.Body).Decode(&req)
					writeJSON(w, http.StatusAccepted, tc.respond(req))
				case r.Method == http.MethodDelete:
					deleted <- r.URL.Path
					w.WriteHeader(http.StatusNoContent)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer node.Close()

			playbackStore := NewPlaybackSessionStore(time.Hour, nil)
			playbackStore.Put(PlaybackSession{ID: "play-1", UpstreamSessionID: "upstream-1"})
			handler := &PlaybackHandler{
				JWTSecret: "secret", NodeKeys: nodeauthtest.SameKey("secret"), playbackStore: playbackStore,
				sessionMgr: &testCompatSessionManager{sessions: map[string]*playback.Session{
					"upstream-1": {ID: "upstream-1", UserID: 7, ProfileID: "profile-1", MediaFileID: tc.source.FileID, PlayMethod: playback.PlayTranscode, TranscodeNodeURL: node.URL},
				}},
				tm: keyedTranscodeManager(),
			}
			err := handler.startRemoteTranscode(context.Background(), "play-1", "upstream-1", tc.source, &models.MediaFile{ID: tc.source.FileID, FilePath: "/media/movie.mkv"}, 0, node.URL)
			if !errors.Is(err, tc.want) || !errors.Is(err, errRemoteTranscodeStartFailed) {
				t.Fatalf("startRemoteTranscode error = %v, want retryable %v", err, tc.want)
			}
			select {
			case path := <-deleted:
				if path != "/transcode/upstream-1" {
					t.Fatalf("cleanup path = %q, want /transcode/upstream-1", path)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("unattested remote job was not stopped")
			}
		})
	}
}

func TestMonoAACStartupDoesNotRequireStereoBoost(t *testing.T) {
	for _, remote := range []bool{false, true} {
		name := "local"
		if remote {
			name = "remote"
		}
		t.Run(name, func(t *testing.T) {
			version := testCompatVersion()
			version.AudioTracks[1].Channels = 6
			source := testCompatSource(NewResourceIDCodec(), version)
			source.TargetAudioChannels = 1
			file := &models.MediaFile{ID: version.FileID, FilePath: filepath.Join(t.TempDir(), "movie.mkv")}
			if err := os.WriteFile(file.FilePath, []byte("video"), 0o644); err != nil {
				t.Fatal(err)
			}
			store := NewPlaybackSessionStore(time.Hour, nil)
			store.Put(PlaybackSession{ID: "play-1", UpstreamSessionID: "upstream-1", MediaSources: []PlaybackMediaSource{source}})
			ffmpeg, _, _ := writeCompatAudioRecipeFFmpeg(t, false, "")
			handler := &PlaybackHandler{
				JWTSecret: "secret", NodeKeys: nodeauthtest.SameKey("secret"), playbackStore: store,
				sessionMgr: &testCompatSessionManager{sessions: map[string]*playback.Session{
					"upstream-1": {ID: "upstream-1", UserID: 7, ProfileID: "profile-1", MediaFileID: version.FileID, PlayMethod: playback.PlayTranscode},
				}},
				fileResolver: testCompatFileResolver{file: file},
				TranscodeDir: t.TempDir(), FFmpegPath: ffmpeg, tm: playback.NewTranscodeManager(),
			}
			if remote {
				var request transcodenode.TranscodeStartRequest
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet {
						// Mono AAC does not need the optional surround-to-stereo boost transformation.
						writeJSON(w, http.StatusOK, playback.HWAccelInfo{})
						return
					}
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Errorf("decode start request: %v", err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					writeJSON(w, http.StatusAccepted, transcodenode.TranscodeStartResponse{RequireAudioTrack: request.RequireAudioTrack})
				}))
				defer server.Close()
				if err := handler.startRemoteTranscode(t.Context(), "play-1", "upstream-1", source, file, 0, server.URL); err != nil {
					t.Fatal(err)
				}
				if request.SourceAudioChannels != 0 || request.TargetAudioChannels != 1 || request.AudioRecipeVersion != "" || request.RequireReady {
					t.Fatalf("mono incorrectly requires stereo recipe: %+v", request)
				}
			} else {
				live, err := handler.ensureTranscodeSession(t.Context(), "play-1", "upstream-1", source)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = live.Close() })
				opts := live.Opts()
				if opts.SourceAudioChannels != 0 || opts.TargetAudioChannels != 1 {
					t.Fatalf("mono startup channel recipe: source=%d target=%d", opts.SourceAudioChannels, opts.TargetAudioChannels)
				}
			}
			persisted, ok := store.Get("play-1")
			if !ok || persisted.Recipe == nil || persisted.Recipe.SourceAudioChannels != 0 || persisted.Recipe.TargetAudioChannels != 1 {
				t.Fatalf("mono recipe not persisted: %+v", persisted.Recipe)
			}
		})
	}
}

func TestCompatRebuildCannotReplacePlannedCopy(t *testing.T) {
	source := testCompatSource(NewResourceIDCodec(), testCompatVersion())
	source.HLSRemux, source.KeyframePlaylist = true, true
	dir := t.TempDir()
	path := filepath.Join(dir, "movie.mkv")
	card := playback.NewRecipeCard(7, "profile-1", source.FileID, "http://node", playback.TranscodeOpts{
		SessionID: "upstream-1", InputPath: path, SourceVideoCodec: "h264", TargetCodecVideo: compatCopyCodec,
		TargetCodecAudio: compatCopyCodec, KeyframePlaylist: true, KeyframePlanned: true,
		TotalDuration: 60, SegmentDuration: compatSegmentDuration, AudioTrackIndex: 1,
	})
	store := NewPlaybackSessionStore(time.Hour, nil)
	session := &Session{Token: "compat-token", StreamAppUserID: 7, ProfileID: "profile-1"}
	store.Put(PlaybackSession{
		ID: "play-1", CompatToken: session.Token, UpstreamSessionID: card.SessionID, Recipe: &card,
		UpstreamPlayMethod: "transcode", UpstreamMediaFileID: source.FileID, MediaSources: []PlaybackMediaSource{source},
	})
	manager := &testCompatSessionManager{sessions: map[string]*playback.Session{
		card.SessionID: {ID: card.SessionID, UserID: 7, MediaFileID: source.FileID, PlayMethod: playback.PlayTranscode},
	}}
	handler := &PlaybackHandler{playbackStore: store, sessionMgr: manager, tm: keyedTranscodeManager()}
	handler.tm.Config = func() playback.TranscodeRuntimeConfig { return playback.TranscodeRuntimeConfig{TranscodeDir: dir} }

	// While the file is offline, the same play and its recipe must survive a retry.
	_, err := handler.ensureTranscodeManifest(t.Context(), session, "play-1", source)
	if !errors.Is(err, playback.ErrKeyframePlanUnavailable) {
		t.Fatalf("offline source: got %v, want a temporary failure", err)
	}
	saved, ok := store.Get("play-1")
	if !ok || saved.Terminal || saved.Recipe == nil || !saved.Recipe.KeyframePlanned ||
		saved.UpstreamSessionID != card.SessionID || len(manager.stopCalls) != 0 {
		t.Fatalf("temporary failure ended or replaced the play: present=%t, stops=%v", ok, manager.stopCalls)
	}

	// Once readable, a source without an index must still refuse the original plan.
	if err := os.WriteFile(path, []byte("no keyframe index"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := handler.ensureTranscodeManifest(t.Context(), session, "play-1", source); !errors.Is(err, playback.ErrKeyframePlanChanged) {
		t.Fatalf("got %v, want the original plan refusal", err)
	}
}

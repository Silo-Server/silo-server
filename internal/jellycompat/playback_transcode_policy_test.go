package jellycompat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/nodepool/nodepooltest"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// limitsCompatSessionManager reports fixed playback limits for every account.
type limitsCompatSessionManager struct {
	*testCompatSessionManager
	limits playback.SessionLimits
	err    error
}

func (m *limitsCompatSessionManager) LimitsForUser(context.Context, int) (playback.SessionLimits, error) {
	return m.limits, m.err
}

// The client's profile takes the source's codecs in MP4 and HLS but not the
// source's MKV, so a remux is the route: HLS when the client accepts it,
// progressive otherwise.
const transcodePolicyPlaybackInfoBody = `{"DeviceProfile":{` +
	`"DirectPlayProfiles":[{"Type":"Video","Container":"mp4","VideoCodec":"h264","AudioCodec":"aac"}],` +
	`"TranscodingProfiles":[{"Type":"Video","Protocol":"hls","Container":"ts","VideoCodec":"h264","AudioCodec":"aac"}]}}`

// newTranscodePolicyHandler serves an H.264/AAC MKV, which the profile above
// takes as it is in MP4 or HLS.
func newTranscodePolicyHandler(t *testing.T) (*PlaybackHandler, string) {
	t.Helper()
	handler, routeID := newSubtitleSelectionHandler(t)
	version := subtitleSelectionVersion()
	version.CodecVideo, version.CodecAudio = "h264", "aac"
	handler.content = &stubContentService{detail: &upstreamItemDetail{ContentID: "movie-1", Versions: []catalog.FileVersion{version}}}
	return handler, routeID
}

// servePlaybackInfoAs posts body to PlaybackInfo as account 7.
func servePlaybackInfoAs(handler *PlaybackHandler, routeID, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/Items/"+routeID+"/PlaybackInfo", strings.NewReader(body))
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("id", routeID)
	ctx := context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx)
	ctx = context.WithValue(ctx, compatSessionKey, &Session{Token: "token-1", StreamAppUserID: 7, ProfileID: "profile-1"})
	rr := httptest.NewRecorder()
	handler.HandlePlaybackInfo(rr, req.WithContext(ctx))
	return rr
}

func postTranscodePolicyPlaybackResponse(t *testing.T, handler *PlaybackHandler, routeID, body string) playbackInfoResponseDTO {
	t.Helper()
	rr := servePlaybackInfoAs(handler, routeID, body)
	if rr.Code != http.StatusOK {
		t.Fatalf("PlaybackInfo status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var response playbackInfoResponseDTO
	if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if len(response.MediaSources) != 1 {
		t.Fatalf("media sources = %+v", response.MediaSources)
	}
	return response
}

func postTranscodePolicyPlaybackInfo(t *testing.T, handler *PlaybackHandler, routeID, body string) mediaSourceDTO {
	t.Helper()
	return postTranscodePolicyPlaybackResponse(t, handler, routeID, body).MediaSources[0]
}

func TestPlaybackInfoHLSWhenVideoTranscodingIsOff(t *testing.T) {
	for _, tc := range []struct {
		name                string
		option              string
		allowAudio, wantHLS bool
	}{
		{"copy both", "", false, true},
		{"audio conversion allowed", `"AllowAudioStreamCopy":false,`, true, true},
		{"audio conversion forbidden", `"AllowAudioStreamCopy":false,`, false, false},
		{"video conversion forbidden", `"AllowVideoStreamCopy":false,`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, route := newTranscodePolicyHandler(t)
			h.JWTSecret = "secret"
			h.sessionMgr = &limitsCompatSessionManager{
				testCompatSessionManager: &testCompatSessionManager{},
				limits:                   playback.SessionLimits{TranscodingDisabled: true, AudioTranscodingDisabled: !tc.allowAudio},
			}
			body := "{" + tc.option + transcodePolicyPlaybackInfoBody[1:]
			if !tc.wantHLS {
				rr := servePlaybackInfoAs(h, route, body)
				var response playbackInfoResponseDTO
				if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil || rr.Code != http.StatusOK || response.ErrorCode != playbackErrorNoCompatibleStream {
					t.Fatalf("PlaybackInfo = %d %s (%v), want NoCompatibleStream", rr.Code, rr.Body.String(), err)
				}
				return
			}
			source := postTranscodePolicyPlaybackInfo(t, h, route, body)
			if !source.SupportsTranscoding || !strings.Contains(source.TranscodingURL, "/remux-ts-v1/") || source.SupportsDirectStream {
				t.Fatalf("expected HLS remux, got %q, direct stream %t", source.TranscodingURL, source.SupportsDirectStream)
			}
		})
	}
}

// Turning off the server's video transcoder removes full video encodes and
// subtitle burn-in even when the request also rules out every copy route.
func TestPlaybackInfoHonorsServerVideoTranscodingSwitch(t *testing.T) {
	handler, routeID := newTranscodePolicyHandler(t)
	handler.JWTSecret = "secret"
	handler.sessionMgr = &limitsCompatSessionManager{testCompatSessionManager: &testCompatSessionManager{}}
	version := subtitleSelectionVersion()
	version.CodecVideo, version.CodecAudio = "hevc", "aac"
	version.VideoTracks[0].Codec = "hevc"
	handler.content = &stubContentService{detail: &upstreamItemDetail{ContentID: "movie-1", Versions: []catalog.FileVersion{version}}}

	transcodeEnabled := true
	handler.PlaybackConfig = func() config.PlaybackConfig {
		return config.PlaybackConfig{TranscodeEnabled: transcodeEnabled}
	}
	body := `{"EnableDirectStream":false,"AllowVideoStreamCopy":false,"DeviceProfile":{` +
		`"DirectPlayProfiles":[{"Type":"Video","Container":"mp4","VideoCodec":"hevc","AudioCodec":"aac"}],` +
		`"TranscodingProfiles":[{"Type":"Video","Protocol":"hls","Container":"ts","VideoCodec":"h264","AudioCodec":"aac"}]}}`
	allowed := postTranscodePolicyPlaybackInfo(t, handler, routeID, body)
	if !allowed.SupportsTranscoding || allowed.TranscodingURL == "" {
		t.Fatalf("fixture offers no full video encode while server transcoding is enabled: %+v", allowed)
	}

	transcodeEnabled = false
	rr := servePlaybackInfoAs(handler, routeID, body)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var response playbackInfoResponseDTO
	if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.MediaSources) != 0 {
		t.Fatalf("request with every copy route disabled was offered a media source: %+v", response.MediaSources)
	}
}

// HLS remuxes start through the transcode-shaped route but copy video, so the
// server's video transcoding switch must not remove them.
func TestPlaybackInfoKeepsHLSVideoCopyWhenServerTranscodingIsOff(t *testing.T) {
	handler, routeID := newTranscodePolicyHandler(t)
	handler.JWTSecret = "secret"
	handler.sessionMgr = &limitsCompatSessionManager{testCompatSessionManager: &testCompatSessionManager{}}
	handler.PlaybackConfig = func() config.PlaybackConfig {
		return config.PlaybackConfig{TranscodeEnabled: false}
	}

	response := postTranscodePolicyPlaybackResponse(t, handler, routeID, transcodePolicyPlaybackInfoBody)
	source := response.MediaSources[0]
	if !source.SupportsTranscoding || source.TranscodingURL == "" {
		t.Fatalf("server with video transcoding off lost the HLS video-copy route: %+v", source)
	}
	stored, ok := handler.playbackStore.Get(response.PlaySessionID)
	if !ok || len(stored.MediaSources) != 1 || !stored.MediaSources[0].HLSRemux {
		t.Fatalf("stored playback source is not an HLS remux: %+v, found=%v", stored, ok)
	}
	if stored.MediaSources[0].CanBurnSubtitle {
		t.Fatal("server with video transcoding off advertised subtitle burn-in")
	}
}

// A stale HLS URL must not stop a working stream when the server now
// refuses its replacement. Switching to a video copy is still allowed.
func TestUpstreamSwitchHonorsServerVideoTranscodingSwitch(t *testing.T) {
	for _, tc := range []struct {
		name      string
		source    PlaybackMediaSource
		wantStart bool
	}{
		{name: "full video encode", source: PlaybackMediaSource{FileID: 43}},
		{name: "HLS video copy", source: PlaybackMediaSource{FileID: 43, HLSRemux: true}, wantStart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, manager, store := newRemoteTranscodeHandler(t, "", &stubRecipeNodeStore{})
			store.Put(PlaybackSession{
				ID: "play-1", UpstreamSessionID: "upstream-1",
				UpstreamPlayMethod: "transcode", UpstreamMediaFileID: 42,
			})
			handler.PlaybackConfig = func() config.PlaybackConfig {
				return config.PlaybackConfig{TranscodeEnabled: false}
			}
			_, err := handler.ensureUpstreamPlayback(t.Context(), &Session{StreamAppUserID: 7, ProfileID: "profile-1"}, "play-1", tc.source, "transcode")
			if tc.wantStart {
				if err != nil || manager.startCalls != 1 {
					t.Fatalf("video copy error=%v, starts=%d, want one start", err, manager.startCalls)
				}
				return
			}
			if err == nil || manager.startCalls != 0 || len(manager.stopCalls) != 0 {
				t.Fatalf("switch error=%v, starts=%d, stopped=%v, want refusal without interrupting playback", err, manager.startCalls, manager.stopCalls)
			}
			rr := httptest.NewRecorder()
			writeCompatUpstreamError(rr, err)
			if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), `"Error":"TranscodingDisabled"`) {
				t.Fatalf("refusal response status=%d, body=%s", rr.Code, rr.Body.String())
			}
		})
	}
}

type switchOnWorkerRelease struct {
	*nodepool.Planner
	t       *testing.T
	handler *PlaybackHandler
	session *Session
}

// Switch after the worker refusal but before its cleanup.
func (p *switchOnWorkerRelease) ReleaseSession(id string) {
	p.Planner.ReleaseSession(id)
	copySource := PlaybackMediaSource{FileID: 43, HLSRemux: true}
	if _, err := p.handler.ensureUpstreamPlayback(p.t.Context(), p.session, "play-1", copySource, "transcode"); err != nil {
		p.t.Fatal(err)
	}
}

// The native session can already exist when an admin disables encoding.
// Its first master request still needs permission to start a video encoder.
func TestMasterManifestRefusesFirstEncodeOnAttachedUpstream(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		worker, replaced, localWon bool
	}{
		{name: "local"},
		{name: "worker", worker: true},
		{name: "worker overtaken by video copy", worker: true, replaced: true},
		{name: "worker overtaken by local encoder", worker: true, localWon: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, manager, store := newRemoteTranscodeHandler(t, "", &stubRecipeNodeStore{})
			session := &Session{Token: "compat-token", StreamAppUserID: 7, ProfileID: "profile-1"}
			source := testRemoteTranscodeSource()
			store.Put(PlaybackSession{
				ID: "play-1", CompatToken: "compat-token", RouteItemID: "item",
				UpstreamSessionID: "upstream-1", UpstreamPlayMethod: "transcode",
				UpstreamMediaFileID: source.FileID, MediaSources: []PlaybackMediaSource{source},
			})
			winner := &playback.TranscodeSession{}
			handler.PlaybackConfig = func() config.PlaybackConfig {
				// Let a local start win after the worker binds its route.
				if upstream := manager.sessions["upstream-1"]; tc.localWon && upstream != nil && upstream.TranscodeNodeURL != "" {
					upstream.TranscodeNodeURL = ""
					handler.tm.RegisterTranscodeSession(upstream.ID, winner)
				}
				return config.PlaybackConfig{TranscodeEnabled: false}
			}
			if tc.worker {
				node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/transcode/start" {
						t.Error("sent a start request to the worker with encoding disabled")
					}
					http.NotFound(w, r)
				}))
				defer node.Close()
				pool := nodepooltest.NewTranscodePool()
				pool.SetNodes([]*nodepool.Node{{URL: node.URL, Enabled: true, Healthy: true}})
				planner := nodepool.NewPlanner(nodepool.NewProxyPool(), pool)
				handler.NodePlanner = planner
				requireCompatWorkerRouting(handler)
				if tc.replaced {
					handler.NodePlanner = &switchOnWorkerRelease{planner, t, handler, session}
				}
			} else {
				handler.TranscodeDir = t.TempDir()
				handler.FFmpegPath = writeCompatTestFFmpeg(t)
				t.Cleanup(func() { handler.tm.CloseTranscodeSession("upstream-1", "") })
			}
			request := httptest.NewRequest(http.MethodGet, "/Videos/item/master.m3u8?PlaySessionId=play-1&MediaSourceId="+source.ID, nil)
			request = request.WithContext(context.WithValue(request.Context(), compatSessionKey, session))
			recorder := httptest.NewRecorder()
			handler.HandleMasterManifest(recorder, request)
			if tc.localWon {
				// A worker-only request cannot use the local winner or stop it.
				if recorder.Code != http.StatusServiceUnavailable || !strings.Contains(recorder.Body.String(), compatRoutingPolicyUnsatisfiedCode) {
					t.Errorf("master status=%d, body=%.120s, want 503 RoutingPolicyUnsatisfied", recorder.Code, recorder.Body.String())
				}
				if _, ok := store.Get("play-1"); !ok || handler.tm.GetTranscodeSession("upstream-1") != winner {
					t.Fatal("worker request ended the local stream")
				}
				return
			}
			if handler.tm.GetTranscodeSession("upstream-1") != nil {
				t.Error("started a local encoder with encoding disabled")
			}
			if recorder.Code != http.StatusForbidden || !strings.Contains(recorder.Body.String(), `"Error":"TranscodingDisabled"`) {
				t.Errorf("master status=%d, body=%.120s, want 403 TranscodingDisabled", recorder.Code, recorder.Body.String())
			}
			if tc.replaced {
				if current, ok := store.Get("play-1"); !ok || current.UpstreamMediaFileID != 43 || manager.sessions[current.UpstreamSessionID] == nil {
					t.Fatalf("refusal ended a newer video copy, stopped=%v", manager.stopCalls)
				}
			} else if manager.sessions["upstream-1"] != nil {
				t.Error("refused encoder kept its native session")
			}
		})
	}
}

func TestRefusedEncodeAfterConcurrentReconstruction(t *testing.T) {
	manager := playback.NewSessionManager(1, 1)
	store := NewPlaybackSessionStore(time.Hour, nil)
	handler := &PlaybackHandler{playbackStore: store, sessionMgr: manager, tm: keyedTranscodeManager()}
	handler.tm.Sessions = manager
	session := &Session{Token: "tok", StreamAppUserID: 7, ProfileID: "profile-1"}
	source := PlaybackMediaSource{FileID: 42}
	first := PlaybackSession{
		ID: "play-1", CompatToken: session.Token, UpstreamSessionID: "upstream-1",
		UpstreamPlayMethod: "transcode", UpstreamMediaFileID: source.FileID,
	}
	store.Put(first)
	// Both requests read the binding before either reconstructed the session.
	second := first
	for _, play := range []*PlaybackSession{&first, &second} {
		if ok, err := handler.reconstructUpstream(t.Context(), session, play, source, "transcode"); err != nil || !ok {
			t.Fatalf("reconstruct = %v, %v", ok, err)
		}
	}
	handler.teardownRefusedEncode(t.Context(), &first)
	if _, err := manager.GetSession(second.UpstreamSessionID); err != nil {
		t.Fatalf("older refusal ended the later start: %v", err)
	}
	handler.teardownRefusedEncode(t.Context(), &second)
	if _, err := manager.StartSession(7, "profile-1", 43, playback.PlayDirect, false); err != nil {
		t.Fatalf("latest refusal kept the only stream slot: %v", err)
	}
}

// A failed durable write must not keep the only stream slot occupied. The
// same refusal arriving after a switch retired the old session must leave
// the play available for the new source.
func TestRefusedEncodeReleasesOnlyItsOwnSlot(t *testing.T) {
	for _, switching := range []bool{false, true} {
		name := "database unavailable"
		if switching {
			name = "video copy attaching"
		}
		t.Run(name, func(t *testing.T) {
			manager := playback.NewSessionManager(1, 1)
			old, err := manager.StartSession(7, "profile-1", 42, playback.PlayTranscode, false)
			if err != nil {
				t.Fatal(err)
			}
			var store CompatPlaybackStore = NewPlaybackSessionStore(time.Hour, nil)
			if !switching {
				store = NewDurableCompatPlaybackStore(newUnreachableCompatPool(t), time.Hour, nil)
			}
			play := PlaybackSession{
				ID: "play-1", CompatToken: "tok", UpstreamSessionID: old.ID,
				UpstreamPlayMethod: "transcode", UpstreamMediaFileID: 42,
			}
			store.Put(play)
			sessions := &slotFreeingSessionManager{SessionManager: manager}
			handler := &PlaybackHandler{playbackStore: store, sessionMgr: sessions, tm: keyedTranscodeManager()}
			refuse := func() { handler.teardownRefusedEncode(t.Context(), &play) }
			if switching {
				sessions.beforeStart = refuse
				session := &Session{Token: "tok", StreamAppUserID: 7, ProfileID: "profile-1"}
				source := PlaybackMediaSource{FileID: 43, HLSRemux: true}
				current, err := handler.ensureUpstreamPlayback(t.Context(), session, play.ID, source, "transcode")
				if err != nil || current.UpstreamMediaFileID != source.FileID {
					t.Fatalf("video copy could not attach after refusal: %v", err)
				}
				return
			}
			refuse()
			if _, err := manager.StartSession(7, "profile-1", 43, playback.PlayDirect, false); err != nil {
				t.Fatalf("refused encode kept the stream slot: %v", err)
			}
		})
	}
}

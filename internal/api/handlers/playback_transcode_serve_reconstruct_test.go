package handlers

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// TestTranscodeServeReconstructsPlainTranscodeFromTokenOnLiveSession pins the
// live-session recovery contract for plain (non-tone-mapped) transcodes: a
// live Session whose runtime is gone must reconstruct from the client's recipe
// token instead of answering 404, joining the same atomic playback+runtime
// front door the tone-mapped path uses.
func TestTranscodeServeReconstructsPlainTranscodeFromTokenOnLiveSession(t *testing.T) {
	sessionMgr := playback.NewSessionManager(0, 0)
	handler := newKeyedPlaybackHandler(sessionMgr)
	handler.PlaybackConfig = playbackTestConfig(writePlaybackTestFFmpegSleep(t, "30"), t.TempDir())
	handler.JWTSecret = "test-secret"
	handler.NodeKeys = nodeauthtest.SameKey("test-secret")

	live, err := sessionMgr.StartSession(1, "profile-1", 42, playback.PlayTranscode, true)
	if err != nil {
		t.Fatalf("start live session: %v", err)
	}
	card := playback.NewRecipeCard(1, "profile-1", 42, "", playback.TranscodeOpts{
		SessionID: live.ID, InputPath: "/media/movie.mkv",
		TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
		AudioTrackIndex: -1, SubtitleTrackIndex: -1,
	})
	token := handler.signSessionToken(card, false)
	if token == "" {
		t.Fatal("sign stream token returned empty")
	}

	rec := httptest.NewRecorder()
	handler.HandleGetTranscodeManifest(rec, playbackTestRequest(http.MethodGet,
		"/api/v1/playback/transcode/"+live.ID+"/master.m3u8?st="+token,
		nil, map[string]string{"session_id": live.ID}))
	t.Cleanup(func() {
		if ts := handler.tm.GetTranscodeSession(live.ID); ts != nil {
			_ = ts.Close()
		}
	})

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s, want reconstructed manifest", rec.Code, rec.Body.String())
	}
	if handler.tm.GetTranscodeSession(live.ID) == nil {
		t.Fatal("live plain transcode was not reconstructed from its token")
	}
}

// A transcode this server rebuilds after a restart may get another encoder than
// the one its live row names, as after a change of the hardware setting. The
// session names the one it runs with now (#6889).
func TestTranscodeServeNamesTheRebuiltEncoder(t *testing.T) {
	sessionMgr := playback.NewSessionManager(0, 0)
	handler := newKeyedPlaybackHandler(sessionMgr)
	handler.PlaybackConfig = playbackTestConfig(writePlaybackTestFFmpegSleep(t, "30"), t.TempDir())
	handler.JWTSecret = "test-secret"
	handler.NodeKeys = nodeauthtest.SameKey("test-secret")
	settings := handler.PlaybackConfig()
	settings.HWAccel = playback.HWAccelNone
	handler.PlaybackConfig = func() config.PlaybackConfig { return settings }
	const sessionID = "restarted-session"
	handler.AdminStore = &liveRowAdminStore{live: &playback.Session{
		ID: sessionID, UserID: 1, ProfileID: "profile-1", PlayMethod: playback.PlayTranscode, TranscodeHWAccel: "qsv",
	}}
	token := handler.signSessionToken(playback.NewRecipeCard(1, "profile-1", 42, "", playback.TranscodeOpts{
		SessionID: sessionID, InputPath: "/media/movie.mkv", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
		SegmentDuration: 2, AudioTrackIndex: -1, SubtitleTrackIndex: -1, HWAccel: "qsv",
	}), false)

	rec := httptest.NewRecorder()
	handler.HandleGetTranscodeManifest(rec, playbackTestRequest(http.MethodGet,
		"/api/v1/playback/transcode/"+sessionID+"/master.m3u8?st="+token, nil, map[string]string{"session_id": sessionID}))
	runtime := handler.tm.GetTranscodeSession(sessionID)
	if rec.Code != http.StatusOK || runtime == nil {
		t.Fatalf("status = %d, runtime = %v, body = %s, want a rebuilt transcode", rec.Code, runtime, rec.Body.String())
	}
	t.Cleanup(func() { _ = runtime.Close() })
	session, err := sessionMgr.GetSession(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	opts := runtime.Opts()
	if got, want := session.TranscodeHWAccel, opts.EffectiveEncoderHWAccel(); got != want || got == "" || got == "qsv" {
		t.Fatalf("encoder = %q, want the rebuilt transcode's %q", got, want)
	}
}

// Without session affinity, a replica can keep the copy of a session it
// started (direct play, or an earlier local transcode) after another replica
// replans it onto a transcode node. The client's new token names that node.
// This replica relays to it and never starts its own FFmpeg (#4601). When
// the transport moved to another node since, the shared node recipe store
// names that node and the relay follows it. A denied transport gets 410, and
// when the node cannot be reached the client hears 404 and replans.
func TestTranscodeServeStaleCopyRelaysToTheTokensNode(t *testing.T) {
	const transport = "plan-transport"
	for _, tc := range []struct {
		name      string
		method    playback.PlayMethod
		reachable bool
		// movedTo stores the transport's card naming the live node, while the
		// token still names the unreachable node it left.
		movedTo bool
		denied  bool
		segment bool
		want    int
	}{
		{name: "direct copy", method: playback.PlayDirect, reachable: true, want: http.StatusOK},
		{name: "local transcode copy", method: playback.PlayTranscode, reachable: true, segment: true, want: http.StatusOK},
		{name: "transport moved to another node", method: playback.PlayDirect, movedTo: true, want: http.StatusOK},
		{name: "transport denied", method: playback.PlayDirect, reachable: true, denied: true, want: http.StatusGone},
		{name: "node unreachable", method: playback.PlayDirect, want: http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sessionMgr := playback.NewSessionManager(0, 0)
			handler := newKeyedPlaybackHandler(sessionMgr)
			handler.PlaybackConfig = playbackTestConfig(writePlaybackTestFFmpegSleep(t, "30"), t.TempDir())
			handler.JWTSecret = "test-secret"
			handler.NodeKeys = nodeauthtest.SameKey("test-secret")
			node, hits := countingNode(t, http.StatusOK)
			nodeURL := node.URL
			if !tc.reachable {
				nodeURL = unreachableNodeURL(t)
			}

			stale, err := sessionMgr.StartSession(1, "profile-1", 42, tc.method, true)
			if err != nil {
				t.Fatalf("start live session: %v", err)
			}
			card := playback.NewRecipeCard(1, "profile-1", 42, nodeURL, playback.TranscodeOpts{
				SessionID: stale.ID, TranscodeTransportID: transport, InputPath: "/media/movie.mkv",
				TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
				AudioTrackIndex: -1, SubtitleTrackIndex: -1,
			})
			if tc.movedTo {
				moved := card
				moved.TranscodeNodeURL = node.URL
				handler.NodeRecipeStore = &sharedRecipeStore{cards: map[string]playback.RecipeCard{transport: moved}}
			}
			if tc.denied {
				deny := relayStreamDeny(t)
				deny.Deny(t.Context(), transport)
				handler.StreamDeny = deny
			}
			token := handler.signSessionToken(card, false)
			if token == "" {
				t.Fatal("sign stream token returned empty")
			}

			rec := httptest.NewRecorder()
			if tc.segment {
				handler.HandleGetTranscodeSegment(rec, playbackTestRequest(http.MethodGet,
					"/api/v2/playback/transcode/"+stale.ID+"/segment/seg_00003.ts?st="+token,
					nil, map[string]string{"session_id": stale.ID, "name": "seg_00003.ts"}))
			} else {
				handler.HandleGetTranscodeManifest(rec, playbackTestRequest(http.MethodGet,
					"/api/v2/playback/transcode/"+stale.ID+"/master.m3u8?st="+token,
					nil, map[string]string{"session_id": stale.ID}))
			}
			t.Cleanup(func() {
				if ts := handler.tm.GetTranscodeSession(stale.ID); ts != nil {
					_ = ts.Close()
				}
			})

			if handler.tm.GetTranscodeSession(stale.ID) != nil {
				t.Fatal("started a local transcode for a session that runs on a node")
			}
			if rec.Code != tc.want {
				t.Fatalf("status = %d, body = %s, want %d", rec.Code, rec.Body.String(), tc.want)
			}
			wantHits := int32(0)
			if tc.want == http.StatusOK {
				wantHits = 1
				if rec.Body.String() != "node answer" {
					t.Fatalf("body = %q, want the node's answer", rec.Body.String())
				}
			}
			if got := hits.Load(); got != wantHits {
				t.Fatalf("node hits = %d, want %d", got, wantHits)
			}
		})
	}
}

// TestCrashedLocalTranscodeKeepsItsPlaybackSession covers #5336. When a local
// FFmpeg exits with an error, the exit monitor drops the dead transcode but
// keeps the playback session, so a replan finds it and the next request
// rebuilds the transcode from the client's token.
func TestCrashedLocalTranscodeKeepsItsPlaybackSession(t *testing.T) {
	sessionMgr := playback.NewSessionManager(0, 0)
	handler := newKeyedPlaybackHandler(sessionMgr)
	handler.PlaybackConfig = playbackTestConfig(writePlaybackTestFFmpegSleep(t, "30"), t.TempDir())
	handler.JWTSecret = "test-secret"

	live, err := sessionMgr.StartSession(1, "profile-1", 42, playback.PlayTranscode, true)
	if err != nil {
		t.Fatalf("start live session: %v", err)
	}
	dead := playback.NewExitedTranscodeSessionForTest(t.TempDir(), errors.New("signal: killed"))
	handler.tm.RegisterTranscodeSession(live.ID, dead)
	synctest.Test(t, func(t *testing.T) {
		handler.tm.MonitorLocalTranscodeExit(live.ID, dead)
		time.Sleep(3 * time.Second) //nolint:forbidigo // synctest advances virtual time past the monitor's two-second delay
		synctest.Wait()
	})

	if handler.tm.GetTranscodeSession(live.ID) != nil {
		t.Fatal("the crashed transcode is still registered")
	}
	if _, err := sessionMgr.GetSession(live.ID); err != nil {
		t.Fatalf("the crash ended the playback session: %v", err)
	}

	card := playback.NewRecipeCard(1, "profile-1", 42, "", playback.TranscodeOpts{
		SessionID: live.ID, InputPath: "/media/movie.mkv",
		TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
		AudioTrackIndex: -1, SubtitleTrackIndex: -1,
	})
	rec := httptest.NewRecorder()
	handler.HandleGetTranscodeManifest(rec, playbackTestRequest(http.MethodGet,
		"/api/v1/playback/transcode/"+live.ID+"/master.m3u8?st="+handler.signSessionToken(card, false),
		nil, map[string]string{"session_id": live.ID}))
	t.Cleanup(func() {
		if ts := handler.tm.GetTranscodeSession(live.ID); ts != nil {
			_ = ts.Close()
		}
	})
	if rec.Code != http.StatusOK || handler.tm.GetTranscodeSession(live.ID) == nil {
		t.Fatalf("manifest after the crash = %d %s, want the transcode rebuilt", rec.Code, rec.Body.String())
	}
}

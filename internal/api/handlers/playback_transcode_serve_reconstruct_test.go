package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// A session can end between a request loading it and the request rebuilding its
// transcode. The rebuilt FFmpeg would then run with nothing to stop it.
func TestTranscodeServeRebuildStopsWhenTheSessionEnded(t *testing.T) {
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
	handler.PlaybackConfig = playbackTestConfig(writePlaybackTestFFmpegSleep(t, "30"), t.TempDir())
	card := playback.NewRecipeCard(1, "profile-1", 42, "", playback.TranscodeOpts{
		SessionID: "ended-session", InputPath: "/media/movie.mkv",
		TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
		AudioTrackIndex: -1, SubtitleTrackIndex: -1,
	})
	runtime, err := handler.reconstructTransportForServe(t.Context(), "ended-session", -1, &card)
	if runtime != nil || err != nil {
		t.Errorf("rebuild for an ended session = %v, %v, want none", runtime, err)
	}
	if orphan := handler.tm.GetTranscodeSession("ended-session"); orphan != nil {
		_ = orphan.Close()
		t.Error("a transcode was left running without a session")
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

func TestHandleGetTranscodeSegmentUnreadableCopyPlaylist(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}
	sessions := playback.NewSessionManager(0, 0)
	handler := newKeyedPlaybackHandler(sessions)
	ffmpeg, root := writePlaybackTestFFmpeg(t), t.TempDir()
	handler.PlaybackConfig = playbackTestConfig(ffmpeg, root)
	handler.JWTSecret = "test-secret"
	live, err := sessions.StartSession(1, "profile-1", 42, playback.PlayTranscode, true)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, live.ID)
	opts := playback.TranscodeOpts{
		FFmpegPath: ffmpeg, InputPath: "/media/movie.mkv", OutputDir: dir, SessionID: live.ID,
		TargetCodecVideo: "copy", TargetCodecAudio: "copy", SegmentDuration: 2,
		AudioTrackIndex: -1, SubtitleTrackIndex: -1,
	}
	ts, err := playback.StartTranscode(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	handler.tm.RegisterTranscodeSession(live.ID, ts)
	t.Cleanup(func() {
		_ = os.Chmod(dir, 0o700)
		handler.tm.CloseTranscodeSession(live.ID, "")
	})
	if _, err := ts.WaitForSegment("stream.m3u8", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "seg_0.m4s"), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	if err := ts.RestartWithCopySeekAnchor(t.Context(), 0, 0, 0); !errors.Is(err, playback.ErrTranscodeCleanupFailed) {
		t.Fatalf("initial restart = %v, want cleanup failure", err)
	}
	if err := os.Chmod(filepath.Join(dir, "stream.m3u8"), 0); err != nil {
		t.Fatal(err)
	}
	token := handler.signSessionToken(playback.NewRecipeCard(1, "profile-1", 42, "", opts), false)
	get := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.HandleGetTranscodeSegment(rec, playbackTestRequest(http.MethodGet,
			"/api/v2/playback/transcode/"+live.ID+"/segment/seg_0.m4s?st="+token,
			nil, map[string]string{"session_id": live.ID, "name": "seg_0.m4s"}))
		return rec
	}
	if rec := get(); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("blocked cleanup = %d %s, want 503", rec.Code, rec.Body.String())
	}
	// Restore removal rights only. No playlist request or chmod of the
	// stale manifest should be needed to recover through the segment route.
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if rec := get(); rec.Code != http.StatusOK || rec.Body.String() != "x" || ts.NeedsCleanupRecovery() {
		t.Fatalf("first segment retry = %d %q, want fresh segment", rec.Code, rec.Body.String())
	}
}

func TestHandleGetTranscodeSegmentReturns503OnCleanupError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}

	binDir := t.TempDir()
	ffmpegPath := filepath.Join(binDir, "ffmpeg")
	ffprobePath := filepath.Join(binDir, "ffprobe")
	launchLog := filepath.Join(binDir, "launches")
	ffprobeScript := "#!/bin/sh\nprintf '{\"streams\":[{\"width\":720,\"height\":576}],\"frames\":[{}]}\\n'\n"
	ffmpegScript := "#!/bin/sh\n" +
		"start_num=0\n" +
		"prev=''\n" +
		"last=''\n" +
		"for arg in \"$@\"; do\n" +
		"  case \"$arg\" in\n" +
		"    -h) exit 0;;\n" +
		"    -hwaccels) printf 'Hardware acceleration methods:\\nvideotoolbox\\n'; exit 0;;\n" +
		"    -encoders) printf ' V..... h264_videotoolbox\\n V..... libx264\\n'; exit 0;;\n" +
		"    -filters) printf ' ... scale V->V\\n'; exit 0;;\n" +
		"    null) printf 'Output #0, null, to pipe:\\n  Stream #0:0: Video: wrapped_avframe, yuv420p10le(progressive), 600x480 [SAR 64:45 DAR 16:9], q=2-31\\n' >&2; exit 0;;\n" +
		"  esac\n" +
		"  if [ \"$prev\" = \"-start_number\" ]; then start_num=\"$arg\"; fi\n" +
		"  prev=\"$arg\"\n" +
		"  last=\"$arg\"\n" +
		"done\n" +
		"dir=$(dirname \"$last\")\n" +
		"seg=$(printf 'seg_%05d.ts' \"$start_num\")\n" +
		"case \"$*\" in *h264_metadata=sample_aspect_ratio=64/45*) tag=sar;; *) tag=nosar;; esac\n" +
		"printf '%s:%s\\n' \"$start_num\" \"$tag\" >> \"" + launchLog + "\"\n" +
		"printf '%s' \"$tag\" > \"$dir/$seg\"\n" +
		"if [ \"$start_num\" = 3 ]; then\n" +
		"  printf '%s' \"$tag\" > \"$dir/seg_00004.ts\"\n" +
		"  printf '%s' \"$tag\" > \"$dir/seg_00005.ts\"\n" +
		"fi\n" +
		"printf '#EXTM3U\\n#EXT-X-TARGETDURATION:2\\n#EXT-X-MEDIA-SEQUENCE:%s\\n#EXTINF:2,\\n%s\\n' \"$start_num\" \"$seg\" > \"$last\"\n" +
		"exec sleep 60\n"
	if err := os.WriteFile(ffmpegPath, []byte(ffmpegScript), 0o755); err != nil {
		t.Fatal(err)
	}

	mediaPath := filepath.Join(t.TempDir(), "anamorphic.mkv")
	if err := os.WriteFile(mediaPath, []byte("media"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, mode := range []struct {
		name       string
		perm       os.FileMode
		retryStale bool
	}{
		{name: "0500_remove_denied", perm: 0o500},
		{name: "0300_readdir_denied", perm: 0o300},
		{name: "0500_retry_stale", perm: 0o500, retryStale: true},
		{name: "0300_retry_stale", perm: 0o300, retryStale: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			_ = os.Remove(ffprobePath)
			_ = os.Remove(launchLog)
			sessionMgr := playback.NewSessionManager(0, 0)
			handler := newKeyedPlaybackHandler(sessionMgr)
			transcodeDir := t.TempDir()
			handler.PlaybackConfig = playbackTestConfig(ffmpegPath, transcodeDir)
			handler.JWTSecret = "test-secret"

			live, err := sessionMgr.StartSession(1, "profile-1", 42, playback.PlayTranscode, true)
			if err != nil {
				t.Fatalf("start live session: %v", err)
			}
			outDir := filepath.Join(transcodeDir, live.ID)
			opts := playback.TranscodeOpts{
				FFmpegPath:             ffmpegPath,
				InputPath:              mediaPath,
				OutputDir:              outDir,
				SessionID:              live.ID,
				SourceVideoCodec:       "h264",
				SourceVideoProfile:     "High 10",
				SourceVideoBitDepth:    10,
				SourceVideoProgressive: true,
				SourceVideoWidth:       720,
				SourceVideoHeight:      576,
				SourceVideoAspectRatio: "16:9",
				TargetCodecVideo:       "h264",
				TargetCodecAudio:       "aac",
				TargetResolution:       "480p",
				TargetBitrateKbps:      2000,
				SegmentDuration:        2,
				TotalDuration:          120,
				StartSegmentNumber:     3,
				HWAccel:                "videotoolbox",
			}
			ts, err := playback.StartTranscode(context.Background(), opts)
			if err != nil {
				t.Fatalf("StartTranscode() error: %v", err)
			}
			t.Cleanup(func() {
				_ = os.Chmod(outDir, 0o700)
				_ = ts.Close()
			})

			if _, err := ts.WaitForSegment("stream.m3u8", 5*time.Second); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(ffprobePath, []byte(ffprobeScript), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(outDir, mode.perm); err != nil {
				t.Fatalf("chmod %o: %v", mode.perm, err)
			}
			handler.tm.RegisterTranscodeSession(live.ID, ts)

			card := playback.NewRecipeCard(1, "profile-1", 42, "", opts)
			token := handler.signSessionToken(card, false)
			get := func(name string) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				handler.HandleGetTranscodeSegment(rec, playbackTestRequest(http.MethodGet,
					"/api/v2/playback/transcode/"+live.ID+"/segment/"+name+"?st="+token,
					nil, map[string]string{"session_id": live.ID, "name": name}))
				return rec
			}
			if mode.retryStale {
				// A player keeps its VOD playlist and seeks back into the old
				// generation after a failed seek. No playlist reload intervenes.
				if rec := get("seg_00020.ts"); rec.Code != http.StatusServiceUnavailable {
					t.Fatalf("seek status = %d body=%s, want 503", rec.Code, rec.Body.String())
				}
				if !ts.NeedsCleanupRecovery() {
					t.Fatal("seek did not leave stale output pending cleanup")
				}
				synctest.Test(t, func(t *testing.T) {
					handler.tm.MonitorLocalTranscodeExit(live.ID, ts)
					time.Sleep(3 * time.Second) //nolint:forbidigo // advance virtual time past the exit monitor delay
					synctest.Wait()
				})
				if err := os.Chmod(outDir, 0o700); err != nil {
					t.Fatal(err)
				}
				results := make(chan *httptest.ResponseRecorder, 2)
				for range cap(results) {
					go func() { results <- get("seg_00004.ts") }()
				}
				for range cap(results) {
					if rec := <-results; rec.Code != http.StatusOK || rec.Body.String() != "sar" {
						t.Errorf("first retry status = %d body=%q, want 200 with corrected SAR", rec.Code, rec.Body.String())
					}
				}
				if launches, err := os.ReadFile(launchLog); err != nil || string(launches) != "3:nosar\n4:sar\n" {
					t.Fatalf("launches = %q, %v, want one replacement at segment 4", launches, err)
				}
				return
			}
			// Check the existing segment before a failed seek blocks the directory.
			if mode.perm == 0o300 {
				staleRec := get("seg_00004.ts")
				if staleRec.Code != http.StatusServiceUnavailable {
					t.Fatalf("initial stale segment status under 0300 = %d body=%s, want 503", staleRec.Code, staleRec.Body.String())
				}
			}
			rec := get("seg_00002.ts")
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("initial segment status under %o = %d body=%s, want 503", mode.perm, rec.Code, rec.Body.String())
			}

			// Restore permissions and verify direct segment retry recovers
			// cleanly without manual Restart(), purging stale seg_00004.ts.
			if err := os.Chmod(outDir, 0o700); err != nil {
				t.Fatalf("restore chmod 0700: %v", err)
			}
			okRec := get("seg_00002.ts")
			if okRec.Code != http.StatusOK {
				t.Fatalf("post-recovery segment status = %d body=%s, want 200", okRec.Code, okRec.Body.String())
			}
			if _, statErr := os.Stat(filepath.Join(outDir, "seg_00004.ts")); !os.IsNotExist(statErr) {
				t.Fatalf("stale seg_00004.ts survived recovery under %o, stat err = %v", mode.perm, statErr)
			}
		})
	}

	t.Run("unrelated_non_cleanup_error_stays_500", func(t *testing.T) {
		sessionMgr := playback.NewSessionManager(0, 0)
		handler := newKeyedPlaybackHandler(sessionMgr)
		handler.PlaybackConfig = playbackTestConfig(writePlaybackTestFFmpegSleep(t, "30"), t.TempDir())
		handler.JWTSecret = "test-secret"

		live, err := sessionMgr.StartSession(1, "profile-1", 42, playback.PlayTranscode, true)
		if err != nil {
			t.Fatalf("start live session: %v", err)
		}
		dead := playback.NewExitedTranscodeSessionForTest(t.TempDir(), errors.New("unrelated ffmpeg failure"))
		handler.tm.RegisterTranscodeSession(live.ID, dead)
		card := playback.NewRecipeCard(1, "profile-1", 42, "", playback.TranscodeOpts{
			SessionID: live.ID, InputPath: "/media/movie.mkv",
			TargetCodecVideo: "copy", TargetCodecAudio: "aac", SegmentDuration: 2,
		})
		token := handler.signSessionToken(card, false)
		rec := httptest.NewRecorder()
		handler.HandleGetTranscodeSegment(rec, playbackTestRequest(http.MethodGet,
			"/api/v2/playback/transcode/"+live.ID+"/segment/seg_00004.ts?st="+token,
			nil, map[string]string{"session_id": live.ID, "name": "seg_00004.ts"}))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("unrelated failure segment status = %d body=%s, want 500", rec.Code, rec.Body.String())
		}
	})
}

func TestHandleGetTranscodeManifestPreservesPendingCleanupThroughExitMonitor(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}

	modes := []struct {
		name string
		perm os.FileMode
	}{
		{name: "dir_0500", perm: 0o500},
		{name: "dir_0300", perm: 0o300},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			binDir := t.TempDir()
			ffmpegPath := filepath.Join(binDir, "ffmpeg")
			ffprobePath := filepath.Join(binDir, "ffprobe")
			ffprobeScript := "#!/bin/sh\nprintf '{\"streams\":[{\"width\":720,\"height\":576}],\"frames\":[{}]}\\n'\n"
			ffmpegScript := "#!/bin/sh\n" +
				"start_num=0\n" +
				"prev=''\n" +
				"last=''\n" +
				"for arg in \"$@\"; do\n" +
				"  case \"$arg\" in\n" +
				"    -h) exit 0;;\n" +
				"    -hwaccels) printf 'Hardware acceleration methods:\\nvideotoolbox\\n'; exit 0;;\n" +
				"    -encoders) printf ' V..... h264_videotoolbox\\n V..... libx264\\n'; exit 0;;\n" +
				"    -filters) printf ' ... scale V->V\\n'; exit 0;;\n" +
				"    null) printf 'Output #0, null, to pipe:\\n  Stream #0:0: Video: wrapped_avframe, yuv420p10le(progressive), 600x480 [SAR 64:45 DAR 16:9], q=2-31\\n' >&2; exit 0;;\n" +
				"  esac\n" +
				"  if [ \"$prev\" = \"-start_number\" ]; then start_num=\"$arg\"; fi\n" +
				"  prev=\"$arg\"\n" +
				"  last=\"$arg\"\n" +
				"done\n" +
				"dir=$(dirname \"$last\")\n" +
				"seg=$(printf 'seg_%05d.ts' \"$start_num\")\n" +
				"printf 'clean-%s' \"$start_num\" > \"$dir/$seg\"\n" +
				"printf '#EXTM3U\\n#EXT-X-VERSION:3\\n#EXT-X-TARGETDURATION:2\\n#EXT-X-MEDIA-SEQUENCE:%s\\n#EXTINF:2.0,\\n%s\\n' \"$start_num\" \"$seg\" > \"$dir/stream.m3u8\"\n" +
				"exit 0\n"

			if err := os.WriteFile(ffmpegPath, []byte(ffmpegScript), 0o755); err != nil {
				t.Fatal(err)
			}

			mediaPath := filepath.Join(t.TempDir(), "high10.mkv")
			if err := os.WriteFile(mediaPath, []byte("fixture"), 0o644); err != nil {
				t.Fatal(err)
			}

			transcodeRoot := t.TempDir()
			sessionMgr := playback.NewSessionManager(0, 0)
			handler := newKeyedPlaybackHandler(sessionMgr)
			handler.PlaybackConfig = playbackTestConfig(ffmpegPath, transcodeRoot)
			handler.JWTSecret = "test-secret"

			live, err := sessionMgr.StartSession(1, "profile-1", 42, playback.PlayTranscode, true)
			if err != nil {
				t.Fatalf("start live session: %v", err)
			}
			outDir := filepath.Join(transcodeRoot, live.ID)
			if err := os.MkdirAll(outDir, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = os.Chmod(outDir, 0o700)
				handler.tm.CloseTranscodeSession(live.ID, "")
			})

			opts := playback.TranscodeOpts{
				FFmpegPath:             ffmpegPath,
				InputPath:              mediaPath,
				OutputDir:              outDir,
				SessionID:              live.ID,
				SourceVideoCodec:       "h264",
				SourceVideoProfile:     "High 10",
				SourceVideoBitDepth:    10,
				SourceVideoProgressive: true,
				SourceVideoWidth:       720,
				SourceVideoHeight:      576,
				SourceVideoAspectRatio: "16:9",
				TargetCodecVideo:       "h264",
				TargetCodecAudio:       "aac",
				TargetResolution:       "480p",
				TargetBitrateKbps:      2000,
				SegmentDuration:        2,
				TotalDuration:          0, // unknown duration uses real on-disk manifest
				StartSegmentNumber:     3,
				HWAccel:                "videotoolbox",
			}

			ts, err := playback.StartTranscode(context.Background(), opts)
			if err != nil {
				t.Fatalf("StartTranscode() error: %v", err)
			}
			<-ts.Done()
			if err := os.WriteFile(filepath.Join(outDir, "seg_00004.ts"), []byte("stale-no-sar"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(ffprobePath, []byte(ffprobeScript), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(outDir, mode.perm); err != nil {
				t.Fatalf("chmod %o: %v", mode.perm, err)
			}
			handler.tm.RegisterTranscodeSession(live.ID, ts)

			if err := ts.Restart(context.Background(), 20.0, 10); !errors.Is(err, playback.ErrTranscodeCleanupFailed) {
				t.Fatalf("Restart(10) under %o = %v, want ErrTranscodeCleanupFailed", mode.perm, err)
			}

			// Production exit monitor runs past its 2s delay and must preserve
			// the pending-cleanup session instead of dropping it to card start 3.
			synctest.Test(t, func(t *testing.T) {
				handler.tm.MonitorLocalTranscodeExit(live.ID, ts)
				time.Sleep(3 * time.Second) //nolint:forbidigo // synctest advances virtual time past the monitor's two-second delay
				synctest.Wait()
			})
			if got := handler.tm.GetTranscodeSession(live.ID); got != ts {
				t.Fatalf("MonitorLocalTranscodeExit dropped pending-cleanup session under %o", mode.perm)
			}

			if err := os.Chmod(outDir, 0o700); err != nil {
				t.Fatalf("restore chmod 0700: %v", err)
			}
			card := playback.NewRecipeCard(1, "profile-1", 42, "", opts)
			token := handler.signSessionToken(card, false)
			rec := httptest.NewRecorder()
			handler.HandleGetTranscodeManifest(rec, playbackTestRequest(http.MethodGet,
				"/api/v2/playback/transcode/"+live.ID+"/master.m3u8?st="+token,
				nil, map[string]string{"session_id": live.ID}))
			if rec.Code != http.StatusOK {
				t.Fatalf("delayed manifest recovery status under %o = %d body=%s, want 200", mode.perm, rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			if !strings.Contains(body, "seg_00010.ts") || strings.Contains(body, "seg_00003.ts") {
				t.Fatalf("delayed manifest body = %q, want seg_00010.ts (not card start seg_00003.ts)", body)
			}
			if _, statErr := os.Stat(filepath.Join(outDir, "seg_00004.ts")); !os.IsNotExist(statErr) {
				t.Fatalf("stale seg_00004.ts survived delayed manifest recovery, stat err = %v", statErr)
			}
		})
	}

	t.Run("abandoned_pending_cleanup_expires_via_session_manager", func(t *testing.T) {
		binDir := t.TempDir()
		ffmpegPath := filepath.Join(binDir, "ffmpeg")
		ffprobePath := filepath.Join(binDir, "ffprobe")
		ffprobeScript := "#!/bin/sh\nprintf '{\"streams\":[{\"width\":720,\"height\":576}],\"frames\":[{}]}\\n'\n"
		ffmpegScript := "#!/bin/sh\n" +
			"for arg in \"$@\"; do\n" +
			"  case \"$arg\" in\n" +
			"    -h) exit 0;;\n" +
			"    -hwaccels) printf 'Hardware acceleration methods:\\nvideotoolbox\\n'; exit 0;;\n" +
			"    -encoders) printf ' V..... h264_videotoolbox\\n V..... libx264\\n'; exit 0;;\n" +
			"    -filters) printf ' ... scale V->V\\n'; exit 0;;\n" +
			"    null) printf 'Output #0, null, to pipe:\\n  Stream #0:0: Video: wrapped_avframe, yuv420p10le(progressive), 600x480 [SAR 64:45 DAR 16:9], q=2-31\\n' >&2; exit 0;;\n" +
			"  esac\n" +
			"done\n" +
			"exit 0\n"
		if err := os.WriteFile(ffmpegPath, []byte(ffmpegScript), 0o755); err != nil {
			t.Fatal(err)
		}
		mediaPath := filepath.Join(t.TempDir(), "high10.mkv")
		if err := os.WriteFile(mediaPath, []byte("fixture"), 0o644); err != nil {
			t.Fatal(err)
		}

		transcodeRoot := t.TempDir()
		sessionMgr := playback.NewSessionManager(0, 0)
		handler := newKeyedPlaybackHandler(sessionMgr)
		handler.PlaybackConfig = playbackTestConfig(ffmpegPath, transcodeRoot)

		abandoned, err := sessionMgr.StartSession(1, "profile-1", 42, playback.PlayTranscode, true)
		if err != nil {
			t.Fatalf("start session: %v", err)
		}
		outDir := filepath.Join(transcodeRoot, abandoned.ID)
		if err := os.MkdirAll(outDir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(outDir, 0o700)
			handler.tm.CloseTranscodeSession(abandoned.ID, "")
		})

		opts := playback.TranscodeOpts{
			FFmpegPath:             ffmpegPath,
			InputPath:              mediaPath,
			OutputDir:              outDir,
			SessionID:              abandoned.ID,
			SourceVideoCodec:       "h264",
			SourceVideoProfile:     "High 10",
			SourceVideoBitDepth:    10,
			SourceVideoProgressive: true,
			SourceVideoWidth:       720,
			SourceVideoHeight:      576,
			SourceVideoAspectRatio: "16:9",
			TargetCodecVideo:       "h264",
			TargetCodecAudio:       "aac",
			TargetResolution:       "480p",
			TargetBitrateKbps:      2000,
			SegmentDuration:        2,
			TotalDuration:          40000,
			StartSegmentNumber:     3,
			HWAccel:                "videotoolbox",
		}
		ts, err := playback.StartTranscode(context.Background(), opts)
		if err != nil {
			t.Fatalf("StartTranscode() error: %v", err)
		}
		<-ts.Done()
		if err := os.WriteFile(filepath.Join(outDir, "seg_00004.ts"), []byte("stale-no-sar"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ffprobePath, []byte(ffprobeScript), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(outDir, 0o500); err != nil {
			t.Fatalf("chmod 0500: %v", err)
		}
		handler.tm.RegisterTranscodeSession(abandoned.ID, ts)

		if err := ts.Restart(context.Background(), 20.0, 10); !errors.Is(err, playback.ErrTranscodeCleanupFailed) {
			t.Fatalf("Restart(10) under 0500 = %v, want ErrTranscodeCleanupFailed", err)
		}
		if !ts.NeedsCleanupRecovery() {
			t.Fatal("NeedsCleanupRecovery() = false before session expiration")
		}

		sessionMgr.CleanExpired(0)
		deadline := time.Now().Add(2 * time.Second)
		for handler.tm.GetTranscodeSession(abandoned.ID) != nil {
			if time.Now().After(deadline) {
				t.Fatal("expired native session did not close pending-cleanup transcode")
			}
			waitTimer := time.NewTimer(10 * time.Millisecond)
			<-waitTimer.C
			waitTimer.Stop()
		}
	})
}

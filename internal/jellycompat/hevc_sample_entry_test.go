package jellycompat

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
)

func ordinaryHEVCTrack() models.VideoTrack {
	return models.VideoTrack{
		Codec: "hevc", Profile: "Main 10", Level: 120, Width: 1920, Height: 1080, BitDepth: 10,
		VideoRange: "SDR", VideoRangeType: "SDR",
	}
}

// negotiateHEVC runs PlaybackInfo for a track in MKV with two E-AC-3 tracks
// and returns the stored session and the TranscodingUrl. The client takes HEVC in HLS containers only,
// with audioCodec audio and the given HEVC codec-profile conditions.
func negotiateHEVC(t *testing.T, track models.VideoTrack, container, audioCodec string, conditions ...map[string]any) (*PlaybackHandler, PlaybackSession, string) {
	t.Helper()
	handler, routeID := newDVStripHandlerWithTrack(t, true, track)
	version := &handler.content.(*stubContentService).detail.Versions[0]
	version.AudioTracks = append(version.AudioTracks, models.AudioTrack{Codec: "eac3", Channels: 6})
	body, err := json.Marshal(map[string]any{"DeviceProfile": map[string]any{
		"MaxStreamingBitrate": 40_000_000,
		"DirectPlayProfiles":  []map[string]any{{"Type": "Video", "Container": "mp4", "VideoCodec": "h264,hevc", "AudioCodec": "aac,eac3"}},
		"TranscodingProfiles": []map[string]any{{"Type": "Video", "Protocol": "hls", "Container": container, "VideoCodec": "hevc", "AudioCodec": audioCodec}},
		"CodecProfiles":       []map[string]any{{"Type": "Video", "Codec": "hevc", "Conditions": conditions}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	recorder := servePlaybackInfo(handler, routeID, string(body))
	var response playbackInfoResponseDTO
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil || recorder.Code != http.StatusOK {
		t.Fatalf("PlaybackInfo = %d, %v: %s", recorder.Code, err, recorder.Body.String())
	}
	stored, ok := handler.playbackStore.Get(response.PlaySessionID)
	if !ok || len(response.MediaSources) == 0 {
		return handler, PlaybackSession{}, ""
	}
	return handler, *stored, response.MediaSources[0].TranscodingURL
}

func requireVideoTag(value string) map[string]any {
	return map[string]any{"Condition": "EqualsAny", "Property": "VideoCodecTag", "Value": value, "IsRequired": true}
}

// Apple players require VideoCodecTag hvc1|dvh1 for HEVC. An ordinary HEVC
// copy is offered to them and written as hvc1 (#7119). Other clients keep the
// entry they had, because FFmpeg drops in-band parameter sets under hvc1.
func TestPlaybackInfoHEVCSampleEntry(t *testing.T) {
	const apple = "hvc1|dvh1"
	profile7, profile8 := dvStripProfile8Track(), dvStripProfile8Track()
	profile7.DVProfile, profile7.DVBLCompatID, profile7.VideoRangeType = 7, 6, "DOVIWithEL"
	for _, tc := range []struct {
		name       string
		track      models.VideoTrack
		container  string
		audioCodec string
		conditions []map[string]any
		wantRoute  bool
		wantEntry  string
		wantFilter string
	}{
		{name: "hvc1 required, audio copied", track: ordinaryHEVCTrack(), container: "mp4", audioCodec: "eac3", conditions: []map[string]any{requireVideoTag(apple)}, wantRoute: true, wantEntry: "hvc1"},
		{name: "hvc1 required, audio encoded", track: ordinaryHEVCTrack(), container: "mp4", audioCodec: "aac", conditions: []map[string]any{requireVideoTag(apple)}, wantRoute: true, wantEntry: "hvc1"},
		{name: "no tag condition", track: ordinaryHEVCTrack(), container: "mp4", audioCodec: "eac3", wantRoute: true},
		{name: "another tag required", track: ordinaryHEVCTrack(), container: "mp4", audioCodec: "eac3", conditions: []map[string]any{requireVideoTag("dvh1")}},
		{name: "hvc1 required in MPEG-TS", track: ordinaryHEVCTrack(), container: "ts", audioCodec: "eac3", conditions: []map[string]any{requireVideoTag(apple)}},
		{name: "Dolby Vision 8 keeps dvh1", track: profile8, container: "mp4", audioCodec: "eac3", conditions: []map[string]any{requireVideoTag(apple)}, wantRoute: true, wantEntry: "dvh1"},
		{name: "Dolby Vision 7 is stripped", track: profile7, container: "mp4", audioCodec: "eac3", conditions: []map[string]any{requireVideoTag(apple)}, wantRoute: true, wantEntry: "hvc1", wantFilter: playback.DV7ToHDR10BitstreamFilter},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, stored, url := negotiateHEVC(t, tc.track, tc.container, tc.audioCodec, tc.conditions...)
			if (url != "") != tc.wantRoute {
				t.Fatalf("TranscodingUrl = %q, want one = %t", url, tc.wantRoute)
			}
			if !tc.wantRoute {
				return
			}
			// Servers that predate the hvc1 copy have no handler for its route.
			if hvc1Copy := tc.wantEntry == "hvc1" && tc.wantFilter == ""; strings.Contains(url, "/remux-hvc1-v1/master.m3u8") != hvc1Copy {
				t.Fatalf("TranscodingUrl = %q, want the remux-hvc1-v1 route = %t", url, hvc1Copy)
			}
			source := stored.MediaSources[0]
			entry, filter := compatCopyVideoRecipe(source, tc.track.DVProfile)
			if !compatHLSCopiesVideo(source) || entry != tc.wantEntry || filter != tc.wantFilter {
				t.Fatalf("copies video = %t, sample entry %q, filter %q; want a copy with %q, %q",
					compatHLSCopiesVideo(source), entry, filter, tc.wantEntry, tc.wantFilter)
			}
			if !source.TranscodeAudio && !slices.Equal(source.HLSRemuxAudioStreamIndexes, []int{1, 2}) {
				t.Fatalf("switchable audio streams = %v, want both", source.HLSRemuxAudioStreamIndexes)
			}
		})
	}
}

// An hvc1 play keeps its entry on this server and on a transcode node, also
// when it restarts over a card without the entry, as an older server writes.
func TestHEVCSampleEntryReachesEveryStart(t *testing.T) {
	start := func(t *testing.T, nodeURL string) (*PlaybackHandler, *PlaybackSession, PlaybackMediaSource) {
		t.Helper()
		inputPath := filepath.Join(t.TempDir(), "movie.mkv")
		if err := os.WriteFile(inputPath, []byte("video"), 0o600); err != nil {
			t.Fatal(err)
		}
		handler, play, url := negotiateHEVC(t, ordinaryHEVCTrack(), "mp4", "eac3", requireVideoTag("hvc1|dvh1"))
		if url == "" {
			t.Fatal("no HLS route offered")
		}
		// The durable store keeps a session as JSON.
		document, err := json.Marshal(play.MediaSources[0])
		if err != nil {
			t.Fatal(err)
		}
		var source PlaybackMediaSource
		if err := json.Unmarshal(document, &source); err != nil {
			t.Fatal(err)
		}
		card := playback.NewRecipeCard(7, "profile-1", source.FileID, nodeURL, playback.TranscodeOpts{
			SessionID: "upstream-1", InputPath: inputPath, TargetCodecVideo: compatCopyCodec, TargetCodecAudio: compatCopyCodec,
			CopyAudioCodec: "eac3", SegmentDuration: compatSegmentDuration, RequireAudioTrack: compatRequiresAudioTrack(source),
		})
		handler.sessionMgr = &testCompatSessionManager{sessions: map[string]*playback.Session{
			"upstream-1": {ID: "upstream-1", UserID: 7, ProfileID: "profile-1", MediaFileID: source.FileID, PlayMethod: playback.PlayTranscode, TranscodeNodeURL: nodeURL},
		}}
		handler.fileResolver = testCompatFileResolver{file: &models.MediaFile{
			ID: source.FileID, FilePath: inputPath, CodecVideo: "hevc", VideoTracks: source.Version.VideoTracks, AudioTracks: source.Version.AudioTracks,
		}}
		handler.JWTSecret, handler.NodeKeys = "secret", nodeauthtest.SameKey("secret")
		handler.TranscodeDir, handler.FFmpegPath, handler.HWAccel = t.TempDir(), writeCompatTestFFmpeg(t), playback.HWAccelNone
		handler.tm = keyedTranscodeManager()
		play.UpstreamSessionID, play.UpstreamPlayMethod, play.TranscodeStarted = "upstream-1", "transcode", true
		play.MediaSources, play.Recipe = []PlaybackMediaSource{source}, &card
		handler.playbackStore.Put(play)
		stored, _ := handler.playbackStore.Get(play.ID)
		return handler, stored, source
	}

	t.Run("this server", func(t *testing.T) {
		handler, play, source := start(t, "")
		session, err := handler.ensureTranscodeSession(t.Context(), play.ID, "upstream-1", source)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = session.Close() })
		if entry := session.Opts().VideoSampleEntry; entry != playback.VideoSampleEntryHVC1 {
			t.Fatalf("sample entry = %q, want hvc1", entry)
		}
	})
	t.Run("transcode node", func(t *testing.T) {
		var started transcodenode.TranscodeStartRequest
		node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := json.NewDecoder(r.Body).Decode(&started); err != nil {
				t.Errorf("decode %s %s: %v", r.Method, r.URL.Path, err)
			}
			writeJSON(w, http.StatusAccepted, transcodenode.TranscodeStartResponse{
				SessionID: started.SessionID, Status: "started", RequireAudioTrack: started.RequireAudioTrack,
				CopyFMP4RecipeVersion: started.CopyFMP4RecipeVersion, CopyAudioCodec: started.CopyAudioCodec,
				ThrottleSeconds: started.ThrottleSeconds,
			})
		}))
		defer node.Close()
		handler, play, source := start(t, node.URL)
		if restarted, err := handler.restartCompatTranscodeForAudioSelection(t.Context(), play, source, 0); err != nil || !restarted {
			t.Fatalf("node restart = %t, %v; want restarted", restarted, err)
		}
		if started.VideoSampleEntry != playback.VideoSampleEntryHVC1 {
			t.Fatalf("sample entry = %q, want hvc1", started.VideoSampleEntry)
		}
	})
}

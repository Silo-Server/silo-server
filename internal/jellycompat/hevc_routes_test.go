package jellycompat

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
)

func TestHEVCHLSRoutesEnforceNegotiatedRecipe(t *testing.T) {
	cfg, err := config.LoadFromDB(map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name     string
		codec    string
		channels int
		remux    bool
		hvc1     bool
		prefix   string
	}{
		{name: "legacy route rejects HEVC stereo", codec: "hevc", channels: 2},
		{name: "HEVC route rejects H264", codec: "h264", channels: 2, prefix: "/hevc-v1"},
		{name: "HEVC route rejects video copy", codec: "hevc", channels: 2, remux: true, prefix: "/hevc-v1"},
		{name: "remux-v1 rejects an hvc1 copy", channels: 2, remux: true, hvc1: true, prefix: "/remux-v1"},
		{name: "hvc1 route rejects another copy", channels: 2, remux: true, prefix: "/remux-hvc1-v1"},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := testCompatSource(NewResourceIDCodec(), testCompatVersion())
			source.ID = "source"
			source.TargetVideoCodec = test.codec
			source.HLSRemux, source.HLSRemuxHVC1 = test.remux, test.hvc1
			for i := range source.Version.AudioTracks {
				source.Version.AudioTracks[i].Channels = test.channels
			}
			store := NewPlaybackSessionStore(time.Hour, nil)
			store.Put(PlaybackSession{
				ID: "play", CompatToken: "token", RouteItemID: "item", UpstreamSessionID: "upstream",
				MediaSources: []PlaybackMediaSource{source},
			})
			sessions := NewSessionStore(time.Hour, nil)
			if err := sessions.Put(Session{Token: "token", StreamAppUserID: 1}); err != nil {
				t.Fatal(err)
			}
			router := NewRouter(Dependencies{Config: cfg, SessionStore: sessions, PlaybackStore: store})
			for _, suffix := range []string{"/master.m3u8", "/hls/play/stream.m3u8", "/hls/play/init.mp4", "/hls/play/seg_00001.m4s"} {
				req := httptest.NewRequest(http.MethodGet, "/Videos/item"+test.prefix+suffix+"?PlaySessionId=play&MediaSourceId=source", nil)
				req.Header.Set("X-Emby-Token", "token")
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if rec.Code != http.StatusNotFound {
					t.Fatalf("%s status = %d, want 404 before starting playback: %s", suffix, rec.Code, rec.Body.String())
				}
			}
			stored, _ := store.Get("play")
			if stored == nil || stored.TranscodeStarted || stored.Recipe != nil || stored.UpstreamSessionID != "upstream" {
				t.Fatalf("mismatched route changed the session: %+v", stored)
			}
		})
	}
}

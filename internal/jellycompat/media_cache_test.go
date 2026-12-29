package jellycompat

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
)

type mediaCacheReaderFromRecorder struct {
	*httptest.ResponseRecorder
	readFromCalled bool
}

func (r *mediaCacheReaderFromRecorder) ReadFrom(src io.Reader) (int64, error) {
	r.readFromCalled = true
	return io.Copy(r.ResponseRecorder, src)
}

type mediaCacheTestFixture struct {
	router   http.Handler
	itemID   string
	sourceID string
	subIndex int
}

func newMediaCacheTestFixture(t *testing.T) *mediaCacheTestFixture {
	t.Helper()
	cfg, err := config.LoadFromDB(map[string]string{})
	if err != nil {
		t.Fatalf("LoadFromDB: %v", err)
	}
	dir := t.TempDir()
	mediaPath := filepath.Join(dir, "movie.mkv")
	if err := os.WriteFile(mediaPath, bytes.Repeat([]byte("media-bytes-"), 256), 0o600); err != nil {
		t.Fatal(err)
	}
	subPath := filepath.Join(dir, "movie.en.vtt")
	if err := os.WriteFile(subPath, []byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nHello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	remoteNode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/transcode/upstream-hls/master.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Header().Set("Cache-Control", "no-store, no-transform, max-age=0")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\nseg_00000.ts\n#EXT-X-ENDLIST\n")
		case "/transcode/upstream-hls/segment/seg_00000.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			w.Header().Set("Cache-Control", "no-store, max-age=0")
			_, _ = io.WriteString(w, "ts-segment-bytes")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(remoteNode.Close)

	sessions := NewSessionStore(time.Hour, nil)
	for _, token := range []string{"token-1", "token-hls"} {
		if err := sessions.Put(Session{Token: token, StreamAppUserID: 1, ProfileID: "profile-1"}); err != nil {
			t.Fatal(err)
		}
	}
	codec := NewResourceIDCodec()
	itemID := codec.EncodeStringID(EncodedIDItem, "movie-1")
	sourceID := codec.EncodeIntID(EncodedIDMediaSource, 42)
	codec.SetMediaSourceOwnerLookup(mediaSourceOwners{42: "movie-1"})

	version := catalog.FileVersion{
		FileID: 42, FilePath: mediaPath, Container: "mkv", Duration: 120, Bitrate: 2000, Resolution: "1080p",
		VideoTracks: []models.VideoTrack{{Codec: "h264", Width: 1920, Height: 1080}},
		AudioTracks: []models.AudioTrack{{Codec: "aac", Channels: 2}},
	}
	mediaFile := &models.MediaFile{
		ID: 42, ContentID: "movie-1", FilePath: mediaPath, Resolution: "1080p",
		VideoTracks:       []models.VideoTrack{{Codec: "h264"}},
		AudioTracks:       []models.AudioTrack{{Codec: "aac", Channels: 2}},
		ExternalSubtitles: []models.ExternalSubtitle{{Path: subPath, Format: "vtt", Language: "en"}},
	}
	source := PlaybackMediaSource{
		ID: sourceID, FileID: 42, SupportsDirectPlay: true, SupportsTranscoding: true, Version: version,
	}
	card := playback.NewRecipeCard(1, "profile-1", 42, mediaPath, playback.TranscodeOpts{
		SessionID: "upstream-hls", SegmentDuration: 6,
	})
	card.TranscodeNodeURL = remoteNode.URL

	playbackStore := NewPlaybackSessionStore(time.Hour, nil)
	playbackStore.Put(PlaybackSession{
		ID: "play-hls", CompatToken: "token-hls", ItemID: "movie-1", RouteItemID: itemID,
		UpstreamSessionID: "upstream-hls", UpstreamPlayMethod: "transcode",
		MediaSources: []PlaybackMediaSource{source}, Recipe: &card,
		RoutingAssignment: &playback.NodeRoutingAssignment{
			Workload: string(noderouting.WorkloadVideoTranscode), Execution: string(noderouting.ExecutionTranscode),
			ExecutionNodeURL: remoteNode.URL, Egress: string(noderouting.EgressAPI),
		},
	})
	router := NewRouter(Dependencies{
		Config:         cfg,
		SessionStore:   sessions,
		PlaybackStore:  playbackStore,
		SessionMgr:     &testCompatSessionManager{},
		ContentService: &stubContentService{detail: &upstreamItemDetail{ContentID: "movie-1", Type: "movie", Versions: []catalog.FileVersion{version}}},
		FileResolver:   testCompatFileResolver{file: mediaFile},
		Downloads:      newTestDownloadService(true, true, mediaFile),
		IDCodec:        codec,
		NodeKeys:       nodeauthtest.SameKey("secret"),
		Trickplay:      &countingConditionalTrickplay{data: []byte("jpeg-sheet"), etag: `"sheet-1"`},
	})
	return &mediaCacheTestFixture{
		router: router, itemID: itemID, sourceID: sourceID, subIndex: externalSubtitleRouteIndex(mediaFile, 0),
	}
}

func (f *mediaCacheTestFixture) do(method, path string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("Origin", "https://app.example")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	return rec
}

func assertCompatMediaNoStoreHeaders(t *testing.T, header http.Header, wantCacheControl string, extraVary ...string) {
	t.Helper()
	if got := header.Values("Cache-Control"); len(got) != 1 || got[0] != wantCacheControl {
		t.Errorf("Cache-Control = %q, want [%q]", got, wantCacheControl)
	}
	if got := header.Get("CDN-Cache-Control"); got != "no-store" {
		t.Errorf("CDN-Cache-Control = %q, want no-store", got)
	}
	if got := header.Get("Surrogate-Control"); got != "no-store" {
		t.Errorf("Surrogate-Control = %q, want no-store", got)
	}
	vary := varyFields(header)
	wantVary := append([]string{
		"origin",
		"authorization",
		"x-emby-authorization",
		"x-emby-token",
		"x-mediabrowser-token",
	}, extraVary...)
	for _, field := range wantVary {
		if !vary[field] {
			t.Errorf("Vary = %q, want it to include %q", header.Values("Vary"), field)
		}
	}
}

// TestCompatMediaRoutesPrivateCacheControl verifies that every authorized
// Jellyfin media response forbids shared-cache storage and varies on all
// Jellyfin auth headers while keeping CORS Origin, Accept-Encoding, HLS
// no-transform, trickplay private revalidation, and kernel sendfile intact.
func TestCompatMediaRoutesPrivateCacheControl(t *testing.T) {
	fx := newMediaCacheTestFixture(t)
	tokenHeaders := map[string]string{"X-Emby-Token": "token-1"}

	t.Run("direct play GET preserves private no-store and ReaderFrom", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/Videos/"+fx.itemID+"/stream.mkv?Static=true&MediaSourceId="+fx.sourceID, nil)
		req.Header.Set("Origin", "https://app.example")
		req.Header.Set("X-Emby-Token", "token-1")
		rec := &mediaCacheReaderFromRecorder{ResponseRecorder: httptest.NewRecorder()}
		fx.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		assertCompatMediaNoStoreHeaders(t, rec.Header(), "private, no-store")
		if !rec.readFromCalled {
			t.Error("media cache middleware broke io.ReaderFrom sendfile forwarding")
		}
	})

	cases := []struct {
		name, method, path, wantCC, wantBody string
		headers                              map[string]string
		wantCode                             int
		extraVary                            []string
	}{
		{"direct play HEAD", http.MethodHead, "/Videos/" + fx.itemID + "/stream.mkv?Static=true&MediaSourceId=" + fx.sourceID, "private, no-store", "", tokenHeaders, http.StatusOK, nil},
		{"direct play byte-range 206", http.MethodGet, "/Videos/" + fx.itemID + "/stream.mkv?Static=true&MediaSourceId=" + fx.sourceID, "private, no-store", "", map[string]string{"Authorization": `MediaBrowser Token="token-1"`, "Range": "bytes=0-15"}, http.StatusPartialContent, nil},
		{"unauthenticated direct play 401", http.MethodGet, "/Videos/" + fx.itemID + "/stream.mkv?Static=true&MediaSourceId=" + fx.sourceID, "private, no-store", "", nil, http.StatusUnauthorized, nil},
		{"download", http.MethodGet, "/Items/" + fx.itemID + "/Download", "private, no-store", "", tokenHeaders, http.StatusOK, nil},
		{"HLS master HEAD", http.MethodHead, "/Videos/" + fx.itemID + "/master.m3u8?PlaySessionId=play-hls&MediaSourceId=" + fx.sourceID, "private, no-store, no-transform", "", nil, http.StatusOK, []string{"accept-encoding"}},
		{"HLS variant playlist", http.MethodGet, "/Videos/" + fx.itemID + "/hls/play-hls/stream.m3u8?PlaySessionId=play-hls&MediaSourceId=" + fx.sourceID, "private, no-store, no-transform", "", map[string]string{"Accept-Encoding": "gzip"}, http.StatusOK, []string{"accept-encoding"}},
		{"relayed HLS segment", http.MethodGet, "/Videos/" + fx.itemID + "/hls/play-hls/seg_00000.ts?PlaySessionId=play-hls&MediaSourceId=" + fx.sourceID, "private, no-store", "ts-segment-bytes", nil, http.StatusOK, nil},
		{"external subtitle keeps private no-cache", http.MethodGet, "/Videos/" + fx.itemID + "/" + fx.sourceID + "/Subtitles/" + strconv.Itoa(fx.subIndex) + "/stream.vtt?PlaySessionId=play-hls", "private, no-cache", "Hello", nil, http.StatusOK, nil},
		{"trickplay sheet keeps private no-cache", http.MethodGet, "/Videos/" + fx.itemID + "/Trickplay/300/0.jpg?MediaSourceId=" + fx.sourceID, "private, no-cache", "", tokenHeaders, http.StatusOK, nil},
		{"bitrate probe", http.MethodGet, "/Playback/BitrateTest?Size=32", "private, no-store", "", tokenHeaders, http.StatusOK, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := fx.do(tc.method, tc.path, tc.headers)
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, tc.wantCode, rec.Body.String())
			}
			if tc.wantBody != "" && !strings.Contains(rec.Body.String(), tc.wantBody) {
				t.Fatalf("body = %q, want substring %q", rec.Body.String(), tc.wantBody)
			}
			assertCompatMediaNoStoreHeaders(t, rec.Header(), tc.wantCC, tc.extraVary...)
		})
	}

	t.Run("public system info stays unaffected", func(t *testing.T) {
		rec := fx.do(http.MethodGet, "/System/Info/Public", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("public info = %d", rec.Code)
		}
		if got := rec.Header().Get("CDN-Cache-Control"); got != "" {
			t.Errorf("public route got unexpected CDN-Cache-Control = %q", got)
		}
		if varyFields(rec.Header())["x-emby-token"] {
			t.Errorf("public route Vary unexpectedly named X-Emby-Token: %q", rec.Header().Values("Vary"))
		}
	})
}

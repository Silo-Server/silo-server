package abs

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

func TestABSPlayTranscodesWhatTheClientCannotPlay(t *testing.T) {
	files := []*models.MediaFile{{ID: 1, FilePath: "/books/opus/part1.opus", Duration: 9, CodecAudio: "opus"}}
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{"every file supported", `{"supportedMimeTypes":["audio/ogg"]}`, false},
		{"opus is audio/ogg, not audio/opus", `{"supportedMimeTypes":["audio/opus","audio/mpeg","audio/mp4"]}`, true},
		{"no supportedMimeTypes", `{}`, true},
		{"supportedMimeTypes not an array", `{"supportedMimeTypes":"audio/ogg"}`, true},
		{"empty supportedMimeTypes", `{"supportedMimeTypes":[]}`, true},
		{"forceTranscode", `{"supportedMimeTypes":["audio/ogg"],"forceTranscode":true}`, true},
		{"forceDirectPlay wins", `{"forceDirectPlay":true,"forceTranscode":true}`, false},
		{"flags read as JavaScript truthiness", `{"supportedMimeTypes":["audio/ogg"],"forceTranscode":"yes"}`, true},
		{"false-like flags", `{"supportedMimeTypes":["audio/ogg"],"forceTranscode":0,"forceDirectPlay":""}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var opts absPlayOptions
			if err := json.Unmarshal([]byte(tc.body), &opts); err != nil {
				t.Fatal(err)
			}
			if got := absPlayTranscodes(opts, files); got != tc.want {
				t.Fatalf("transcodes = %v, want %v", got, tc.want)
			}
		})
	}
}

// A /play the client cannot play directly answers Audiobookshelf's
// transcode session: playMethod 2 and one HLS track for the whole book, whose
// transcode starts where the client resumes.
func TestABSPlayAnswersAnHLSSession(t *testing.T) {
	fx := newHLSFixture(t, &fakeProgressStore{row: &ProgressRow{CurrentSeconds: 95}}, 900, 600)

	session := fx.play(t, `{"supportedMimeTypes":["audio/mpeg","audio/mp4"],"mediaPlayer":"AVPlayer"}`)
	sid, _ := session["id"].(string)
	if session["playMethod"] != float64(PlayMethodTranscode) {
		t.Fatalf("playMethod = %v, want 2", session["playMethod"])
	}
	tracks, _ := json.Marshal(session["audioTracks"])
	want := `[{"codec":null,"contentUrl":"/hls/` + sid + `/output.m3u8","duration":1500,"index":1,"metadata":null,` +
		`"mimeType":"application/vnd.apple.mpegurl","startOffset":0,"title":"The Opus Book"}]`
	if string(tracks) != want {
		t.Fatalf("audioTracks = %s\nwant          %s", tracks, want)
	}
	started := fx.startedOpts()
	if len(started) != 1 {
		t.Fatalf("%d transcodes started, want 1", len(started))
	}
	// Audiobookshelf starts 30 s before the position, on a segment boundary.
	if got := started[0]; got.StartSegmentNumber != 10 || got.SeekSeconds != 60 || len(got.AudiobookFiles) != 2 ||
		got.AudiobookFiles[1] != (playback.AudiobookFile{MediaFileID: 2, Path: "/books/opus/part2.opus", Duration: 600}) {
		t.Fatalf("transcode = %+v", got)
	}

	direct := fx.play(t, `{"supportedMimeTypes":["audio/ogg"]}`)
	if direct["playMethod"] != float64(PlayMethodDirectPlay) {
		t.Fatalf("playMethod = %v, want 0", direct["playMethod"])
	}
	if tracks, _ := direct["audioTracks"].([]any); len(tracks) != 2 {
		t.Fatalf("direct play has %d tracks, want one per file", len(tracks))
	}
	if len(fx.startedOpts()) != 1 {
		t.Fatal("a direct-play session started a transcode")
	}
}

// The /hls routes take no token, as on Audiobookshelf: the id of a
// transcoded session that is still open opens its playlist and segments, and
// nothing else does.
func TestABSHLSRoutesServeOnlyOpenTranscodedSessions(t *testing.T) {
	fx := newHLSFixture(t, nil, 9, 6)
	sid, _ := fx.play(t, `{"supportedMimeTypes":["audio/mpeg"]}`)["id"].(string)
	directSID, _ := fx.play(t, `{"supportedMimeTypes":["audio/ogg"]}`)["id"].(string)

	playlist := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-ALLOW-CACHE:NO\n#EXT-X-TARGETDURATION:6\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n" +
		"#EXTINF:6,\noutput-0.ts\n#EXTINF:6,\noutput-1.ts\n#EXTINF:3,\noutput-2.ts\n#EXT-X-ENDLIST"
	for _, prefix := range []string{"", "/abs"} {
		status, header, body := fx.get(t, prefix+"/hls/"+sid+"/output.m3u8")
		if status != http.StatusOK || header.Get("Content-Type") != "application/vnd.apple.mpegurl" || body != playlist {
			t.Fatalf("GET %s playlist = %d %q\n%s", prefix, status, header.Get("Content-Type"), body)
		}
	}
	segment := filepath.Join(fx.transcodeDir, sid, "seg_00001.ts")
	if err := os.WriteFile(segment, []byte("segment one"), 0o600); err != nil {
		t.Fatal(err)
	}
	if status, header, body := fx.get(t, "/hls/"+sid+"/output-1.ts"); status != http.StatusOK ||
		header.Get("Content-Type") != "video/mp2t" || body != "segment one" {
		t.Fatalf("segment = %d %q %q", status, header.Get("Content-Type"), body)
	}

	for path, want := range map[string]int{
		"/hls/" + sid + "/output-3.ts":        http.StatusNotFound, // past the playlist
		"/hls/" + sid + "/output-01.ts":       http.StatusNotFound, // not a name the playlist lists
		"/hls/" + sid + "/final-output.m3u8":  http.StatusNotFound,
		"/hls/" + sid + "/audiobook.ffconcat": http.StatusBadRequest,
		"/hls/" + directSID + "/output.m3u8":  http.StatusNotFound,
		"/hls/" + directSID + "/output-1.ts":  http.StatusNotFound,
		"/hls/not-a-session/output.m3u8":      http.StatusNotFound,
	} {
		if status, _, _ := fx.get(t, path); status != want {
			t.Errorf("GET %s = %d, want %d", path, status, want)
		}
	}

	// Closing the session, on any server, ends the stream and, at the next
	// sweep, this server's transcode.
	if _, err := fx.store.ClosePlaybackSession(t.Context(), sid, nil); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := fx.get(t, "/hls/"+sid+"/output.m3u8"); status != http.StatusNotFound {
		t.Fatalf("closed session playlist = %d, want 404", status)
	}
	fx.h.hls.reap(t.Context(), fx.store, time.Now())
	if fx.h.hls.tm.GetTranscodeSession(sid) != nil {
		t.Fatal("the sweep kept the transcode of a closed session")
	}
	if _, err := os.Stat(segment); !os.IsNotExist(err) {
		t.Fatalf("closed session's segments remain: %v", err)
	}
}

// A transcode nothing has asked for in hlsIdleTimeout ends even while its
// session is open; the session's next request starts another.
func TestABSHLSSweepEndsIdleTranscodes(t *testing.T) {
	fx := newHLSFixture(t, nil, 9, 6)
	sid, _ := fx.play(t, `{"supportedMimeTypes":["audio/mpeg"]}`)["id"].(string)
	fx.h.hls.reap(t.Context(), fx.store, time.Now())
	if fx.h.hls.tm.GetTranscodeSession(sid) == nil {
		t.Fatal("the sweep ended a transcode in use")
	}
	fx.h.hls.reap(t.Context(), fx.store, time.Now().Add(hlsIdleTimeout))
	if fx.h.hls.tm.GetTranscodeSession(sid) != nil {
		t.Fatal("the sweep kept an idle transcode")
	}
	if status, _, _ := fx.get(t, "/hls/"+sid+"/output.m3u8"); status != http.StatusOK || fx.h.hls.tm.GetTranscodeSession(sid) == nil {
		t.Fatalf("the open session's playlist = %d and started no transcode", status)
	}
}

// fetchPlaylist asks for a session's playlist with the given header pairs,
// without Go's transport asking for gzip or decoding the answer.
func (fx *hlsFixture) fetchPlaylist(t *testing.T, sid, method string, header ...string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, fx.server.URL+"/hls/"+sid+"/output.m3u8", nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := (&http.Client{Transport: &http.Transport{DisableCompression: true}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, body
}

func TestABSHLSPlaylistCompresses(t *testing.T) {
	fx := newHLSFixture(t, nil, 600, 600)
	sid, _ := fx.play(t, `{"supportedMimeTypes":["audio/mpeg"]}`)["id"].(string)
	wantRaw := hlsPlaylist(1200)

	status, header, body := fx.fetchPlaylist(t, sid, http.MethodGet, "Accept-Encoding", "gzip, deflate, br, zstd")
	if status != http.StatusOK || header.Get("Content-Encoding") != "zstd" {
		t.Fatalf("zstd GET = %d enc=%q", status, header.Get("Content-Encoding"))
	}
	if got := header.Get("Content-Length"); got != strconv.Itoa(len(body)) {
		t.Fatalf("Content-Length = %q, want %d", got, len(body))
	}
	if got := header.Get("Cache-Control"); got != hlsCacheControl+", no-transform" {
		t.Fatalf("Cache-Control = %q, want %q", got, hlsCacheControl+", no-transform")
	}
	if got := header.Get("Vary"); got != "Accept-Encoding" {
		t.Fatalf("Vary = %q, want Accept-Encoding", got)
	}
	if header.Get("Last-Modified") == "" {
		t.Fatal("missing Last-Modified header")
	}
	if decoded, err := httpstream.DecodeBody("zstd", body); err != nil || !bytes.Equal(decoded, wantRaw) {
		t.Fatalf("decoded zstd playlist mismatch: %v", err)
	}

	gzStatus, gzHeader, gzBody := fx.fetchPlaylist(t, sid, http.MethodGet, "Accept-Encoding", "gzip")
	if gzStatus != http.StatusOK || gzHeader.Get("Content-Encoding") != "gzip" {
		t.Fatalf("gzip GET = %d enc=%q", gzStatus, gzHeader.Get("Content-Encoding"))
	}
	if decoded, err := httpstream.DecodeBody("gzip", gzBody); err != nil || !bytes.Equal(decoded, wantRaw) {
		t.Fatalf("decoded gzip playlist mismatch: %v", err)
	}

	headStatus, headHeader, headBody := fx.fetchPlaylist(t, sid, http.MethodHead, "Accept-Encoding", "gzip")
	if headStatus != http.StatusOK || len(headBody) != 0 || headHeader.Get("Content-Length") != strconv.Itoa(len(gzBody)) {
		t.Fatalf("HEAD = %d body=%d cl=%q (want 200 empty cl=%d)", headStatus, len(headBody), headHeader.Get("Content-Length"), len(gzBody))
	}
}

// TestABSHLSRoutesForbidSharedCaches asserts the literal private no-store
// headers on ABS HLS playlists and segments so shared caches cannot store them.
func TestABSHLSRoutesForbidSharedCaches(t *testing.T) {
	fx := newHLSFixture(t, nil, 9, 6)
	sid, _ := fx.play(t, `{"supportedMimeTypes":["audio/mpeg"]}`)["id"].(string)

	status, header, _ := fx.fetchPlaylist(t, sid, http.MethodGet, "Accept-Encoding", "gzip")
	if status != http.StatusOK {
		t.Fatalf("playlist status = %d", status)
	}
	if got := header.Values("Cache-Control"); len(got) != 1 || got[0] != "private, no-store, no-transform" {
		t.Errorf("playlist Cache-Control = %q, want [\"private, no-store, no-transform\"]", got)
	}
	if got := header.Get("CDN-Cache-Control"); got != "no-store" {
		t.Errorf("playlist CDN-Cache-Control = %q, want no-store", got)
	}
	if got := header.Get("Surrogate-Control"); got != "no-store" {
		t.Errorf("playlist Surrogate-Control = %q, want no-store", got)
	}
	if got := header.Get("Vary"); got != "Accept-Encoding" {
		t.Errorf("playlist Vary = %q, want Accept-Encoding", got)
	}

	segment := filepath.Join(fx.transcodeDir, sid, "seg_00001.ts")
	if err := os.WriteFile(segment, []byte("segment one"), 0o600); err != nil {
		t.Fatal(err)
	}
	segStatus, segHeader, segBody := fx.get(t, "/hls/"+sid+"/output-1.ts")
	if segStatus != http.StatusOK || segBody != "segment one" {
		t.Fatalf("segment = %d %q", segStatus, segBody)
	}
	if got := segHeader.Values("Cache-Control"); len(got) != 1 || got[0] != "private, no-store" {
		t.Errorf("segment Cache-Control = %q, want [\"private, no-store\"]", got)
	}
	if got := segHeader.Get("CDN-Cache-Control"); got != "no-store" {
		t.Errorf("segment CDN-Cache-Control = %q, want no-store", got)
	}
	if got := segHeader.Get("Surrogate-Control"); got != "no-store" {
		t.Errorf("segment Surrogate-Control = %q, want no-store", got)
	}
}

// Preconditions keep the answers Audiobookshelf gives them, and a full 200 is
// encoded. A Range is served on identity when the client accepts identity and
// ignored when it does not.
func TestABSHLSPlaylistKeepsPreconditionsAndRange(t *testing.T) {
	fx := newHLSFixture(t, nil, 600, 600)
	sid, _ := fx.play(t, `{"supportedMimeTypes":["audio/mpeg"]}`)["id"].(string)
	wantRaw := hlsPlaylist(1200)
	_, header, _ := fx.fetchPlaylist(t, sid, http.MethodGet)
	lastMod := header.Get("Last-Modified")
	parsedMod, err := http.ParseTime(lastMod)
	if err != nil {
		t.Fatal(err)
	}
	earlier := parsedMod.Add(-time.Minute).UTC().Format(http.TimeFormat)

	for _, tc := range []struct {
		name    string
		accept  string
		header  []string
		want    int
		wantEnc string
	}{
		{"Range", "gzip", []string{"Range", "bytes=0-6"}, http.StatusPartialContent, ""},
		{"Range refusing identity", "gzip, identity;q=0", []string{"Range", "bytes=0-6"}, http.StatusOK, "gzip"},
		{"If-Match", "gzip", []string{"If-Match", `"other"`}, http.StatusPreconditionFailed, ""},
		{"failed If-Unmodified-Since", "gzip", []string{"If-Unmodified-Since", earlier}, http.StatusPreconditionFailed, ""},
		{"If-None-Match *", "gzip", []string{"If-None-Match", "*"}, http.StatusNotModified, ""},
		{"If-None-Match list with *", "gzip", []string{"If-None-Match", ", *"}, http.StatusNotModified, ""},
		{"If-None-Match tag", "gzip", []string{"If-None-Match", `"other"`}, http.StatusOK, "gzip"},
		{"current If-Modified-Since", "gzip, identity;q=0", []string{"If-Modified-Since", lastMod}, http.StatusNotModified, ""},
		{"older If-Modified-Since", "gzip, identity;q=0", []string{"If-Modified-Since", earlier}, http.StatusOK, "gzip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, header, body := fx.fetchPlaylist(t, sid, http.MethodGet, append([]string{"Accept-Encoding", tc.accept}, tc.header...)...)
			if status != tc.want || header.Get("Content-Encoding") != tc.wantEnc {
				t.Fatalf("answer = (%d, enc=%q), want (%d, %q)", status, header.Get("Content-Encoding"), tc.want, tc.wantEnc)
			}
			switch tc.want {
			case http.StatusPartialContent:
				if string(body) != string(wantRaw[:7]) {
					t.Fatalf("206 body = %q, want the playlist's first 7 bytes", body)
				}
			case http.StatusOK:
				if header.Get("Content-Length") != strconv.Itoa(len(body)) {
					t.Fatalf("Content-Length = %q, body %d bytes", header.Get("Content-Length"), len(body))
				}
				if plain, err := httpstream.DecodeBody(tc.wantEnc, body); err != nil || !bytes.Equal(plain, wantRaw) {
					t.Fatalf("decoded playlist mismatch: %v", err)
				}
			}
		})
	}
}

// hlsSessionStore adds the transcoded sessions and where their streams run
// to the fake session store.
type hlsSessionStore struct {
	fakePlaybackSessionStore
	executors map[string]HLSExecutor
}

func (s *hlsSessionStore) SetTranscodePlaybackSession(_ context.Context, id string, executor HLSExecutor) error {
	sess, ok := s.sessions[id]
	if !ok {
		return ErrNotFound
	}
	sess.PlayMethod = PlayMethodTranscode
	s.sessions[id] = sess
	if executor.MoveGen < 1 {
		executor.MoveGen = 1
	}
	s.executors[id] = executor
	return nil
}

func (s *hlsSessionStore) GetTranscodePlaybackSession(ctx context.Context, id string) (HLSSession, error) {
	executor, ok := s.executors[id]
	if !ok {
		return HLSSession{}, ErrNotFound
	}
	sess, err := s.GetPlaybackSession(ctx, id)
	return HLSSession{ABSPlaybackSession: sess, Executor: executor}, err
}

func (s *hlsSessionStore) MoveTranscodePlaybackSession(ctx context.Context, id string, from, to HLSExecutor) (HLSExecutor, bool, error) {
	sess, err := s.GetTranscodePlaybackSession(ctx, id)
	if err != nil || sess.ClosedAt != nil {
		return HLSExecutor{}, false, ErrNotFound
	}
	if !sess.Executor.SameNode(from) || (from.MoveGen > 0 && sess.Executor.MoveGen != from.MoveGen) {
		return sess.Executor, false, nil
	}
	to.MoveGen = sess.Executor.MoveGen + 1
	s.executors[id] = to
	return to, true, nil
}

type hlsMediaStore struct {
	filesMediaStore
	item *models.MediaItem
}

func (s *hlsMediaStore) GetAudiobookByID(_ context.Context, id string, _ catalog.AccessFilter) (*models.MediaItem, error) {
	if id != s.contentID {
		return nil, nil
	}
	return s.item, nil
}

// hlsFixture is a handler with transcoded playback on, mounted on a real
// router, whose transcodes start no FFmpeg.
type hlsFixture struct {
	h            *Handler
	store        *hlsSessionStore
	server       *httptest.Server
	transcodeDir string

	mu      sync.Mutex
	started []playback.TranscodeOpts
}

// newHLSFixture serves "The Opus Book", two Opus files of the given lengths
// in seconds.
func newHLSFixture(t *testing.T, progress ProgressStore, first, second int) *hlsFixture {
	t.Helper()
	return newHLSFixtureWith(t, progress, first, second, nil)
}

// newHLSFixtureWith is newHLSFixture running streams on nodes, when set.
func newHLSFixtureWith(t *testing.T, progress ProgressStore, first, second int, nodes *HLSNodes) *hlsFixture {
	t.Helper()
	fx := &hlsFixture{store: &hlsSessionStore{executors: map[string]HLSExecutor{}}, transcodeDir: t.TempDir()}
	fx.h = New(Dependencies{
		MediaStore: &hlsMediaStore{
			filesMediaStore: filesMediaStore{contentID: "book-1", files: []*models.MediaFile{
				{ID: 1, FilePath: "/books/opus/part1.opus", Duration: first, CodecAudio: "opus", AudioChannels: 2},
				{ID: 2, FilePath: "/books/opus/part2.opus", Duration: second, CodecAudio: "opus", AudioChannels: 2},
			}},
			item: &models.MediaItem{Title: "The Opus Book"},
		},
		PlaybackSessionStore: fx.store,
		ProgressStore:        progress,
	})
	hlsCtx, hlsCancel := context.WithCancel(t.Context())
	done := fx.h.EnableHLS(hlsCtx, HLSConfig{Runtime: func() HLSRuntime {
		return HLSRuntime{TranscodeEnabled: true, TranscodeDir: fx.transcodeDir}
	}, Nodes: nodes})
	t.Cleanup(func() {
		hlsCancel()
		<-done
	})
	fx.h.hls.start = func(_ context.Context, opts playback.TranscodeOpts) (*playback.TranscodeSession, error) {
		fx.mu.Lock()
		fx.started = append(fx.started, opts)
		fx.mu.Unlock()
		if err := os.MkdirAll(opts.OutputDir, 0o755); err != nil {
			return nil, err
		}
		return playback.NewTranscodeSessionForTest(opts.OutputDir), nil
	}
	router := chi.NewRouter()
	fx.h.Mount(router)
	fx.server = httptest.NewServer(router)
	t.Cleanup(fx.server.Close)
	return fx
}

func (fx *hlsFixture) startedOpts() []playback.TranscodeOpts {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	return append([]playback.TranscodeOpts(nil), fx.started...)
}

func (fx *hlsFixture) play(t *testing.T, body string) map[string]any {
	t.Helper()
	rec := dispatchABSWithParams(http.MethodPost, "/api/items/book-1/play", map[string]string{"libraryItemId": "book-1"},
		[]byte(body), "7", "p-1", fx.h.handlePlayStart)
	var session map[string]any
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &session) != nil {
		t.Fatalf("play = %d %s", rec.Code, rec.Body)
	}
	return session
}

// get requests path without any credentials.
func (fx *hlsFixture) get(t *testing.T, path string) (int, http.Header, string) {
	t.Helper()
	resp, err := http.Get(fx.server.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, string(body)
}

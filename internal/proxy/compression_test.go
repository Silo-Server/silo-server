package proxy

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/image/font/gofont/gomono"

	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

func TestSkipProxyMediaCompression(t *testing.T) {
	tests := []struct {
		method, path string
		want         bool
	}{
		{http.MethodGet, "/api/v1/health", false},
		{http.MethodHead, "/api/v1/health", true},
		{http.MethodHead, "/stream/subtitles/tok/0.ass", true},
		{http.MethodGet, "/hw-capabilities", false},
		{http.MethodGet, "/status", false},
		{http.MethodGet, "/stream/subtitles/tok/0", false},
		{http.MethodGet, "/stream/subtitles/tok/0.ass", false},
		{http.MethodGet, "/stream/subtitles/tok/0.vtt", false},
		{http.MethodGet, "/stream/subtitles/tok/0.sup", true},
		{http.MethodGet, "/stream/subtitles/tok/0/fonts", false},
		{http.MethodGet, "/stream/transcode/tok/master.m3u8", false},
		{http.MethodGet, "/stream/transcode/tok/segment/sub_00001.vtt", false},
		{http.MethodGet, "/stream/transcode/tok/segment/00001.m4s", true},
		{http.MethodGet, "/stream/v3/s1/segment/sub_00001.vtt", false},
		{http.MethodGet, "/stream/v3/s1/segment/00001.ts", true},
		{http.MethodGet, "/stream/direct/tok", true},
		{http.MethodHead, "/stream/direct/tok", true},
		{http.MethodGet, "/stream/remux/tok", true},
		{http.MethodGet, "/stream/remux/audio-v2/tok", true},
		{http.MethodGet, "/stream/v3/s1", true},
		{http.MethodGet, "/stream/theme/tok", true},
		{http.MethodGet, "/stream/bandwidth-probe/tok", true},
		{http.MethodGet, "/downloads/file/tok", true},
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			if got := skipProxyMediaCompression(httptest.NewRequest(tt.method, tt.path, nil)); got != tt.want {
				t.Fatalf("skipProxyMediaCompression = %v, want %v", got, tt.want)
			}
		})
	}
}

func gunzipProxyBody(t *testing.T, body []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer func() { _ = zr.Close() }()
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	return out
}

func TestProxyCompressesHealthAndCapabilities(t *testing.T) {
	const secret = "proxy-compress-secret"
	srv := newSocketProxyServer(t, secret, nil)
	srv.metrics = newFakeSampler()
	caps := playback.HWAccelInfo{
		Resolved:       playback.HWAccelNone,
		Source:         "local",
		CapabilityHash: "bench-hash-0123456789abcdef",
		TransportFeatures: []string{
			playback.TransportFeatureProgressiveRemuxRelayV1,
			playback.TransportFeatureThemeAudioEgressV1,
			playback.TransportFeatureBandwidthProbeV1,
			playback.TransportFeatureRemuxRangeRefusalV1,
			playback.TransportFeatureConnectionReceiptV1,
		},
	}
	for i := range 20 {
		caps.Transformations = append(caps.Transformations, playback.TransformationV3{
			Name:            playback.TransformationAudioToAACV3,
			Executor:        playback.ExecutorServerV3,
			RecipeVersion:   playback.TransformationAudioToAACRecipeVersionV3,
			ValidatedClaims: []string{playback.ClaimAudioDecodeV3, "fixture-" + string(rune('a'+i))},
		})
	}
	srv.cachedCapability.Store(&cachedProxyCapabilitySnapshot{key: srv.currentCapabilityKey(), info: caps})

	server := httptest.NewServer(srv.Handler())
	t.Cleanup(server.Close)
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	t.Cleanup(client.CloseIdleConnections)

	health := socketProxyRequest(t, client, http.MethodGet, server.URL+"/api/v1/health", map[string]string{"Accept-Encoding": "gzip"})
	if health.status != http.StatusOK || health.header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("/api/v1/health = %d enc=%q", health.status, health.header.Get("Content-Encoding"))
	}
	rawHealth := gunzipProxyBody(t, []byte(health.body))
	var parsedHealth healthResponse
	if err := json.Unmarshal(rawHealth, &parsedHealth); err != nil || parsedHealth.Status != "ok" {
		t.Fatalf("decoded health = %q err=%v", rawHealth, err)
	}

	req, err := http.NewRequest(http.MethodGet, server.URL+"/hw-capabilities", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept-Encoding", "gzip")
	nodeauthtest.Sign(t, req, secret)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	hwWire, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("/hw-capabilities = %d enc=%q", resp.StatusCode, resp.Header.Get("Content-Encoding"))
	}
	rawHW := gunzipProxyBody(t, hwWire)
	if len(hwWire) >= len(rawHW) {
		t.Fatalf("/hw-capabilities did not shrink: wire=%d raw=%d", len(hwWire), len(rawHW))
	}
}

func TestProxyCompressesSubtitlesAndFonts(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is required to build the Matroska fixture")
	}
	const secret = "proxy-compress-secret"
	srv := newSocketProxyServer(t, secret, nil)
	dir := t.TempDir()
	fontPath := filepath.Join(dir, "GoMono.ttf")
	if err := os.WriteFile(fontPath, gomono.TTF, 0o600); err != nil {
		t.Fatal(err)
	}
	assPath := filepath.Join(dir, "sub.ass")
	//nolint:misspell // ASS uses the literal Dialogue record type.
	assText := "[Script Info]\nScriptType: v4.00+\n[V4+ Styles]\nFormat: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding\nStyle: Default,Go Mono,20,&H00FFFFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,1,0,2,10,10,10,1\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:00.00,0:00:01.00,Default,,0,0,0,,Hello\n"
	if err := os.WriteFile(assPath, []byte(assText), 0o600); err != nil {
		t.Fatal(err)
	}
	media := filepath.Join(dir, "subs.mkv")
	if out, err := exec.CommandContext(t.Context(), ffmpeg,
		"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=size=16x16:duration=0.1",
		"-i", assPath,
		"-map", "0:v", "-map", "1:s",
		"-c:v", "ffv1", "-c:s", "ass",
		"-attach", fontPath, "-metadata:s:t:0", "mimetype=application/x-truetype-font",
		media,
	).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg fixture: %v %s", err, out)
	}
	srv.watcher.Config().Playback.FFmpegPath = ffmpeg
	srv.watcher.Config().Playback.TranscodeDir = filepath.Join(dir, "transcode")

	server := httptest.NewServer(srv.Handler())
	t.Cleanup(server.Close)
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	t.Cleanup(client.CloseIdleConnections)

	token := signToken(t, streamtoken.Claims{
		SessionID: "proxy-sub-1", MediaPath: media, PlayMethod: string(playback.PlayDirect),
		UserID: 7, ProfileID: "profile-1", MediaFileID: 42,
	}, secret, time.Minute)

	fontsRes := socketProxyRequest(t, client, http.MethodGet, server.URL+"/stream/subtitles/"+token+"/0/fonts", map[string]string{"Accept-Encoding": "gzip"})
	if fontsRes.status != http.StatusOK || fontsRes.header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("/fonts = %d enc=%q", fontsRes.status, fontsRes.header.Get("Content-Encoding"))
	}
	rawFonts := gunzipProxyBody(t, []byte(fontsRes.body))
	if len(fontsRes.body) >= len(rawFonts) {
		t.Fatalf("/fonts did not shrink: wire=%d raw=%d", len(fontsRes.body), len(rawFonts))
	}
	var items []playback.SubtitleFontBundleItem
	if err := json.Unmarshal(rawFonts, &items); err != nil || len(items) != 1 {
		t.Fatalf("decoded fonts = %d err=%v", len(items), err)
	}

	subRes := socketProxyRequest(t, client, http.MethodGet, server.URL+"/stream/subtitles/"+token+"/0.ass", map[string]string{"Accept-Encoding": "gzip"})
	if subRes.status != http.StatusOK || subRes.header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("/subtitles/0.ass = %d enc=%q", subRes.status, subRes.header.Get("Content-Encoding"))
	}
	rawSub := gunzipProxyBody(t, []byte(subRes.body))
	if !bytes.Contains(rawSub, []byte("Hello")) {
		t.Fatalf("decoded ASS missing cue text: %q", rawSub)
	}
}

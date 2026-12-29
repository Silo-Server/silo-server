package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/apiv2"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/diagnostics"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvtest"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/serversettings"
	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// TestALiveChannelPlaysFromItsSourceThroughTheRouterDB runs a live channel
// end to end through the complete listener with every real part and no
// fake: a playlist source read from the import directory, its channel's
// transport stream fetched from a test server through the guarded client
// and validated, the hub and sessions, the FFmpeg packager and delivery.
// A player (ffprobe) reads the session's master playlist and finds the
// stream's codecs. It takes some seconds: FFmpeg encodes a short stream and
// the packager cuts its first segments.
func TestALiveChannelPlaysFromItsSourceThroughTheRouterDB(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe is not installed")
	}
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	streamURL := serveLiveStream(t, ffmpeg)
	imports := t.TempDir()
	if err := os.WriteFile(filepath.Join(imports, "list.txt"), []byte("#EXTM3U\n#EXTINF:-1,Live\n"+streamURL+"/live/1.ts\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(livetv.ImportDirEnv, imports)
	f, core, serverURL := realLiveRoute(t, dsn)
	f.channelID = addLiveChannel(t, f, core)
	f.eventually("live in supported_modes", f.offered)
	f.eventually("the channel in the lineup", f.lists)

	var session apiv2.TVLiveSession
	if status := f.start("tv", "play-1", &session); status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("start: %d %+v", status, session)
	}
	f.eventually("the session ready", func() bool {
		var current apiv2.TVLiveSession
		f.call(http.MethodGet, "/tv/sessions/"+string(session.ID), "", &current)
		if current.State == "ended" {
			t.Fatalf("the session ended: %s", current.EndReason)
		}
		return current.State == "ready"
	})
	probe := exec.CommandContext(t.Context(), ffprobe, "-v", "error", "-show_entries", "stream=codec_name", "-of", "csv=p=0",
		serverURL+session.MasterURL)
	out, err := probe.Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	if codecs := string(out); !strings.Contains(codecs, "h264") || !strings.Contains(codecs, "aac") {
		t.Fatalf("ffprobe found %q", strings.Fields(codecs))
	}
}

// TestALiveSessionSaysHowItPlaysAndIsRecordedDB: through the router, with
// the real parts, a running session's read says what the server does with
// the stream (its H.264 is copied as it came, and its AAC-LC made anew), the
// admin stream list names the viewer's player and carries the same, and once the
// session stops the live history has its row. Neither the session's grant nor the source's address is in
// the admin list or the history.
func TestALiveSessionSaysHowItPlaysAndIsRecordedDB(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	streamURL := serveLiveStream(t, ffmpeg)
	imports := t.TempDir()
	if err := os.WriteFile(filepath.Join(imports, "list.txt"), []byte("#EXTM3U\n#EXTINF:-1,Live\n"+streamURL+"/live/1.ts\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(livetv.ImportDirEnv, imports)
	f, core, _ := realLiveRoute(t, dsn)
	f.channelID = addLiveChannel(t, f, core)
	f.eventually("live in supported_modes", f.offered)

	send := f.sendAs
	var session apiv2.TVLiveSession
	send(f.token, f.profile, http.MethodPost, "/tv/channels/"+f.channelID+"/session",
		fmt.Sprintf(`{"installation_id":%q,"player_instance_id":"web","attempt_id":"report-1","client_capabilities":{}}`, f.installation),
		map[string]string{"X-Silo-Client": "Silo Web", "X-Silo-Client-Version": "9.9", "X-Silo-Device-Platform": "web"}, &session)
	var current apiv2.TVLiveSession
	f.eventually("the session says how it plays", func() bool {
		send(f.token, f.profile, http.MethodPost, "/tv/sessions/"+string(session.ID)+"/heartbeat", `{"is_paused":false}`, nil, &current)
		return current.State == "ready" && current.Playback != nil
	})
	checkPictureCopied(t, current.Playback)

	admin := f.adminToken()
	var streams apiv2.AdminTVStreams
	listed := send(admin, "", http.MethodGet, "/admin/tv/streams", "", nil, &streams)
	if len(streams.Viewers) != 1 || streams.Viewers[0].ClientName != "Silo Web" || streams.Viewers[0].ClientVersion != "9.9" ||
		len(streams.Ingests) != 1 || streams.Ingests[0].Playback == nil || streams.Ingests[0].Playback.Method != "direct_stream" {
		t.Fatalf("admin streams %s", listed)
	}

	send(f.token, f.profile, http.MethodDelete, "/tv/sessions/"+string(session.ID), "", nil, nil)
	var history apiv2.Collection[apiv2.AdminTVLiveHistoryEntry]
	var page string
	f.eventually("the history row", func() bool {
		page = send(admin, "", http.MethodGet, "/admin/tv/live/history?user_id="+strconv.Itoa(f.userID), "", nil, &history)
		return len(history.Items) == 1
	})
	checkHistoryRow(t, history.Items[0], session.ID, page)
	host := strings.TrimPrefix(streamURL, "http://")
	grant := strings.Split(strings.TrimPrefix(session.MasterURL, "/api/v2/tv/live/s/"), "/")[0]
	for what, text := range map[string]string{"admin streams": listed, "history": page} {
		if strings.Contains(text, host) || strings.Contains(text, grant) {
			t.Errorf("the %s answer holds the source address or the session's grant", what)
		}
	}
}

// sendAs sends a request with a token and profile of the test's choosing,
// fails the test on an error status, and decodes the answer into out.
func (f *liveRoute) sendAs(token, profile, method, path, body string, header map[string]string, out any) string {
	f.t.Helper()
	request, err := http.NewRequestWithContext(f.t.Context(), method, f.url+"/api/v2"+path, strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	if profile != "" {
		request.Header.Set("X-Profile-Id", profile)
	}
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	for k, v := range header {
		request.Header.Set(k, v)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	data, _ := io.ReadAll(response.Body)
	if response.StatusCode >= 300 {
		f.t.Fatalf("%s %s answered %d %s", method, path, response.StatusCode, data)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			f.t.Fatal(err)
		}
	}
	return string(data)
}

// checkPictureCopied: the test stream's H.264 is passed through as it came. Its
// AAC-LC stereo at 48 kHz could be too, but for the gaps a source may leave in it.
func checkPictureCopied(t *testing.T, p *apiv2.TVLiveSessionPlayback) {
	t.Helper()
	if p.Method != "direct_stream" || p.Video.Action != "copy" || p.Audio.Action != "transcode" {
		t.Fatalf("playback %+v", p)
	}
	if s := p.Source; s.VideoCodec != "h264" || s.Input != "ts" || s.Width != 320 || s.AudioSampleRate != 48000 {
		t.Fatalf("source %+v", s)
	}
	if len(p.Reasons) != 1 || p.Reasons[0].Code != "audio_gaps" || p.Health.Restarts != 0 {
		t.Fatalf("reasons %+v, health %+v", p.Reasons, p.Health)
	}
}

func checkHistoryRow(t *testing.T, row apiv2.AdminTVLiveHistoryEntry, session apiv2.ID, page string) {
	t.Helper()
	if row.SessionID != session || row.Outcome != "watched" || row.EndReason != "stopped" || row.PlayMethod != "direct_stream" ||
		row.ChannelName != "Live" || row.ClientName != "Silo Web" {
		t.Fatalf("history row %s", page)
	}
}

// serveLiveStream encodes a short H.264 and AAC transport stream and serves
// it at about its own rate, holding the connection after, as a live source
// does. The guarded client may reach the server for the rest of the test.
func serveLiveStream(t *testing.T, ffmpeg string) string {
	t.Helper()
	stream := filepath.Join(t.TempDir(), "stream.ts")
	encode := exec.CommandContext(t.Context(), ffmpeg, "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", "20", "-c:v", "libx264", "-preset", "ultrafast", "-g", "25", "-pix_fmt", "yuv420p", "-c:a", "aac", "-ac", "2",
		"-f", "mpegts", stream)
	if out, err := encode.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v\n%s", err, out)
	}
	body, err := os.ReadFile(stream)
	if err != nil {
		t.Fatal(err)
	}
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		const chunk = 188 * 400
		for at := 0; at < len(body); at += chunk {
			if _, err := w.Write(body[at:min(at+chunk, len(body))]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(150 * time.Millisecond):
			}
		}
		<-r.Context().Done()
	}))
	t.Cleanup(source.Close)
	livetvtest.AllowServers(t, source)
	return source.URL
}

// realLiveRoute is the complete listener with the real sources, hub,
// packager and delivery parts, TV and live channels on, and a viewer.
func realLiveRoute(t *testing.T, dsn string) (*liveRoute, *liveTV, string) {
	t.Helper()
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	f := &liveRoute{t: t, pool: pool, settings: serversettings.NewServerSettingsRepo(pool), playback: playback.NewSessionManager(0, 0)}
	cfg := f.seedAccount()
	ctx := t.Context()
	for key, value := range map[string]string{tv.SettingEnabled: "true", tv.SettingLiveEnabled: "true"} {
		if err := f.settings.Set(ctx, key, value); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM server_settings WHERE key = ANY ($1)`, []string{tv.SettingEnabled, tv.SettingLiveEnabled})
	})
	if f.installation, err = diagnostics.ServerInstanceID(ctx, f.settings); err != nil {
		t.Fatal(err)
	}
	var parts []liveTVPart
	for _, part := range liveTVParts {
		switch part.Name {
		case "sources", "hub", "hls", "delivery", "history", "streams":
			parts = append(parts, part)
		}
	}
	if len(parts) != 6 {
		t.Fatalf("%d of the six parts are registered", len(parts))
	}
	setLiveParts(t, parts...)
	cipher, err := secret.New(bytes.Repeat([]byte{7}, secret.MinMasterKeyLen))
	if err != nil {
		t.Fatal(err)
	}
	server := serveLiveTestAPI(t, Dependencies{Config: cfg, DB: pool, SecretCipher: cipher,
		ClientIPResolver: clientip.NewResolver(nil), NodeID: "live-play-test", PublicURL: "https://silo.example.test",
		UserStoreProvider: pgstore.NewPostgresProvider(pool), SessionMgr: f.playback}, false)
	f.url = server.URL
	liveTVProcess.Lock()
	core := liveTVOfProcess
	liveTVProcess.Unlock()
	return f, core, server.URL
}

// addLiveChannel makes the playlist source as an administrator does
// (created, refreshed through the job runner, turned on) and turns on its
// one channel, which a refresh adds turned off.
func addLiveChannel(t *testing.T, f *liveRoute, core *liveTV) string {
	t.Helper()
	ctx := t.Context()
	name := f.profile + "-source"
	src, err := core.SourceAdmin.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Name: &name, Enabled: new(true),
		Config: &livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "list.txt"}}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, src.ID) })
	job, err := core.SourceAdmin.RefreshSource(ctx, src.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.eventually("the refresh", func() bool {
		job, _ = core.Jobs.Get(job.ID)
		return job.FinishedAt != nil
	})
	if job.State != livetv.JobSucceeded {
		t.Fatalf("refresh %+v", job)
	}
	channels, err := core.Sources.ListSourceChannels(ctx, src.ID)
	if err != nil || len(channels) != 1 {
		t.Fatalf("channels %v %v", channels, err)
	}
	f.exec(`UPDATE tv_channels SET enabled = true WHERE id = $1`, channels[0].ID)
	return channels[0].ID
}

// TestARefusedSourceAddressIsAFinalAnswerThroughTheRouterDB: a channel whose
// stream address the address rule refuses (a private address, the switch
// off) answers a start with 422 tv_source_refused and no Retry-After, on
// every attempt, and the feed logs once that it gave up on the source, as a
// refusal, with no part of the address.
func TestARefusedSourceAddressIsAFinalAnswerThroughTheRouterDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	imports := t.TempDir()
	if err := os.WriteFile(filepath.Join(imports, "list.txt"), []byte("#EXTM3U\n#EXTINF:-1,Live\nhttp://10.255.0.7/acct/live/1.ts\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(livetv.ImportDirEnv, imports)
	var logs lockedLogs
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	f, core, serverURL := realLiveRoute(t, dsn)
	f.channelID = addLiveChannel(t, f, core)
	f.eventually("the channel in the lineup", f.lists)

	for _, attempt := range []string{"refused-1", "refused-2"} {
		body := fmt.Sprintf(`{"installation_id":%q,"player_instance_id":"tv","attempt_id":%q,"client_capabilities":{}}`, f.installation, attempt)
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, serverURL+"/api/v2/tv/channels/"+f.channelID+"/session", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+f.token)
		request.Header.Set("X-Profile-Id", f.profile)
		request.Header.Set("Content-Type", "application/json")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		var problem struct {
			Type string `json:"type"`
		}
		_ = json.NewDecoder(response.Body).Decode(&problem)
		_ = response.Body.Close()
		if response.StatusCode != http.StatusUnprocessableEntity || !strings.HasSuffix(problem.Type, "/tv_source_refused") || response.Header.Get("Retry-After") != "" {
			t.Errorf("%s: %d %q, Retry-After %q; want 422 tv_source_refused and no Retry-After", attempt, response.StatusCode, problem.Type,
				response.Header.Get("Retry-After"))
		}
	}
	var gaveUp int
	for _, line := range logs.lines() {
		if strings.Contains(line, "10.255.0.7") || strings.Contains(line, "acct") {
			t.Errorf("a log line holds the address: %s", line)
		}
		if strings.Contains(line, "stopped answering") && strings.Contains(line, "channel_id="+f.channelID) {
			t.Errorf("a refusal logged as an outage to retry: %s", line)
		}
		if strings.Contains(line, "gave up on its source") && strings.Contains(line, "channel_id="+f.channelID) {
			gaveUp++
			if !strings.Contains(line, "reason=blocked_address") {
				t.Errorf("the refusal's line: %s", line)
			}
		}
	}
	if gaveUp != 1 {
		t.Errorf("%d gave-up lines for two refused starts, want 1", gaveUp)
	}
}

// lockedLogs is the server log of a test, written by the server's
// goroutines while the test reads it.
type lockedLogs struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (l *lockedLogs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLogs) lines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Split(l.buf.String(), "\n")
}

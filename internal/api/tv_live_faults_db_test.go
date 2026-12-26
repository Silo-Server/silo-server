package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/apiv2"
	"github.com/Silo-Server/silo-server/internal/database/dbtest"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/hub"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvtest"
	"github.com/Silo-Server/silo-server/internal/livetv/worker"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// faultySource is a playlist source whose channels each misbehave in their
// own way, and which counts the connections it sees.
type faultySource struct {
	server *httptest.Server
	mux    *http.ServeMux
	clip   []byte
	rate   float64 // bytes a second

	mu            sync.Mutex
	dials         map[string]int
	open, maxOpen int
}

// clipSeconds is how much stream the source has. It is sent once a dial.
const clipSeconds = 60

func newFaultySource(t *testing.T) *faultySource {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	path := filepath.Join(t.TempDir(), "clip.ts")
	encode := exec.CommandContext(t.Context(), ffmpeg, "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", strconv.Itoa(clipSeconds), "-c:v", "libx264", "-preset", "ultrafast", "-g", "50", "-pix_fmt", "yuv420p", "-c:a", "aac", "-ac", "2",
		"-f", "mpegts", path)
	if out, err := encode.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v\n%s", err, out)
	}
	clip, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s := &faultySource{mux: http.NewServeMux(), clip: clip, rate: float64(len(clip)) / clipSeconds, dials: map[string]int{}}
	s.server = httptest.NewServer(s.mux)
	t.Cleanup(s.server.Close)
	livetvtest.AllowServers(t, s.server)
	return s
}

// send sends the clip from its start: ahead seconds of it at once, then at
// its own rate in steps of every, for as long as lasts (0 for all of it).
func (s *faultySource) send(w http.ResponseWriter, r *http.Request, ahead, every, lasts time.Duration) {
	w.Header().Set("Content-Type", "video/mp2t")
	began, sent := time.Now(), 0
	for sent < len(s.clip) {
		elapsed := time.Since(began)
		if lasts > 0 && elapsed > lasts {
			return
		}
		to := min(len(s.clip), int((elapsed.Truncate(every)+ahead).Seconds()*s.rate)/188*188)
		if to > sent {
			if _, err := w.Write(s.clip[sent:to]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			sent = to
		}
		if !waits(r, min(every, 100*time.Millisecond)) {
			return
		}
	}
	<-r.Context().Done()
}

func waits(r *http.Request, d time.Duration) bool {
	select {
	case <-r.Context().Done():
		return false
	case <-time.After(d):
		return true
	}
}

// add lists the channels in one source that allows limit streams, turns
// them on, and answers their ids by name.
func (s *faultySource) add(t *testing.T, f *liveRoute, core *liveTV, limit int, channels map[string]func(dial int, w http.ResponseWriter, r *http.Request)) map[string]string {
	t.Helper()
	file := fmt.Sprintf("list-%d.txt", time.Now().UnixNano())
	var list strings.Builder
	list.WriteString("#EXTM3U\n")
	for name, serve := range channels {
		fmt.Fprintf(&list, "#EXTINF:-1 channel-id=%q,%s\n%s/%s.ts\n", name, name, s.server.URL, name)
		s.mux.HandleFunc("/"+name+".ts", func(w http.ResponseWriter, r *http.Request) {
			s.mu.Lock()
			s.dials[name]++
			dial := s.dials[name]
			s.open++
			s.maxOpen = max(s.maxOpen, s.open)
			s.mu.Unlock()
			defer func() {
				s.mu.Lock()
				s.open--
				s.mu.Unlock()
			}()
			serve(dial, w, r)
		})
	}
	if err := os.WriteFile(filepath.Join(os.Getenv(livetv.ImportDirEnv), file), []byte(list.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	src, err := core.SourceAdmin.CreateSource(t.Context(), tv.SourceKindPlaylist, livetv.SourceEdit{Name: &file, Enabled: new(true), StreamLimit: &limit,
		Config: &livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: file}}}})
	if err != nil {
		t.Fatal(err)
	}
	job, err := core.SourceAdmin.RefreshSource(t.Context(), src.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.eventually("the refresh", func() bool { job, _ = core.Jobs.Get(job.ID); return job.FinishedAt != nil })
	listed, err := core.Sources.ListSourceChannels(t.Context(), src.ID)
	if err != nil || len(listed) != len(channels) {
		t.Fatalf("%d channels, %v", len(listed), err)
	}
	ids := map[string]string{}
	for _, c := range listed {
		ids[c.Name] = c.ID
	}
	f.exec(`UPDATE tv_channels SET enabled = true WHERE source_id = $1`, src.ID)
	return ids
}

func (s *faultySource) dialed(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dials[name]
}

// tuned is an answer to a start.
type tuned struct {
	status  int
	retry   string
	took    time.Duration
	session apiv2.TVLiveSession
	problem apiv2.Problem
}

var tunes = struct {
	sync.Mutex
	n int
}{}

func (f *liveRoute) tune(ctx context.Context, channel, player, replace string) (tuned, error) {
	tunes.Lock()
	tunes.n++
	attempt := tunes.n
	tunes.Unlock()
	body := fmt.Sprintf(`{"installation_id":%q,"player_instance_id":%q,"attempt_id":"tune-%d","client_capabilities":{}`, f.installation, player, attempt)
	if replace != "" {
		body += fmt.Sprintf(`,"replace_session_id":%q`, replace)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, f.url+"/api/v2/tv/channels/"+channel+"/session", strings.NewReader(body+"}"))
	if err != nil {
		return tuned{}, err
	}
	request.Header.Set("Authorization", "Bearer "+f.token)
	request.Header.Set("X-Profile-Id", f.profile)
	request.Header.Set("Content-Type", "application/json")
	began := time.Now()
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return tuned{}, err
	}
	defer func() { _ = response.Body.Close() }()
	out := tuned{status: response.StatusCode, retry: response.Header.Get("Retry-After"), took: time.Since(began)}
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return tuned{}, err
	}
	if out.status == http.StatusCreated {
		return out, json.Unmarshal(data, &out.session)
	}
	return out, json.Unmarshal(data, &out.problem)
}

func (f *liveRoute) mustTune(channel, player, replace string) tuned {
	f.t.Helper()
	out, err := f.tune(f.t.Context(), channel, player, replace)
	if err != nil {
		f.t.Fatal(err)
	}
	if out.took > 3*time.Second {
		f.t.Errorf("a start was answered after %v", out.took)
	}
	return out
}

func (f *liveRoute) session(id apiv2.ID) apiv2.TVLiveSession {
	f.t.Helper()
	var out apiv2.TVLiveSession
	if status := f.call(http.MethodGet, "/tv/sessions/"+string(id), "", &out); status != http.StatusOK {
		f.t.Fatalf("read of a session: %d", status)
	}
	return out
}

// settled reads a session until it is not starting any more.
func (f *liveRoute) settled(id apiv2.ID) apiv2.TVLiveSession {
	f.t.Helper()
	var out apiv2.TVLiveSession
	f.eventually("the session out of starting", func() bool { out = f.session(id); return out.State != "starting" })
	return out
}

// mediaPlaylist follows a session's master playlist, as a player does, and
// answers the media playlist's address and text.
func (f *liveRoute) mediaPlaylist(master string) (address, body string) {
	f.t.Helper()
	lines := strings.Split(strings.TrimSpace(f.fetch(master)), "\n")
	address = strings.TrimSuffix(master, livetv.MasterName) + lines[len(lines)-1]
	return address, f.fetch(address)
}

func (f *liveRoute) fetch(path string) string {
	f.t.Helper()
	response, err := http.Get(f.url + path)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	data, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK {
		f.t.Fatalf("a fetch answered %d %s", response.StatusCode, data)
	}
	return string(data)
}

// newFaultRoute is a server with every real live part, a source to fail it,
// and an account that may play any number of streams.
func newFaultRoute(t *testing.T) (*liveRoute, *liveTV, *faultySource) {
	t.Helper()
	dsn := dbtest.Own(t)
	source := newFaultySource(t)
	t.Setenv(livetv.ImportDirEnv, t.TempDir())
	f, core, _ := realLiveRoute(t, dsn)
	f.exec(`UPDATE users SET max_streams = 0 WHERE id = $1`, f.userID)
	f.eventually("live in supported_modes", f.offered)
	return f, core, source
}

// faults are channels that each let a viewer down in a way of their own.
func (s *faultySource) faults() map[string]func(int, http.ResponseWriter, *http.Request) {
	status := func(code int, after time.Duration) func(int, http.ResponseWriter, *http.Request) {
		return func(_ int, w http.ResponseWriter, r *http.Request) {
			if !waits(r, after) {
				return
			}
			w.WriteHeader(code)
		}
	}
	steady := func(w http.ResponseWriter, r *http.Request) {
		s.send(w, r, 4*time.Second, 100*time.Millisecond, 0)
	}
	return map[string]func(int, http.ResponseWriter, *http.Request){
		"dead":     status(http.StatusNotFound, 0),
		"refusing": status(http.StatusForbidden, 0),
		"slow": func(_ int, w http.ResponseWriter, r *http.Request) {
			if waits(r, 3500*time.Millisecond) {
				steady(w, r)
			}
		},
		"dropping": func(dial int, w http.ResponseWriter, r *http.Request) {
			if dial == 1 {
				s.send(w, r, 6*time.Second, 100*time.Millisecond, 2*time.Second)
				panic(http.ErrAbortHandler)
			}
			steady(w, r)
		},
		"bursty": func(_ int, w http.ResponseWriter, r *http.Request) {
			s.send(w, r, 6*time.Second, 6*time.Second, 0)
		},
	}
}

var (
	startTag    = regexp.MustCompile(`#EXT-X-START:TIME-OFFSET=-([0-9]+)\.0\n`)
	holdBackTag = regexp.MustCompile(`HOLD-BACK=([0-9]+)\.0\n`)
)

// keepsHoldBack fails when a playlist's hold-back is not the one its address
// was given: AVPlayer ends a channel that changes it (livetv.HoldBackAt).
func (f *liveRoute) keepsHoldBack(address, body string) {
	f.t.Helper()
	_, given, _ := strings.Cut(address, "?"+livetv.HoldBackParam+"=")
	if said := holdBackTag.FindStringSubmatch(body); said != nil && said[1] != given {
		f.t.Errorf("an address given a hold-back of %q says %s", given, said[1])
	}
}

// Every way a source can let a viewer down, through the complete listener
// with the real parts: a start is answered within three seconds whatever
// the source does, a channel that is not there fails after two quick retries,
// a slow one is starting until it is ready or refused, a drop leaves the
// playlist and what it holds, and an uneven source says where to start. Each
// source has one stream, and all are tried at once.
func TestStartsFollowTheirSourceThroughTheRouterDB(t *testing.T) {
	f, core, source := newFaultRoute(t)
	ids := map[string]string{}
	for name, serve := range source.faults() {
		ids[name] = source.add(t, f, core, 1, map[string]func(int, http.ResponseWriter, *http.Request){name: serve})[name]
	}
	f.channelID = ids["slow"]
	f.eventually("the channels in the lineup", f.lists)

	for name, check := range map[string]func(f *liveRoute, t *testing.T, got tuned){
		"dead": func(f *liveRoute, t *testing.T, got tuned) {
			if got.status != http.StatusCreated || got.session.State != "starting" {
				t.Fatalf("answered %d %q", got.status, got.session.State)
			}
			ended := f.settled(got.session.ID)
			if ended.EndReason != "upstream_lost" || ended.Refusal == nil || ended.Refusal.Type != "dependency_unavailable" || ended.Refusal.RetryAfterSeconds == nil {
				t.Errorf("ended %q, refusal %+v", ended.EndReason, ended.Refusal)
			}
			if dials := source.dialed("dead"); dials != 3 {
				t.Errorf("%d dials", dials)
			}
		},
		"refusing": func(f *liveRoute, t *testing.T, got tuned) {
			if retry, _ := strconv.Atoi(got.retry); got.status != http.StatusServiceUnavailable || retry < 28 || retry > 30 {
				t.Errorf("answered %d, Retry-After %q; the source is left alone for 30 s", got.status, got.retry)
			}
		},
		"slow": func(f *liveRoute, t *testing.T, got tuned) {
			if got.status != http.StatusCreated || got.session.State != "starting" || got.session.MasterURL == "" {
				t.Fatalf("answered %d %q", got.status, got.session.State)
			}
			if ready := f.settled(got.session.ID); ready.State != "ready" {
				t.Errorf("then %q %q", ready.State, ready.EndReason)
			}
			f.mediaPlaylist(got.session.MasterURL)
		},
		"dropping": func(f *liveRoute, t *testing.T, got tuned) {
			f.settled(got.session.ID)
			address, before := f.mediaPlaylist(got.session.MasterURL)
			first := segmentLines(before)[0]
			segments := address[:strings.LastIndex(address, "/")+1]
			was := f.fetch(segments + first)
			var after string
			f.eventually("the playlist to go on after the drop", func() bool {
				after = f.fetch(address)
				f.keepsHoldBack(address, after)
				_, resumed, dropped := strings.Cut(after, "#EXT-X-DISCONTINUITY\n")
				return dropped && len(segmentLines(resumed)) >= 2
			})
			if segmentLines(after)[0] != first || f.fetch(segments+first) != was {
				t.Errorf("what was there to rewind to is gone:\n%s", after)
			}
		},
		"bursty": func(f *liveRoute, t *testing.T, got tuned) {
			f.settled(got.session.ID)
			// The number follows what is in the playlist; between two
			// segments the two reads see the same one. What the opening
			// burst left of the stream may be too short to start back in,
			// and the next is six seconds on.
			first, _ := f.mediaPlaylist(got.session.MasterURL)
			f.eventuallyWithin(25*time.Second, "the session and its playlist to give one start position", func() bool {
				address, body := f.mediaPlaylist(got.session.MasterURL)
				f.keepsHoldBack(address, body)
				f.keepsHoldBack(first, f.fetch(first))
				said, holdBack := startTag.FindStringSubmatch(body), holdBackTag.FindStringSubmatch(body)
				session := f.session(got.session.ID)
				return said != nil && holdBack != nil && said[1] == holdBack[1] && session.LiveOffsetSeconds != nil &&
					strconv.Itoa(*session.LiveOffsetSeconds) == said[1]
			})
			f.keepsHoldBack(first, f.fetch(first))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			own := *f
			own.t = t
			f := &own
			got, err := f.tune(t.Context(), ids[name], "player-"+name, "")
			if err != nil {
				t.Fatal(err)
			}
			if got.took > 3*time.Second {
				t.Errorf("answered after %v", got.took)
			}
			check(f, t, got)
			if got.session.ID != "" {
				f.call(http.MethodDelete, "/tv/sessions/"+string(got.session.ID), "", nil)
			}
		})
	}
}

func segmentLines(playlist string) []string {
	var out []string
	for line := range strings.SplitSeq(playlist, "\n") {
		if strings.HasPrefix(line, "seg_") {
			out = append(out, line)
		}
	}
	return out
}

// Players looking through the channels of a source that allows one stream,
// some of them dead or stuck, never wait for the ones they left, never see
// their own stream as somebody else's, and leave nothing behind: no
// connection, claim, FFmpeg or folder. The source sees one connection at a
// time throughout.
func TestSurfingAOneStreamSourceThroughTheRouterDB(t *testing.T) {
	f, core, source := newFaultRoute(t)
	steady := func(_ int, w http.ResponseWriter, r *http.Request) {
		source.send(w, r, 6*time.Second, 100*time.Millisecond, 0)
	}
	ids := source.add(t, f, core, 1, map[string]func(int, http.ResponseWriter, *http.Request){
		"one": steady, "two": steady,
		"stuck": func(_ int, _ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
		"dead":  func(_ int, w http.ResponseWriter, _ *http.Request) { http.Error(w, "no", http.StatusNotFound) },
	})
	f.channelID = ids["one"]
	f.eventually("the channels in the lineup", f.lists)

	givenUp := func(channel string) {
		ctx, giveUp := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer giveUp()
		if _, err := f.tune(ctx, ids[channel], "tv", ""); err == nil {
			t.Fatalf("%s answered at once", channel)
		}
	}
	givenUp("stuck")
	givenUp("dead")
	givenUp("stuck")
	began := time.Now()
	watching := f.mustTune(ids["one"], "tv", "")
	if watching.status != http.StatusCreated {
		t.Fatalf("a good channel after three that were left: %d %+v", watching.status, watching.problem)
	}
	if ready := f.settled(watching.session.ID); ready.State != "ready" || time.Since(began) > 8*time.Second {
		t.Fatalf("it was %q %q after %v", ready.State, ready.EndReason, time.Since(began))
	}
	f.mediaPlaylist(watching.session.MasterURL)

	// Another player is told the source is full; the first one switches.
	if other := f.mustTune(ids["two"], "phone", ""); other.status != http.StatusConflict || other.problem.Errors[0].Code != "source" {
		t.Fatalf("another player: %d %+v", other.status, other.problem)
	}
	stuck := f.mustTune(ids["stuck"], "tv", string(watching.session.ID))
	if stuck.status != http.StatusCreated || stuck.session.State != "starting" {
		t.Fatalf("a stuck channel: %d %q", stuck.status, stuck.session.State)
	}
	next := f.mustTune(ids["two"], "tv", string(stuck.session.ID))
	if next.status != http.StatusCreated || f.settled(next.session.ID).State != "ready" {
		t.Fatalf("the channel after it: %d %+v", next.status, next.problem)
	}
	for _, left := range []apiv2.ID{watching.session.ID, stuck.session.ID} {
		if ended := f.session(left); ended.EndReason != "replaced" || ended.Refusal != nil {
			t.Fatalf("a channel that was left: %+v", ended)
		}
	}

	f.call(http.MethodDelete, "/tv/sessions/"+string(next.session.ID), "", nil)
	if err := core.Hub.EndChannel(t.Context(), ids["two"]); err != nil { // its grace period
		t.Fatal(err)
	}
	f.eventually("nothing left behind", func() bool {
		usage := core.Owners.(*hub.Owners).Usage()
		live, _, _ := core.SessionStore.CountAccount(t.Context(), f.userID)
		source.mu.Lock()
		defer source.mu.Unlock()
		return usage.Claims == 0 && live == 0 && source.open == 0 && len(ingestFolders(t, core)) == 0
	})
	if source.maxOpen != 1 {
		t.Fatalf("the source saw %d connections at once", source.maxOpen)
	}
}

// ingestFolders are the folders of running channels in the test's scratch
// directory. FFmpeg's process has ended before its folder goes.
func ingestFolders(t *testing.T, core *liveTV) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(core.Scratch.(*worker.Router).Root(), "i-*", "ingest-*"))
	if err != nil {
		t.Fatal(err)
	}
	return found
}

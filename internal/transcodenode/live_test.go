package transcodenode

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/hls"
	"github.com/Silo-Server/silo-server/internal/livetv/hub"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
	"github.com/Silo-Server/silo-server/internal/livetv/worker"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// Two viewers share the same worker slot, files and encode. Deliver real
// segments back through the signed worker listener, including a ranged read.
func TestLiveRemoteChannel(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("requires ffmpeg to generate and encode a synthetic channel")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	data, err := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25", "-t", "24", "-c:v", "mpeg2video", "-g", "25", "-b:v", "2M", "-f", "mpegts", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(hls.ScratchDirEnv, "")
	root := t.TempDir()
	cfg := &config.Config{Playback: config.PlaybackConfig{TranscodeDir: root, FFmpegPath: ffmpeg, HWAccel: "none", TranscodeEnabled: true}}
	cfg.Playback.Routing.VideoTranscodeExecution = config.PlaybackExecutionWorkerOnly
	watch := newTestRuntime(cfg)
	node := NewServer(watch, nil)
	node.SetJobCap(1)
	node.SetNodeKey(testSecret)
	server := httptest.NewServer(node.Handler())
	defer server.Close()
	defer func() {
		if err := node.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	}()
	pool := nodepool.NewTranscodePool()
	pool.SetNodes([]*nodepool.Node{{ID: 1, URL: server.URL, Enabled: true, Healthy: true, KeyIssued: true}})
	planner := hls.NewPlanner()
	router := &worker.Router{Planner: planner, Nodes: nodepool.NewPlanner(nil, pool), Keys: nodeauthtest.NodeKey(testSecret), Playback: func() config.PlaybackConfig { return cfg.Playback }, Budget: func(context.Context) int64 { return tv.DefaultSettings().ScratchMaxBytes }}
	store := livetvfake.NewSourceStore()
	source, err := store.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Enabled: new(true), StreamLimit: new(2)})
	if err != nil {
		t.Fatal(err)
	}
	feed := &livetvfake.Feeder{Blocks: data, Info: livetv.StreamInfo{VideoCodec: "mpeg2video", Width: 320, Height: 240, FrameRate: 25}}
	parts := &livetv.Parts{Sources: store, Feeder: feed, Packager: router, Planner: planner}
	h := hub.New(hub.Config{Parts: parts, Owners: hub.NewOwners(), NewRing: func() livetv.Ring { return livetvfake.NewRing() }, Settings: func(context.Context) (tv.Settings, error) { return tv.DefaultSettings(), nil }})
	defer func() {
		if err := h.Close(ctx); err != nil {
			t.Error(err)
		}
	}()
	join := livetv.JoinRequest{SourceID: source.ID, ChannelID: "tv", SessionID: "one", UserID: 1}
	first, err := h.Join(ctx, join)
	if err != nil {
		t.Fatal(err)
	}
	join.SessionID = "two"
	second, err := h.Join(ctx, join)
	if err != nil || !second.Shared || second.RenditionID != first.RenditionID || len(feed.Feeds) != 1 {
		t.Fatalf("share: %+v, %v", second, err)
	}
	if jobs, kinds := node.reportedJobs(false); jobs != 1 || kinds[nodepool.JobKindVideoTranscode] != 1 {
		t.Fatalf("jobs %v: %v", jobs, kinds)
	}
	if _, err := playback.CleanupOrphanedTranscodeDirs(root, nil, 0); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(root, ".livetv", "i-*", first.IngestID, first.RenditionID, "*", "*.ts"))
	if err != nil || len(files) == 0 {
		t.Fatalf("worker lost segments: %v", err)
	}
	r, err := h.Rendition(first.IngestID)
	if err != nil || !bytes.Contains(r.Master(), []byte("#EXT-X-STREAM-INF")) {
		t.Fatalf("worker master: %v", err)
	}
	checkWorkerSegment(t, ctx, r)
	join.SessionID, join.ChannelID = "three", "another"
	_, err = h.Join(ctx, join)
	if limit, ok := errors.AsType[*livetv.LimitError](err); !ok || limit.Scope != livetv.LimitConversions {
		t.Fatalf("second job admitted past worker capacity: %v", err)
	}
	watch.SetNodeDrainRequestedForTest(true)
	if node.healthStatus() != HealthStatusDraining {
		t.Fatal("drain ignored live job")
	}
	if err = h.EndChannel(ctx, "tv"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.Done():
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if node.healthStatus() != HealthStatusDrained {
		t.Fatal("live job leaked after teardown")
	}

	checkWorkerReplacement(t, ctx, cfg, pool, router, first.IngestID, feed.Info, data, r)
}

func checkWorkerSegment(t *testing.T, ctx context.Context, r livetv.Rendition) {
	t.Helper()
	list, err := r.Playlist(ctx, r.Epoch(), 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var name string
	for line := range strings.SplitSeq(string(list.Body), "\n") {
		if strings.HasPrefix(line, "seg_") {
			name = line
			break
		}
	}
	seg, err := r.OpenSegment(ctx, r.Epoch(), name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = seg.Close() }()
	var header [188]byte
	if _, err = io.ReadFull(seg, header[:]); err != nil || header[0] != 0x47 {
		t.Fatalf("packet header: %v", err)
	}
	if _, err = seg.Seek(376, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err = io.ReadFull(seg, header[:]); err != nil || header[0] != 0x47 {
		t.Fatalf("range: %v", err)
	}
}

func checkWorkerReplacement(t *testing.T, ctx context.Context, cfg *config.Config, pool *nodepool.TranscodePool, router *worker.Router, id string, info livetv.StreamInfo, data []byte, r livetv.Rendition) {
	t.Helper()
	// A different executor has no local epoch history. Old playlist links
	// must never resolve to the replacement channel timeline.
	replacement := NewServer(newTestRuntime(cfg), nil)
	replacement.SetNodeKey(testSecret)
	next := httptest.NewServer(replacement.Handler())
	defer next.Close()
	defer func() {
		if err := replacement.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	}()
	pool.SetNodes([]*nodepool.Node{{ID: 2, URL: next.URL, Enabled: true, Healthy: true, KeyIssued: true}})
	ring := livetvfake.NewRing()
	defer ring.Close()
	if err := ring.WriteBlocks(data); err != nil {
		t.Fatal(err)
	}
	moved, err := router.Start(ctx, livetv.PackageRequest{IngestID: id, Info: info, Plan: r.Plan(), Input: ring.Reader, AfterEpoch: r.Epoch()})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-moved.Ready():
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if moved.Err() != nil || moved.Epoch() <= r.Epoch() {
		t.Fatalf("worker switch reused epoch %d after %d: %v", moved.Epoch(), r.Epoch(), moved.Err())
	}
	if _, err = moved.Playlist(ctx, r.Epoch(), 0); !errors.Is(err, livetv.ErrEpochRetired) {
		t.Fatalf("stale playlist: %v", err)
	}
	if err := replacement.teardownForForceReload(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-moved.Done():
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if moved.Err() == nil || replacement.activeJobs.Load() != 0 {
		t.Fatal("worker loss left an apparently healthy rendition or a leaked job")
	}
}

// hevcRouter is an API's router whose only worker answers at url.
func hevcRouter(url string) *worker.Router {
	pool := nodepool.NewTranscodePool()
	pool.SetNodes([]*nodepool.Node{{ID: 1, URL: url, Enabled: true, Healthy: true, KeyIssued: true}})
	cfg := config.PlaybackConfig{HWAccel: "none", TranscodeEnabled: true}
	cfg.Routing.RemuxExecution = config.PlaybackExecutionWorkerOnly
	cfg.Routing.VideoTranscodeExecution = config.PlaybackExecutionWorkerOnly
	return &worker.Router{Planner: hls.NewPlanner(), Nodes: nodepool.NewPlanner(nil, pool), Keys: nodeauthtest.NodeKey(testSecret),
		Playback: func() config.PlaybackConfig { return cfg }, Budget: func(context.Context) int64 { return tv.DefaultSettings().ScratchMaxBytes }}
}

// A worker packages the copy of an H.265 channel: its epochs begin far from
// one, and its segments play only after their init file. The sound comes from
// there as well, a track of its own.
func TestLiveRemoteHEVCCopy(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("requires ffmpeg to generate and package a synthetic channel")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	// Noise, so that it takes many batches: the worker begins at the newest
	// keyframe of the first.
	data, err := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25,noise=alls=40:allf=t",
		"-f", "lavfi", "-i", "sine=sample_rate=48000", "-t", "12", "-c:a", "aac", "-ac", "2", "-c:v", "libx265", "-preset", "ultrafast",
		"-x265-params", "log-level=none:pools=2:qp=18:keyint=50:min-keyint=50:repeat-headers=1", "-pix_fmt", "yuv420p", "-f", "mpegts", "pipe:1").Output()
	if err != nil {
		t.Skip("this FFmpeg cannot make H.265")
	}
	if len(data) < 5*worker.BatchBytes {
		t.Fatalf("the stream is only %d bytes", len(data))
	}
	t.Setenv(hls.ScratchDirEnv, "")
	cfg := &config.Config{Playback: config.PlaybackConfig{TranscodeDir: t.TempDir(), FFmpegPath: ffmpeg, HWAccel: "none", TranscodeEnabled: true}}
	node := NewServer(newTestRuntime(cfg), nil)
	node.SetNodeKey(testSecret)
	server := httptest.NewServer(node.Handler())
	defer server.Close()
	defer func() {
		if err := node.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	}()
	info := livetv.StreamInfo{VideoCodec: livetv.VideoHEVC, VideoProfile: "main", Width: 320, Height: 240, FrameRate: 25, BitDepth: 8, Chroma: livetv.Chroma420,
		AudioCodec: "aac", AudioProfile: livetv.AudioProfileLC, AudioChannels: 2, AudioSampleRate: 48000}
	plan, ok := hls.NewPlanner().PlanHEVC(info)
	if !ok {
		t.Fatal("no copy planned")
	}
	ring := livetvfake.NewRing()
	defer ring.Close()
	if err := ring.WriteBlocks(data); err != nil {
		t.Fatal(err)
	}
	r, err := hevcRouter(server.URL).Start(ctx, livetv.PackageRequest{IngestID: "ingest1", Info: info, Plan: plan, Input: ring.Reader})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Stop(ctx) }()
	select {
	case <-r.Ready():
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	list, err := r.Playlist(ctx, r.Epoch(), time.Minute)
	if err != nil || r.Err() != nil || !bytes.Contains(list.Body, []byte("#EXT-X-MAP:URI=\"init_000001.mp4\"")) {
		t.Fatalf("%v, %v:\n%s", err, r.Err(), list.Body)
	}
	if !bytes.Contains(r.Master(), []byte(livetv.SoundPath(r.Epoch()))) {
		t.Errorf("the master names no sound:\n%s", r.Master())
	}
	for name, contentType := range map[string]string{"init_000001.mp4": "video/mp4", "seg_000001.m4s": "video/mp4",
		"sound_init_000001.mp4": "audio/mp4", "sound_seg_000001.m4s": "audio/mp4"} {
		seg, err := r.OpenSegment(ctx, r.Epoch(), name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		body, err := io.ReadAll(seg)
		_ = seg.Close()
		if err != nil || seg.ContentType != contentType || int64(len(body)) != seg.Size || len(body) < 8 {
			t.Fatalf("%s: %d bytes of %d, %s, %v", name, len(body), seg.Size, seg.ContentType, err)
		}
	}
}

// A worker from before H.265 would start the conversion, then call the
// channel unsupported, and the server would mark it for everyone. Its job is
// ended and it is not used.
func TestAWorkerThatCannotReadHEVCIsPassedOver(t *testing.T) {
	stopped := make(chan string, 4)
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			_, _ = io.WriteString(w, `{"ID":"old-job","Decision":{}}`)
		case http.MethodDelete:
			stopped <- r.URL.Path
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer old.Close()
	info := livetv.StreamInfo{VideoCodec: livetv.VideoHEVC, Width: 1280, Height: 720, BitDepth: 8, Chroma: livetv.Chroma420}
	plan, err := hls.NewPlanner().Plan(info)
	if err != nil {
		t.Fatal(err)
	}
	r, err := hevcRouter(old.URL).Start(t.Context(), livetv.PackageRequest{IngestID: "ingest1", Info: info, Plan: plan, Input: livetvfake.NewRing().Reader})
	if limit, ok := errors.AsType[*livetv.LimitError](err); !ok || limit.Scope != livetv.LimitConversions {
		t.Fatalf("started %v on a worker that cannot read it: %v", r, err)
	}
	select {
	case path := <-stopped:
		if path != "/live/old-job" {
			t.Fatalf("stopped %s", path)
		}
	default:
		t.Fatal("its job was left running")
	}
}

// A worker that cannot keep up with a channel says that, and not that nobody
// can play it, for which the server would mark the channel for everyone.
func TestAWorkerTooSlowToConvertSaysSo(t *testing.T) {
	job := &liveJob{rendition: tooSlow{livetvfake.NewRendition("r1")}, planner: hls.NewPlanner(), scratch: hls.NewScratch(t.TempDir(), nil, nil)}
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/live/start":
			_, _ = io.WriteString(w, `{"ID":"job","Decision":{},"HEVC":true}`)
		default:
			_, _ = io.Copy(io.Discard, r.Body)
			writeLiveJSON(w, job.progress())
		}
	}))
	defer node.Close()
	info := livetv.StreamInfo{VideoCodec: livetv.VideoHEVC, Width: 1280, Height: 720, BitDepth: 8, Chroma: livetv.Chroma420}
	plan, err := hls.NewPlanner().Plan(info)
	if err != nil {
		t.Fatal(err)
	}
	r, err := hevcRouter(node.URL).Start(t.Context(), livetv.PackageRequest{IngestID: "ingest1", Info: info, Plan: plan, Input: livetvfake.NewRing().Reader})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.Done():
	case <-time.After(20 * time.Second):
		t.Fatal("it did not end")
	}
	if !errors.Is(r.Err(), livetv.ErrConversionTooSlow) {
		t.Fatalf("ended with %v", r.Err())
	}
}

// The server takes an epoch that goes back for a worker gone wrong. A rendition can be
// begun on before it has a whole segment, and begin its epoch again when its source drops
// before then: that is no epoch yet.
func TestAWorkerNamesNoEpochBeforeItsFirstSegment(t *testing.T) {
	rendition := &opening{Rendition: livetvfake.NewRendition("r1")}
	job := &liveJob{rendition: rendition, planner: hls.NewPlanner(), scratch: hls.NewScratch(t.TempDir(), nil, nil)}
	if st := job.progress(); st.Epoch != 0 {
		t.Errorf("epoch %d with nothing to play", st.Epoch)
	}
	rendition.whole = true
	if st := job.progress(); st.Epoch != 1 || len(st.Master) == 0 {
		t.Errorf("epoch %d, master %q, with a segment", st.Epoch, st.Master)
	}
	// Nor does it go back at the end, which has nothing to play either: the server
	// would not hear why it ended.
	rendition.whole = false
	if st := job.progress(); st.Epoch != 1 {
		t.Errorf("epoch %d once it ended", st.Epoch)
	}
}

// opening is a rendition in its first epoch, which has a master playlist while it has a
// whole segment.
type opening struct {
	*livetvfake.Rendition
	whole bool
}

func (*opening) Epoch() int64 { return 1 }
func (r *opening) Master() []byte {
	if !r.whole {
		return nil
	}
	return r.Rendition.Master()
}

// The server takes the bitrate a channel is ready with for good, and a player with a limit
// is let in by it. The segment that makes it ready can come while a worker answers.
func TestAWorkerIsReadyWithWhatItSays(t *testing.T) {
	rendition := &arriving{Rendition: livetvfake.NewRendition("r1"), ready: make(chan struct{})}
	job := &liveJob{rendition: rendition, planner: hls.NewPlanner(), scratch: hls.NewScratch(t.TempDir(), nil, nil)}
	for !rendition.whole {
		if st := job.progress(); st.Ready {
			t.Errorf("ready with %d bits a second", st.Stats.OutputBitrate)
		}
	}
	if st := job.progress(); !st.Ready || st.Stats.OutputBitrate != 15_000_000 {
		t.Errorf("ready %t, with %d bits a second", st.Ready, st.Stats.OutputBitrate)
	}
}

// arriving is a rendition that becomes ready just after it was asked for its stats.
type arriving struct {
	*livetvfake.Rendition
	ready chan struct{}
	whole bool
}

func (r *arriving) Ready() <-chan struct{}    { return r.ready }
func (r *arriving) Decision() livetv.Decision { return livetv.Decision{} }
func (r *arriving) Stats() livetv.RenditionStats {
	if !r.whole {
		r.whole = true
		close(r.ready)
		return livetv.RenditionStats{}
	}
	return livetv.RenditionStats{OutputBitrate: 15_000_000}
}

// tooSlow is a rendition that ended for being too slow.
type tooSlow struct{ *livetvfake.Rendition }

func (tooSlow) Err() error { return livetv.ErrConversionTooSlow }
func (tooSlow) Done() <-chan struct{} {
	done := make(chan struct{})
	close(done)
	return done
}

// Whether 4K can be converted is for the worker that would do it to say. When
// none can, the channel is too large; while one that may is only busy, it is
// not.
func TestAWorkerTooSmallToConvertSaysSo(t *testing.T) {
	t.Setenv(hls.ScratchDirEnv, "")
	cfg := &config.Config{Playback: config.PlaybackConfig{TranscodeDir: t.TempDir(), FFmpegPath: "/nonexistent", HWAccel: "none", TranscodeEnabled: true}}
	node := NewServer(newTestRuntime(cfg), nil)
	node.SetNodeKey(testSecret)
	server := httptest.NewServer(node.Handler())
	defer server.Close()
	defer func() {
		if err := node.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(3))
	small := nodepool.Node{ID: 1, URL: server.URL, Enabled: true, Healthy: true, KeyIssued: true}
	full := nodepool.Node{ID: 2, URL: "http://full.invalid", Enabled: true, Healthy: true, KeyIssued: true, MaxJobs: new(1), ActiveJobs: 1}
	info := livetv.StreamInfo{VideoCodec: livetv.VideoHEVC, Width: 3840, Height: 2160, FrameRate: 50, BitDepth: 10, Chroma: livetv.Chroma420}
	plan, err := hls.NewPlanner().Plan(info)
	if err != nil {
		t.Fatal(err)
	}
	start := func(nodes ...*nodepool.Node) error {
		pool := nodepool.NewTranscodePool()
		pool.SetNodes(nodes)
		router := hevcRouter(server.URL)
		router.Nodes = nodepool.NewPlanner(nil, pool)
		_, err := router.Start(t.Context(), livetv.PackageRequest{IngestID: "ingest1", Info: info, Plan: plan, Input: livetvfake.NewRing().Reader})
		return err
	}
	if err := start(&small); !errors.Is(err, livetv.ErrTooLargeToConvert) {
		t.Errorf("the only worker is too small: %v", err)
	}
	if limit, ok := errors.AsType[*livetv.LimitError](start(&small, &full)); !ok || limit.Scope != livetv.LimitConversions {
		t.Errorf("another worker is only busy: %v", limit)
	}
	if jobs, _ := node.reportedJobs(false); jobs != 0 {
		t.Errorf("%d jobs left on the worker", jobs)
	}
}

//go:build unix

package hls

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
	"github.com/Silo-Server/silo-server/internal/procgroup/procgrouptest"
)

// feedRing writes blocks from src into ring every interval until ctx ends.
func feedRing(ctx context.Context, ring livetv.BlockWriter, src *tsSource, interval time.Duration) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if ring.WriteBlocks(src.block(false)) != nil {
					return
				}
			}
		}
	}()
}

func startRendition(t *testing.T, p *Packager, ring *boundedRing, plan livetv.RenditionPlan, window time.Duration) *rendition {
	t.Helper()
	got, err := p.Start(t.Context(), livetv.PackageRequest{
		IngestID: "ingest1", Plan: plan, Info: livetv.StreamInfo{VideoCodec: codecH264, AudioCodec: codecAAC, Captions: livetv.CaptionServices{CEA608: 1}},
		Input: ring.Reader, Window: window,
	})
	if err != nil {
		t.Fatal(err)
	}
	return got.(*rendition)
}

func TestRenditionServesOnlyTheSegmentsItFinished(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "")
	p, _ := testPackager(t, ffmpeg.path, 0)
	ring := newBoundedRing(1 << 20)
	feedRing(t.Context(), ring, newTSSource(), 10*time.Millisecond)
	r := startRendition(t, p, ring, copyPlan(), time.Minute)

	select {
	case <-r.Ready():
	case <-time.After(20 * time.Second):
		t.Fatal("not ready")
	}
	waitFor(t, "a live edge", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.cur.segs) >= copyEdgeSegments
	})
	if r.Epoch() != 1 {
		t.Fatalf("epoch %d", r.Epoch())
	}
	master := string(r.Master())
	for _, want := range []string{"e/1/index.m3u8", `INSTREAM-ID="CC1"`, `CLOSED-CAPTIONS="cc"`} {
		if !strings.Contains(master, want) {
			t.Fatalf("master lacks %s:\n%s", want, master)
		}
	}
	pl, err := r.Playlist(t.Context(), 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(pl.Body), "#EXTINF"); n != copyEdgeSegments {
		t.Fatalf("the live edge has %d segments:\n%s", n, pl.Body)
	}
	// A copy's target duration is learned from its segments: two seconds
	// here, not a guess with room to spare, which would put a player that
	// starts three target durations from the end needlessly far behind.
	if !strings.Contains(string(pl.Body), "#EXT-X-TARGETDURATION:2\n") {
		t.Fatalf("the target does not fit the segments:\n%s", pl.Body)
	}
	if pl.WindowStart.IsZero() || pl.LiveEdge.Before(pl.WindowStart) {
		t.Fatalf("window %v to %v", pl.WindowStart, pl.LiveEdge)
	}
	lines := strings.Split(strings.TrimSpace(string(pl.Body)), "\n")
	name := lines[len(lines)-1]
	seg, err := r.OpenSegment(t.Context(), 1, name)
	if err != nil {
		t.Fatal(err)
	}
	// The tables and the keyframe that opens it, what the fake was given, and
	// the tables of the next.
	if seg.Size != (100+2+1+2)*188 || seg.ContentType != livetv.ContentTypeTS {
		t.Fatalf("segment %d bytes, %s", seg.Size, seg.ContentType)
	}
	_ = seg.Close()
	for _, bad := range []string{"ffmpeg.m3u8", "../ffmpeg.m3u8", "seg_000001.ts/../../x", "seg_999999.ts", "/etc/passwd", ""} {
		if _, err := r.OpenSegment(t.Context(), 1, bad); !errors.Is(err, livetv.ErrNotFound) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	if _, err := r.Playlist(t.Context(), 2, 0); !errors.Is(err, livetv.ErrNotFound) {
		t.Fatalf("an epoch not yet begun: %v", err)
	}
}

// gatedReader holds its reader's Next while the gate is shut.
type gatedReader struct {
	livetv.RingReader
	gate *gate
}

type gate struct {
	mu   sync.Mutex
	shut bool
	open chan struct{}
}

func (g *gate) close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.shut, g.open = true, make(chan struct{})
}

func (g *gate) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.shut {
		g.shut = false
		close(g.open)
	}
}

func (g *gatedReader) Next(ctx context.Context) ([]byte, error) {
	g.gate.mu.Lock()
	shut, open := g.gate.shut, g.gate.open
	g.gate.mu.Unlock()
	if shut {
		select {
		case <-open:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return g.RingReader.Next(ctx)
}

// The initial probe and the first HLS master precede the first caption.
// A NONE declaration would make hls.js discard all later caption data.
func TestRenditionDiscoversLateCaptionServices(t *testing.T) {
	p, _ := testPackager(t, useFakeFFmpeg(t, "").path, 0)
	ring := newBoundedRing(1 << 20)
	src := newTSSource()
	r, err := p.Start(t.Context(), livetv.PackageRequest{IngestID: "captions", Info: livetv.StreamInfo{VideoCodec: "h264", AudioCodec: "aac"},
		Plan: copyPlan(), Input: ring.Reader})
	if err != nil {
		t.Fatal(err)
	}
	_ = ring.WriteBlocks(src.block(false))
	waitFor(t, "the first master", func() bool { return r.Epoch() != 0 })
	if strings.Contains(string(r.Master()), "CLOSED-CAPTIONS") || len(r.Inventory().Captions) != 0 {
		t.Errorf("premature caption declaration: %s", r.Master())
	}
	// A field-two CEA-608 command, then a DTVCC service 2 block.
	src.video = []byte{0, 0, 1, 6, 4, 20, 0xb5, 0, 0x31, 'G', 'A', '9', '4', 3, 0xc3, 0xff,
		0xfd, 0x94, 0x20, 0xff, 2, 0x41, 0xfe, 0x60, 0, 0xff, 0x80}
	_ = ring.WriteBlocks(src.block(false))
	_ = ring.WriteBlocks(src.block(false)) // a picture goes on once the next begins
	waitFor(t, "the next segment", func() bool {
		pl, err := r.Playlist(t.Context(), 1, time.Minute)
		return err == nil && bytes.Contains(pl.Body, []byte("seg_000002.ts"))
	})
	master := string(r.Master())
	if got := strings.Join(r.Inventory().Captions, ","); got != "CC3,SERVICE2" ||
		!strings.Contains(master, `INSTREAM-ID="CC3"`) || !strings.Contains(master, `INSTREAM-ID="SERVICE2"`) {
		t.Fatalf("caption inventory %q, master %s", got, master)
	}
}

func TestALappedReaderStartsANewRun(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "")
	p, scratch := testPackager(t, ffmpeg.path, 0)
	src := newTSSource()
	// Room for 30 blocks: more than a new epoch needs to start, as the
	// real ring holds seconds.
	ring := newBoundedRing(30 * 100 * 188)
	g := &gate{}
	var mu sync.Mutex
	readers := 0
	input := func() livetv.RingReader {
		mu.Lock()
		readers++
		mu.Unlock()
		return &gatedReader{RingReader: ring.Reader(), gate: g}
	}
	for range 3 {
		_ = ring.WriteBlocks(src.block(false))
	}
	got, err := p.Start(t.Context(), livetv.PackageRequest{IngestID: "ingest1", Plan: copyPlan(), Input: input, Window: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	r := got.(*rendition)
	waitFor(t, "the first epoch", func() bool { return r.Epoch() == 1 })
	r.mu.Lock()
	first := r.cur
	r.mu.Unlock()

	// The reader is held while the writer goes on, four times the ring's
	// size: it is lapped.
	g.close()
	for range 120 {
		_ = ring.WriteBlocks(src.block(false))
	}
	g.release()
	feedRing(t.Context(), ring, src, 20*time.Millisecond)
	waitFor(t, "a run after the lap", func() bool { return servedRun(r) >= 2 })
	mu.Lock()
	if readers < 2 {
		t.Fatalf("%d readers: the new run needs a reader of its own", readers)
	}
	mu.Unlock()
	if err := scratch.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if pl, err := r.Playlist(t.Context(), first.n, time.Minute); err != nil || !strings.Contains(string(pl.Body), "seg_000001.ts") {
		t.Fatalf("the playlist does not go on after the lap: %v\n%s", err, pl.Body)
	}
	_ = bytesOf(t, r, first.n, "seg_000001.ts")
}

func TestKilledPackagerStartsAgainAndLeavesNoProcess(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "")
	p, _ := testPackager(t, ffmpeg.path, 0)
	ring := newBoundedRing(1 << 20)
	feedRing(t.Context(), ring, newTSSource(), 10*time.Millisecond)
	r := startRendition(t, p, ring, copyPlan(), time.Minute)
	waitFor(t, "the first epoch", func() bool { return r.Epoch() == 1 })

	first := ffmpeg.lastPID(t)
	if err := syscall.Kill(first, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the next run", func() bool { return servedRun(r) >= 2 })
	if ffmpeg.starts() < 2 || ffmpeg.lastPID(t) == first {
		t.Fatalf("no second process (%d starts)", ffmpeg.starts())
	}
	second := ffmpeg.lastPID(t)
	if err := r.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	requireExited(t, second)
	requireGone(t, r.dirOf())
	if r.Err() != nil {
		t.Fatalf("a stopped rendition ends without error: %v", r.Err())
	}
}

func TestEveryWayOfEndingLeavesNothingBehind(t *testing.T) {
	for _, how := range []string{"stop", "context", "close", "ring closed"} {
		t.Run(how, func(t *testing.T) {
			ffmpeg := useFakeFFmpeg(t, "")
			p, scratch := testPackager(t, ffmpeg.path, 0)
			ring := newBoundedRing(1 << 20)
			feedRing(t.Context(), ring, newTSSource(), 10*time.Millisecond)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			got, err := p.Start(ctx, livetv.PackageRequest{IngestID: "ingest1", Plan: copyPlan(), Input: ring.Reader, Window: time.Minute})
			if err != nil {
				t.Fatal(err)
			}
			r := got.(*rendition)
			waitFor(t, "the first epoch", func() bool { return r.Epoch() == 1 })
			pid := ffmpeg.lastPID(t)

			var wantErr error
			switch how {
			case "stop":
				if err := r.Stop(t.Context()); err != nil {
					t.Fatal(err)
				}
			case "context":
				cancel()
				wantErr = context.Canceled
			case "close":
				if err := p.Close(t.Context()); err != nil {
					t.Fatal(err)
				}
				if _, err := p.Start(t.Context(), livetv.PackageRequest{IngestID: "ingest2", Plan: copyPlan(), Input: ring.Reader}); !errors.Is(err, livetv.ErrNotAvailable) {
					t.Fatalf("a start after close: %v", err)
				}
			case "ring closed":
				ring.Close()
				wantErr = livetv.ErrIngestEnded
			}
			waitDone(t, r)
			requireExited(t, pid)
			requireGone(t, filepath.Join(scratch.Root(), "ingest1"))
			if !errors.Is(r.Err(), wantErr) || (wantErr == nil && r.Err() != nil) {
				t.Fatalf("ended with %v, want %v", r.Err(), wantErr)
			}
			if _, err := r.Playlist(t.Context(), 1, 0); !errors.Is(err, livetv.ErrIngestEnded) {
				t.Fatalf("a fetch after the end: %v", err)
			}
			if p.running() != 0 {
				t.Fatalf("%d renditions still running", p.running())
			}
		})
	}
}

// syncBuffer is a log destination tests can read while it is written.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestPackagerThatKeepsFailingEndsAndItsMessagesAreScrubbed(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "exit")
	p, _ := testPackager(t, ffmpeg.path, 0)
	var logs syncBuffer
	p.cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	ring := newBoundedRing(1 << 20)
	feedRing(t.Context(), ring, newTSSource(), 10*time.Millisecond)
	r := startRendition(t, p, ring, copyPlan(), time.Minute)
	waitDone(t, r)
	if !errors.Is(r.Err(), livetv.ErrPackagerFailed) {
		t.Fatalf("ended with %v", r.Err())
	}
	if got := ffmpeg.starts(); got != restartBudget+1 {
		t.Fatalf("%d starts, want %d", got, restartBudget+1)
	}
	out := logs.String() + r.Err().Error()
	if strings.Contains(out, "203.0.113.9") || strings.Contains(out, "secret") || strings.Contains(out, "http:") {
		t.Fatalf("an address reached the log:\n%s", out)
	}
	if !strings.Contains(out, "Invalid data found") {
		t.Fatalf("the reason did not reach the log:\n%s", out)
	}
	select {
	case <-r.Ready():
	default:
		t.Fatal("Ready stays open after the rendition ended")
	}
}

// A packager that stops taking input, without exiting, is restarted, and
// one that keeps doing it ends the rendition.
func TestPackagerThatStopsReadingIsRestarted(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "hang")
	old := firstSegmentTimeout
	firstSegmentTimeout = 300 * time.Millisecond
	t.Cleanup(func() { firstSegmentTimeout = old })
	p, _ := testPackager(t, ffmpeg.path, 0)
	ring := newBoundedRing(1 << 20)
	feedRing(t.Context(), ring, newTSSource(), 10*time.Millisecond)
	r := startRendition(t, p, ring, copyPlan(), time.Minute)
	waitDone(t, r)
	r.mu.Lock()
	epochs := r.nextRun
	r.mu.Unlock()
	if !errors.Is(r.Err(), livetv.ErrPackagerFailed) || epochs != int64(restartBudget+1) {
		t.Fatalf("ended with %v after %d epochs", r.Err(), epochs)
	}
}

func TestStreamChanges(t *testing.T) {
	mpeg2 := []testStream{{ptype: 0x02, pid: testVideoPID}, {ptype: 0x81, pid: testAudioPID}}
	hevc := hevcProgram()
	videoOnly := []testStream{{ptype: 0x1B, pid: testVideoPID}}
	audioOnly := []testStream{{ptype: 0x0F, pid: testAudioPID}}
	transcode := livetv.RenditionPlan{VideoCodec: codecH264, AudioCodec: codecAAC, AudioChannels: 2}
	noAudio := livetv.RenditionPlan{VideoCodec: codecH264, VideoCopy: true}
	for _, tc := range []struct {
		name     string
		plan     livetv.RenditionPlan
		streams  []testStream // nil: a clock discontinuity instead
		newEpoch bool
		ends     error
	}{
		{name: "clock discontinuity", plan: copyPlan()},
		{name: "copied H.264 becomes MPEG-2", plan: copyPlan(), streams: mpeg2, ends: livetv.ErrStreamChanged},
		{name: "transcoded H.264 becomes MPEG-2", plan: transcode, streams: mpeg2},
		{name: "copied H.264 becomes H.265", plan: copyPlan(), streams: hevc, ends: livetv.ErrStreamChanged},
		{name: "the picture goes", plan: transcode, streams: audioOnly, ends: livetv.ErrPackagerFailed},
		{name: "audio goes", plan: copyPlan(), streams: videoOnly, newEpoch: true},
		{name: "audio comes to a plan without", plan: noAudio, streams: h264Program(), ends: livetv.ErrStreamChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ffmpeg := useFakeFFmpeg(t, "")
			p, _ := testPackager(t, ffmpeg.path, 0)
			ring := newBoundedRing(1 << 20)
			src := newTSSource()
			if tc.plan.AudioCodec == "" {
				src.streams = videoOnly
			}
			for range livetv.LiveEdgeSegments {
				_ = ring.WriteBlocks(src.block(false))
			}
			r := startRendition(t, p, ring, tc.plan, time.Hour)
			waitFor(t, "the first epoch", func() bool { return r.Epoch() == 1 })

			discontinuity := tc.streams == nil
			if !discontinuity {
				src.streams = tc.streams
			}
			_ = ring.WriteBlocks(src.block(discontinuity))
			// Slower than the playlist is read, so the new epoch's first
			// segment is still listed when it is.
			feedRing(t.Context(), ring, src, 40*time.Millisecond)
			if tc.ends != nil {
				waitDone(t, r)
				if !errors.Is(r.Err(), tc.ends) {
					t.Fatalf("ended with %v, want %v", r.Err(), tc.ends)
				}
				return
			}
			waitFor(t, "a new run", func() bool { return servedRun(r) == 2 })
			// Players set up for audio cannot go on without it.
			epoch := int64(1)
			if tc.newEpoch {
				epoch = 2
				if _, err := r.Playlist(t.Context(), 1, 0); !errors.Is(err, livetv.ErrEpochRetired) {
					t.Fatalf("the epoch before: %v", err)
				}
			}
			if got := r.Epoch(); got != epoch {
				t.Fatalf("epoch %d, want %d", got, epoch)
			}
			// The new run began at the change: its first segment starts with
			// the tables, then the packet that changed.
			seg, err := r.OpenSegment(t.Context(), epoch, segmentsOfRun(r, 2)[0])
			if err != nil {
				t.Fatal(err)
			}
			head := make([]byte, 188)
			_, err = seg.Read(head)
			_ = seg.Close()
			if err != nil || !startsWithPAT(head) {
				t.Fatalf("the new run does not start with the tables (%v)", err)
			}
		})
	}
}

// Input that is no transport stream may be one again: the packager failed, and
// the server has not learned that it cannot play the channel.
func TestInputThatIsNotATransportStreamFails(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "stall")
	p, _ := testPackager(t, ffmpeg.path, 0)
	ring := newBoundedRing(1 << 20)
	r := startRendition(t, p, ring, copyPlan(), time.Minute)
	page := bytes.Repeat([]byte("<html>not a stream</html>\n"), 18800/26+1)[:18800]
	go func() {
		for {
			select {
			case <-r.Done():
				return
			case <-time.After(10 * time.Millisecond):
				_ = ring.WriteBlocks(page)
			}
		}
	}()
	waitDone(t, r)
	if !errors.Is(r.Err(), livetv.ErrPackagerFailed) || errors.Is(r.Err(), livetv.ErrUnsupportedSource) {
		t.Fatalf("ended with %v", r.Err())
	}
}

func TestStartRefusesWhatCannotBePackaged(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "")
	p, _ := testPackager(t, ffmpeg.path, 0)
	ring := newBoundedRing(1 << 20)
	for _, req := range []livetv.PackageRequest{
		{IngestID: "../escape", Plan: copyPlan(), Input: ring.Reader},
		{IngestID: "ingest1", Plan: copyPlan()},
		{IngestID: "ingest1", Plan: livetv.RenditionPlan{VideoCodec: "hevc"}, Input: ring.Reader}, // an H.265 encode
	} {
		if _, err := p.Start(t.Context(), req); !errors.Is(err, livetv.ErrInvalid) {
			t.Fatalf("%+v: %v", req.IngestID, err)
		}
	}
}

func requireExited(t *testing.T, pid int) {
	t.Helper()
	procgrouptest.RequireExited(t, pid)
}

// An FFmpeg path that is a wrapper running the real binary as a child:
// stopping the rendition ends the child too.
func TestStopEndsAWrappersChild(t *testing.T) {
	wrapper := procgrouptest.WriteWrapper(t, "ffmpeg")
	p, _ := testPackager(t, wrapper.Path, 0)
	ring := newBoundedRing(1 << 20)
	r := startRendition(t, p, ring, copyPlan(), time.Minute)
	child := wrapper.ChildPID(t)
	if err := r.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	procgrouptest.RequireExited(t, child)
	requireGone(t, r.dirOf())
}

// A Close that comes while Start is still resolving the encoder stops the
// rendition being started, which Start then reports.
func TestCloseDuringStartStopsTheStartingRendition(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "")
	p, scratch := testPackager(t, ffmpeg.path, 0)
	resolving, released := make(chan struct{}), make(chan struct{})
	// The encoder probe lasts until its context ends, which Close does.
	p.cfg.Encoder = func(ctx context.Context) (Encoder, func()) {
		close(resolving)
		<-ctx.Done()
		return Encoder{Backend: BackendNone}, func() { close(released) }
	}
	ring := newBoundedRing(1 << 20)
	started := make(chan error, 1)
	go func() {
		plan := livetv.RenditionPlan{VideoCodec: codecH264, AudioCodec: codecAAC, AudioChannels: 2}
		_, err := p.Start(t.Context(), livetv.PackageRequest{IngestID: "ingest1", Plan: plan, Input: ring.Reader})
		started <- err
	}()
	<-resolving
	closed := make(chan error, 1)
	go func() { closed <- p.Close(t.Context()) }()
	if err := <-started; err == nil {
		t.Fatal("Start succeeded after Close")
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	<-released
	if p.running() != 0 {
		t.Fatalf("%d renditions running", p.running())
	}
	requireGone(t, filepath.Join(scratch.Root(), "ingest1"))
}

// A copy whose first epoch begins on a program that is no longer H.264 (the
// reader started after the change) ends as a change seen mid-epoch does.
func TestAnEpochsFirstProgramMustFitThePlan(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "")
	p, _ := testPackager(t, ffmpeg.path, 0)
	ring := newBoundedRing(1 << 20)
	src := newTSSource()
	src.streams = []testStream{{ptype: 0x02, pid: testVideoPID}, {ptype: 0x0F, pid: testAudioPID}}
	feedRing(t.Context(), ring, src, 10*time.Millisecond)
	r := startRendition(t, p, ring, copyPlan(), time.Minute)
	waitDone(t, r)
	if !errors.Is(r.Err(), livetv.ErrStreamChanged) {
		t.Fatalf("ended with %v", r.Err())
	}
}

// A stream that jumps its clock after every segment restarts within the
// budget, with backoff, and then ends: it does not spin FFmpeg for ever.
func TestAStreamThatKeepsJumpingEndsOnTheRestartBudget(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "")
	p, _ := testPackager(t, ffmpeg.path, 0)
	restartBackoff = []time.Duration{0, 0, 20 * time.Millisecond, 40 * time.Millisecond}
	ring := newBoundedRing(1 << 20)
	src := newTSSource()
	r := startRendition(t, p, ring, copyPlan(), time.Minute)
	began := time.Now()
	go func() {
		for i := 0; ; i++ {
			select {
			case <-r.Done():
				return
			case <-time.After(15 * time.Millisecond):
			}
			// A segment, then a jump.
			_ = ring.WriteBlocks(src.block(i%2 == 1))
		}
	}()
	waitDone(t, r)
	if !errors.Is(r.Err(), livetv.ErrPackagerFailed) {
		t.Fatalf("ended with %v", r.Err())
	}
	r.mu.Lock()
	epochs := r.nextRun
	r.mu.Unlock()
	if epochs != int64(restartBudget+1) {
		t.Fatalf("%d epochs, want %d", epochs, restartBudget+1)
	}
	if !strings.Contains(r.Err().Error(), "clock kept jumping") {
		t.Fatalf("the reason is not said: %v", r.Err())
	}
	if spent := time.Since(began); spent < 20*time.Millisecond+5*40*time.Millisecond {
		t.Fatalf("no backoff: the budget was spent in %s", spent)
	}
}

// A playlist's target duration never changes within an epoch: a segment
// longer than it ends the epoch, and the next one declares room for it, up
// to the cap; a copy that outgrows the cap again is planned again as a
// transcode.
func TestTheTargetDurationNeverChangesWithinAnEpoch(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "long")
	p, _ := testPackager(t, ffmpeg.path, 0)
	ring := newBoundedRing(1 << 20)
	src := newTSSource()
	r := startRendition(t, p, ring, copyPlan(), time.Hour)
	// Slower than the playlist is read, so each long segment is seen before
	// FFmpeg's own short playlist lets it go.
	feedRing(t.Context(), ring, src, 150*time.Millisecond)
	targets := map[int64]map[string]bool{}
	for deadline := time.Now().Add(20 * time.Second); !isClosed(r.Done()); {
		if time.Now().After(deadline) {
			t.Fatalf("the copy was not given up; target durations by epoch: %v", targets)
		}
		if epoch := r.Epoch(); epoch > 0 {
			if target, ok := servedTarget(t, r, epoch); ok {
				if targets[epoch] == nil {
					targets[epoch] = map[string]bool{}
				}
				targets[epoch][target] = true
			}
		}
		time.Sleep(5 * time.Millisecond) //nolint:forbidigo // samples the target while the rendition runs
	}
	if len(targets) != 2 || len(targets[1]) != 1 || !targets[2][strconv.Itoa(copyTargetMax)] || len(targets[2]) != 1 {
		t.Fatalf("target durations by epoch: %v; the next epoch should make room up to the cap", targets)
	}
	// The next epoch's third segment is as long: the copy is given up.
	if !errors.Is(r.Err(), livetv.ErrStreamChanged) || !errors.Is(r.Err(), errKeyframesTooFar) {
		t.Fatalf("ended with %v", r.Err())
	}
}

// Copied H.264 that turns out unable to be copied (it can code fields, or
// its groups of pictures are open) ends the rendition so the hub plans
// again, and the plan made again is a transcode.
func TestVideoThatCannotBeCopiedIsPlannedAgainAsATranscode(t *testing.T) {
	for _, tc := range []struct {
		name string
		au   []byte
	}{
		{"fields", h264AccessUnit(spsFields, false, false)},
		{"open groups of pictures", h264AccessUnit(spsFrames, false, true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ffmpeg := useFakeFFmpeg(t, "")
			p, _ := testPackager(t, ffmpeg.path, 0)
			info := livetv.StreamInfo{VideoCodec: "h264", Width: 16, Height: 16, AudioCodec: "aac", BitDepth: 8, Chroma: livetv.Chroma420}
			plan, _ := p.cfg.Planner.Plan(info)
			if !plan.VideoCopy {
				t.Fatal("not planned as a copy")
			}
			ring := newBoundedRing(1 << 20)
			got, err := p.Start(t.Context(), livetv.PackageRequest{IngestID: "ingest1", Plan: plan, Info: info, Input: ring.Reader})
			if err != nil {
				t.Fatal(err)
			}
			r := got.(*rendition)
			src := newTSSource()
			src.video = tc.au
			feedRing(t.Context(), ring, src, 10*time.Millisecond)
			waitDone(t, r)
			if !errors.Is(r.Err(), livetv.ErrStreamChanged) {
				t.Fatalf("ended with %v", r.Err())
			}
			if again, _ := p.cfg.Planner.Plan(info); again.VideoCopy {
				t.Fatal("planned as a copy again")
			}
		})
	}
	t.Run("closed 8-bit frames are copied on", func(t *testing.T) {
		ffmpeg := useFakeFFmpeg(t, "")
		p, _ := testPackager(t, ffmpeg.path, 0)
		ring := newBoundedRing(1 << 20)
		src := newTSSource()
		src.video = h264AccessUnit(spsFrames, true, true)
		feedRing(t.Context(), ring, src, 10*time.Millisecond)
		r := startRendition(t, p, ring, copyPlan(), time.Minute)
		waitFor(t, "segments", func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.cur != nil && len(r.cur.segs) >= 5
		})
	})
}

// The stall clock runs on input only: a packager that is given input again
// after the upstream paused longer than the stall limit is not killed for
// the pause.
func TestAPauseUpstreamIsNotAStall(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "slow")
	// Set, and restored, around the packager: its cleanup ends the
	// renditions that read them before this one puts them back.
	oldFirst, oldIdle := firstSegmentTimeout, idleInput
	firstSegmentTimeout, idleInput = 300*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { firstSegmentTimeout, idleInput = oldFirst, oldIdle })
	p, _ := testPackager(t, ffmpeg.path, 0)
	ring := newBoundedRing(1 << 20)
	r := startRendition(t, p, ring, copyPlan(), time.Minute)
	time.Sleep(600 * time.Millisecond) //nolint:forbidigo // the upstream pause being tested
	feedRing(t.Context(), ring, newTSSource(), 40*time.Millisecond)
	waitFor(t, "the first segment", func() bool { return r.Epoch() == 1 })
	time.Sleep(500 * time.Millisecond) //nolint:forbidigo // room for a wrong kill to show
	if ffmpeg.starts() != 1 || r.Epoch() != 1 {
		t.Fatalf("killed for the pause: %d starts, epoch %d", ffmpeg.starts(), r.Epoch())
	}
}

// Close stops every rendition at once, and nothing starts after it.
func TestCloseStopsEveryRenditionAtOnceAndNothingAfter(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "")
	p, _ := testPackager(t, ffmpeg.path, 0)
	// Each rendition takes 300 ms to end once stopped, as one whose
	// process is slow to die does.
	p.cfg.Encoder = func(ctx context.Context) (Encoder, func()) {
		return Encoder{Backend: BackendNone}, func() { time.Sleep(300 * time.Millisecond) } //nolint:forbidigo // a slow end
	}
	var logs syncBuffer
	p.cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	transcode := livetv.RenditionPlan{VideoCodec: codecH264, AudioCodec: codecAAC, AudioChannels: 2}
	for _, id := range []string{"ingesta", "ingestb", "ingestc"} {
		ring := newBoundedRing(1 << 20)
		feedRing(t.Context(), ring, newTSSource(), 10*time.Millisecond)
		if _, err := p.Start(t.Context(), livetv.PackageRequest{IngestID: id, Plan: transcode, Input: ring.Reader}); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "every process", func() bool { return ffmpeg.starts() >= 3 })
	ctx, cancel := context.WithTimeout(t.Context(), 600*time.Millisecond)
	defer cancel()
	if err := p.Close(ctx); err != nil {
		t.Fatalf("Close did not stop three slow renditions at once: %v", err)
	}
	starts := ffmpeg.starts()
	time.Sleep(300 * time.Millisecond) //nolint:forbidigo // room for a late start to show
	if ffmpeg.starts() != starts || strings.Contains(logs.String(), "epoch failed") {
		t.Fatalf("something started or failed after Close:\n%s", logs.String())
	}
}

// A hardware encoder that fails gives its device back when the rendition
// falls back to the CPU, not when the rendition ends.
func TestAFailedHardwareEncoderGivesItsDeviceBack(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "exitonce")
	p, _ := testPackager(t, ffmpeg.path, 0)
	released := make(chan struct{})
	p.cfg.Encoder = func(context.Context) (Encoder, func()) {
		return Encoder{Backend: BackendNVENC}, func() { close(released) }
	}
	ring := newBoundedRing(1 << 20)
	feedRing(t.Context(), ring, newTSSource(), 10*time.Millisecond)
	transcode := livetv.RenditionPlan{VideoCodec: codecH264, AudioCodec: codecAAC, AudioChannels: 2}
	r := startRendition(t, p, ring, transcode, time.Minute)
	waitFor(t, "the run on the CPU", func() bool { return servedRun(r) == 2 })
	select {
	case <-released:
	default:
		t.Fatal("the device is still held")
	}
	if r.currentEncoder().hardware() {
		t.Fatal("still on the hardware encoder")
	}
}

// A wrapper that exits by itself, leaving the real binary running, does
// not leave it running.
func TestAWrapperThatExitsLeavesNoChild(t *testing.T) {
	wrapper := procgrouptest.WriteExitingWrapper(t, "ffmpeg")
	p, _ := testPackager(t, wrapper.Path, 0)
	ring := newBoundedRing(1 << 20)
	r := startRendition(t, p, ring, copyPlan(), time.Minute)
	procgrouptest.RequireExited(t, wrapper.ChildPID(t))
	_ = r.Stop(t.Context())
}

// servedTarget is the target duration of an epoch's playlist, checked
// against every segment it lists.
func servedTarget(t *testing.T, r *rendition, epoch int64) (string, bool) {
	t.Helper()
	pl, err := r.Playlist(t.Context(), epoch, time.Hour)
	if err != nil {
		return "", false
	}
	target := strings.SplitN(strings.SplitN(string(pl.Body), "#EXT-X-TARGETDURATION:", 2)[1], "\n", 2)[0]
	want, _ := strconv.Atoi(target)
	for _, line := range strings.Split(string(pl.Body), "\n") {
		if d, ok := strings.CutPrefix(line, "#EXTINF:"); ok {
			var secs float64
			_, _ = fmt.Sscanf(d, "%f,", &secs)
			if int(math.Round(secs)) > want {
				t.Fatalf("a %.1f s segment in a playlist whose target is %s", secs, target)
			}
		}
	}
	return target, true
}

// When a stop and the process's exit come together, the exit watchEpoch
// takes is reported as taken, so runEpoch does not wait the kill grace for
// an exit that will not come again.
func TestAStopThatMeetsTheExitWaitsForNothing(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "")
	p, _ := testPackager(t, ffmpeg.path, 0)
	r := newRendition(t.Context(), p, livetv.PackageRequest{IngestID: "ingest1", Plan: copyPlan()})
	r.cancel(errStopRequested)
	ep, err := r.newEpoch()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ep.root.Close() }()
	var lastInput, writeStart atomic.Int64
	for range 100 {
		exited := make(chan error, 1)
		exited <- nil
		res := r.watchEpoch(ep, nil, exited, make(chan feedResult), newStderrLog(p.cfg.Logger), &lastInput, &writeStart)
		if res.exited != (len(exited) == 0) {
			t.Fatalf("exit taken %t, reported %t", len(exited) == 0, res.exited)
		}
	}
}

// FFmpeg is not given a path another process could redirect: an epoch
// directory swapped for a link after the scratch made it does not move
// FFmpeg's writes.
func TestASwappedEpochDirectoryDoesNotMoveFFmpegsWrites(t *testing.T) {
	if !procFD() {
		t.Skip("FFmpeg is given a checked path where /proc is not mounted")
	}
	ffmpeg := useFakeFFmpeg(t, "slow")
	p, _ := testPackager(t, ffmpeg.path, 0)
	ring := newBoundedRing(1 << 20)
	r := startRendition(t, p, ring, copyPlan(), time.Minute)
	epoch := filepath.Join(r.dirOf(), "1")
	outside := t.TempDir()
	if err := os.Rename(epoch, epoch+"moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, epoch); err != nil {
		t.Fatal(err)
	}
	feedRing(t.Context(), ring, newTSSource(), 20*time.Millisecond)
	waitFor(t, "a segment in the epoch the scratch made", func() bool { return r.Epoch() == 1 })
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("FFmpeg wrote where the link points: %v", entries)
	}
}

// Converting 4K takes four processors, or a hardware encoder. A server with
// less says so at once, and leaves nothing behind.
func TestASmallServerRefusesToConvert4K(t *testing.T) {
	light := livetv.RenditionPlan{VideoCodec: codecH264, Width: 1280, Height: 720, Light: true}
	usual := livetv.RenditionPlan{VideoCodec: codecH264, Width: 1920, Height: 1080}
	for _, tc := range []struct {
		name       string
		plan       livetv.RenditionPlan
		processors int
		encoder    string
		refused    bool
	}{
		{"three processors", light, 3, BackendNone, true},
		{"three processors and a hardware encoder", light, 3, BackendNVENC, false},
		{"four processors", light, 4, BackendNone, false},
		{"three processors for 1080p", usual, 3, BackendNone, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ffmpeg := useFakeFFmpeg(t, "")
			p, _ := testPackager(t, ffmpeg.path, 0)
			var held atomic.Int32
			p.cfg.Encoder = func(context.Context) (Encoder, func()) {
				held.Add(1)
				return Encoder{Backend: tc.encoder}, func() { held.Add(-1) }
			}
			defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(tc.processors))
			_, err := p.Start(t.Context(), livetv.PackageRequest{IngestID: "ingest1", Plan: tc.plan, Input: newBoundedRing(1 << 20).Reader, Window: time.Minute})
			if errors.Is(err, livetv.ErrTooLargeToConvert) != tc.refused || (err != nil) != tc.refused {
				t.Fatalf("answered %v, want refused %t", err, tc.refused)
			}
			if tc.refused && (held.Load() != 0 || p.running() != 0) {
				t.Errorf("a refused conversion holds %d encoders, and %d run", held.Load(), p.running())
			}
		})
	}
}

// The channel a hardware encoder hung on is not given to it again, but the next
// one is, for the fault may be the channel's. When it hangs on that too, every
// other channel is spared it. All viewers give up before the CPU has made
// anything, or has shown that it makes nothing.
func TestAFailedHardwareEncoderIsPassedOverByTheNextRenditions(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "stall")
	old := firstSegmentTimeout
	firstSegmentTimeout = 2 * time.Second
	t.Cleanup(func() { firstSegmentTimeout = old })
	p, _ := testPackager(t, ffmpeg.path, 0)
	var released atomic.Int32
	p.cfg.Encoder = func(context.Context) (Encoder, func()) {
		return Encoder{Backend: BackendNVENC, Device: "0"}, func() { released.Add(1) }
	}
	for i, start := range []struct {
		channel  string
		hardware bool
	}{{"one", true}, {"one", false}, {"two", true}, {"three", false}, {"two", false}} {
		r := startChannel(t, p, start.channel)
		if hardware := r.currentEncoder().hardware(); hardware != start.hardware {
			t.Fatalf("start %d, of channel %s, is on the hardware encoder: %t, want %t", i+1, start.channel, hardware, start.hardware)
		}
		waitFor(t, "the device given back", func() bool { return released.Load() == int32(i+1) })
		if err := r.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

// startChannel starts a conversion of a channel that has pictures.
func startChannel(t *testing.T, p *Packager, channel string) *rendition {
	t.Helper()
	ring, src := newBoundedRing(1<<20), newTSSource()
	src.video = h264AccessUnit(spsFrames, true, false)
	feedRing(t.Context(), ring, src, 10*time.Millisecond)
	r, err := p.Start(t.Context(), livetv.PackageRequest{IngestID: "ingest-" + channel, Plan: convertedPlan(), Info: livetv.StreamInfo{ChannelID: channel}, Input: ring.Reader})
	if err != nil {
		t.Fatal(err)
	}
	return r.(*rendition)
}

// A channel that failed on the hardware encoder and then, started again, fails
// on the CPU alone was at fault itself.
func TestAChannelTheCPUFailsOnTooIsHeldAgainstNoEncoder(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "stall")
	old := firstSegmentTimeout
	firstSegmentTimeout = 400 * time.Millisecond
	t.Cleanup(func() { firstSegmentTimeout = old })
	p, _ := testPackager(t, ffmpeg.path, 0)
	encoder := Encoder{Backend: BackendNVENC, Device: "0"}
	p.cfg.Encoder = func(context.Context) (Encoder, func()) { return encoder, func() {} }
	p.hardwareFailed(encoder, "broken")
	p.hardwareFailed(encoder, "another")
	if startChannel(t, p, "broken").currentEncoder().hardware() {
		t.Fatal("the channel is on the hardware encoder it failed on")
	}
	waitFor(t, "a failed run on the CPU", func() bool { return ffmpeg.starts() >= 2 })
	if p.passesOver(encoder, "good") {
		t.Error("a good channel is kept off the hardware encoder")
	}
}

// A segment from the hardware encoder shows that it works: what it failed on
// before keeps no other channel off it.
func TestASegmentShowsThatTheHardwareEncoderWorks(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "")
	p, _ := testPackager(t, ffmpeg.path, 0)
	encoder := Encoder{Backend: BackendNVENC, Device: "0"}
	p.cfg.Encoder = func(context.Context) (Encoder, func()) { return encoder, func() {} }
	startChannel(t, p, "plays")
	p.hardwareFailed(encoder, "one")
	p.hardwareFailed(encoder, "two")
	waitFor(t, "the hardware encoder in use again", func() bool { return !p.passesOver(encoder, "good") })
	if !p.passesOver(encoder, "one") {
		t.Error("the channel it failed on is given to it again")
	}
}

// An encoder that failed on two channels is passed over for ten minutes from the
// second failure, however long before that the first one was.
func TestAHardwareEncoderIsPassedOverForTenMinutes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := NewPackager(Config{})
		encoder := Encoder{Backend: BackendNVENC, Device: "0"}
		over := func(channel string, want bool, when string) {
			t.Helper()
			if p.passesOver(encoder, channel) != want {
				t.Errorf("%s: channel %s is passed over: %t, want %t", when, channel, !want, want)
			}
		}
		p.hardwareFailed(encoder, "one")
		p.hardwareFailed(encoder, "one")
		over("other", false, "after one channel failed twice")
		time.Sleep(hwFailureMemory - time.Minute) //nolint:forbidigo // moves the test's fake clock
		p.hardwareFailed(encoder, "two")
		time.Sleep(hwFailureMemory - time.Minute) //nolint:forbidigo // moves the test's fake clock
		over("other", true, "nine minutes after the second")
		time.Sleep(2 * time.Minute) //nolint:forbidigo // moves the test's fake clock
		over("other", false, "eleven minutes after it")
		over("two", false, "eleven minutes after it")
		p.hardwareFailed(encoder, "three")
		over("other", false, "after the first failure since")
	})
}

// A channel nothing can be made of, or whose pictures are gone while its sound
// goes on, is not the hardware encoder's fault. Other channels go on using it,
// and so does this one while no encoder could do better.
func TestABrokenChannelIsNotBlamedOnTheHardwareEncoder(t *testing.T) {
	for _, tc := range []struct {
		name     string
		pictures []byte
		hardware bool
	}{
		{"nothing can be made of it", h264AccessUnit(spsFrames, true, false), false},
		{"its pictures are gone", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ffmpeg := useFakeFFmpeg(t, "stall")
			old := firstSegmentTimeout
			firstSegmentTimeout = 400 * time.Millisecond
			t.Cleanup(func() { firstSegmentTimeout = old })
			p, _ := testPackager(t, ffmpeg.path, 0)
			encoder := Encoder{Backend: BackendNVENC, Device: "0"}
			p.cfg.Encoder = func(context.Context) (Encoder, func()) { return encoder, func() {} }
			ring, src := newBoundedRing(1<<20), newTSSource()
			src.video = tc.pictures
			feedRing(t.Context(), ring, src, 10*time.Millisecond)
			r := startRendition(t, p, ring, convertedPlan(), time.Minute)
			waitFor(t, "two failed runs", func() bool { return ffmpeg.starts() >= 3 })
			if p.passesOver(encoder, r.req.Info.ChannelID) {
				t.Error("the channel is held against the hardware encoder")
			}
			if got := r.currentEncoder().hardware(); got != tc.hardware {
				t.Errorf("the channel is on the hardware encoder: %t, want %t", got, tc.hardware)
			}
		})
	}
}

// Segments a stream claims are enormous do not become the epoch's target,
// which also sets how long a stall and a leaving segment's grace may be:
// the target stays within copyTargetMax, and a copy that cannot fit is
// planned again as a transcode.
func TestALearnedTargetHasACeiling(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "huge")
	p, _ := testPackager(t, ffmpeg.path, 0)
	ring := newBoundedRing(1 << 20)
	feedRing(t.Context(), ring, newTSSource(), 10*time.Millisecond)
	r := startRendition(t, p, ring, copyPlan(), time.Minute)
	for !isClosed(r.Done()) {
		r.mu.Lock()
		for _, e := range []*epochState{r.cur, r.pending} {
			if e != nil && e.target > copyTargetMax {
				r.mu.Unlock()
				t.Fatalf("an epoch's target is %d s", e.target)
			}
		}
		r.mu.Unlock()
		time.Sleep(5 * time.Millisecond) //nolint:forbidigo // samples the target while the rendition runs
	}
	if !errors.Is(r.Err(), livetv.ErrStreamChanged) {
		t.Fatalf("ended with %v", r.Err())
	}
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// Copied audio that turns out to be more than a copy may pass (5.1 where the
// stream was read as stereo) ends the rendition so the hub plans again, and
// the plan made again converts the audio, saying why, and copies the video.
func TestAudioThatCannotBeCopiedIsPlannedAgain(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "")
	p, _ := testPackager(t, ffmpeg.path, 0)
	info := livetv.StreamInfo{ChannelID: "c", VideoCodec: codecHEVC, VideoProfile: mpegts.HEVCMain10, Width: 640, Height: 360, BitDepth: 10, Chroma: livetv.Chroma420,
		AudioCodec: codecAAC, AudioCoreProfile: "lc", AudioChannels: 2, AudioSampleRate: 48000}
	plan, _ := p.cfg.Planner.PlanHEVC(info)
	if !plan.AudioCopy {
		t.Fatal("the audio is not copied to begin with")
	}
	ring := newBoundedRing(1 << 20)
	got, err := p.Start(t.Context(), livetv.PackageRequest{IngestID: "ingest1", Plan: plan, Info: info, Input: ring.Reader})
	if err != nil {
		t.Fatal(err)
	}
	r := got.(*rendition)
	src := newTSSource()
	src.streams, src.video = hevcProgram(), hevcAccessUnit(t, hevcTestVPS, hevcTestSPS, hevcTestPPS)
	src.audio = adtsPES(1, 3, 6)
	feedRing(t.Context(), ring, src, 10*time.Millisecond)
	waitDone(t, r)
	if !errors.Is(r.Err(), livetv.ErrStreamChanged) {
		t.Fatalf("ended with %v", r.Err())
	}
	again, reasons, _ := p.cfg.Planner.DecideHEVC(info)
	if again.AudioCopy || !again.VideoCopy || len(reasons) != 1 || reasons[0].Code != livetv.ReasonAudioChannels || reasons[0].Value != "6" {
		t.Fatalf("planned again as %+v for %+v", again, reasons)
	}
}

// A channel whose first segments are not enough is ready when its wait is over,
// with no other segment to tell it so.
func TestAnUnevenChannelIsReadyWhileNothingComes(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "")
	p, _ := testPackager(t, ffmpeg.path, 0)
	ring, source := newBoundedRing(1<<20), newTSSource()
	got, err := p.Start(t.Context(), livetv.PackageRequest{IngestID: "ingest1", Plan: copyPlan(),
		Info: livetv.StreamInfo{VideoCodec: codecH264, AudioCodec: codecAAC}, Input: ring.Reader, Window: time.Minute, Gap: 4500 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	r := got.(*rendition)
	for n := range livetv.ReadySegments {
		if err := ring.WriteBlocks(source.block(false)); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "a segment", func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.cur != nil && len(r.cur.segs) == n+1
		})
	}
	select {
	case <-r.Ready():
		t.Fatal("ready with less than the channel's gap")
	case <-r.Opened():
		t.Fatal("begun on with less than the channel's gap")
	default:
	}
	select {
	case <-r.Ready():
	case <-time.After(20 * time.Second):
		t.Fatal("never ready")
	}
}

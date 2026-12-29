//go:build unix

package hls

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

func writeFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func requireThere(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("%s is gone: %v", path, err)
	}
}

// A root the server did not make is never written to or deleted from: not
// by the start check, not by an end, not by a Start that failed on it.
func TestAnUnverifiedRootIsNeverTouched(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "someone", "data.txt"))
	writeFile(t, filepath.Join(dir, "ingest1", "data.txt"))
	s := NewScratch(dir, nil, nil)
	if err := s.WipeOrphans(); err == nil {
		t.Fatal("a root with files the server did not write is used")
	}
	if err := s.removeRendition("someone", "r1"); err != nil {
		t.Fatal(err)
	}
	requireThere(t, filepath.Join(dir, "someone", "data.txt"))

	ffmpeg := useFakeFFmpeg(t, "")
	p := NewPackager(Config{FFmpegPath: func() string { return ffmpeg.path }, Scratch: s})
	ring := newBoundedRing(1 << 20)
	if _, err := p.Start(t.Context(), livetv.PackageRequest{IngestID: "ingest1", Plan: copyPlan(), Input: ring.Reader}); !errors.Is(err, livetv.ErrScratchFull) {
		t.Fatalf("Start on an unverified root: %v", err)
	}
	requireThere(t, filepath.Join(dir, "ingest1", "data.txt"))

	for _, root := range []string{"relative/dir", "/"} {
		if NewScratch(root, nil, nil).WipeOrphans() == nil {
			t.Fatalf("root %q is used", root)
		}
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	if NewScratch(link, nil, nil).WipeOrphans() == nil {
		t.Fatal("a root that is a symbolic link is used")
	}
}

// Nothing the scratch makes or deletes follows a link, at any depth.
func TestScratchFollowsNoLink(t *testing.T) {
	root := filepath.Join(t.TempDir(), "scratch")
	s := NewScratch(root, nil, nil)
	if err := s.WipeOrphans(); err != nil {
		t.Fatal(err)
	}
	inst := s.instanceDir()
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "r1", "victim.txt"))
	writeFile(t, filepath.Join(outside, "1", "victim.txt"))

	// An ingest directory that is a link.
	if err := os.Symlink(outside, filepath.Join(inst, "ingestsym")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.openEpoch("ingestsym", "r2", 1); err == nil {
		t.Fatal("an epoch was made through a linked ingest directory")
	}
	_ = s.removeRendition("ingestsym", "r1")
	requireThere(t, filepath.Join(outside, "r1", "victim.txt"))
	if _, err := os.Stat(filepath.Join(outside, "r2")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a directory was made outside the root")
	}

	// An epoch directory that is a link, retired and swept.
	if err := os.MkdirAll(filepath.Join(inst, "ingest1", "r1"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "1"), filepath.Join(inst, "ingest1", "r1", "1")); err != nil {
		t.Fatal(err)
	}
	s.RetireEpoch("ingest1", "r1", 1)
	if err := s.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	requireThere(t, filepath.Join(outside, "1", "victim.txt"))
	_ = s.removeRendition("ingest1", "r1")
	requireThere(t, filepath.Join(outside, "1", "victim.txt"))

	for _, id := range []string{"..", "../x", "a/b", "", ".hidden", strings.Repeat("a", 200)} {
		if _, _, err := s.openEpoch(id, "r1", 1); !errors.Is(err, livetv.ErrInvalid) {
			t.Fatalf("ingest id %q: %v", id, err)
		}
		if err := s.removeRendition(id, "r1"); !errors.Is(err, livetv.ErrInvalid) {
			t.Fatalf("remove %q: %v", id, err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	requireThere(t, filepath.Join(outside, "r1", "victim.txt"))
	requireThere(t, filepath.Join(outside, "1", "victim.txt"))
}

// A root that cannot be made fails the start check, not the first viewer.
func TestAScratchThatCannotBeWrittenFailsAtStart(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere")
	}
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	if err := NewScratch(filepath.Join(parent, "scratch"), nil, nil).WipeOrphans(); err == nil {
		t.Fatal("a root under a read-only parent passes")
	}
}

// Two servers on one root (a shared volume, a rolling restart): each wipes
// only the instances whose process is gone.
func TestASharedRootKeepsTheOtherServersSegments(t *testing.T) {
	root := filepath.Join(t.TempDir(), "scratch")
	one, two := NewScratch(root, nil, nil), NewScratch(root, nil, nil)
	if err := one.WipeOrphans(); err != nil {
		t.Fatal(err)
	}
	dir, live, err := one.openEpoch("ingest1", "r1", 1)
	if err != nil {
		t.Fatal(err)
	}
	_ = dir.Close()
	writeFile(t, filepath.Join(live, "seg_000001.ts"))
	// An instance a crashed process left: its lock is free.
	writeFile(t, filepath.Join(root, "i-dead", "ingest9", "r9", "1", "seg_000001.ts"))
	writeFile(t, filepath.Join(root, "i-dead", instanceLock))
	// A directory with an instance's name and no lock file is not one.
	writeFile(t, filepath.Join(root, "i-notmine", "data.txt"))
	// One being made: its lock file is there and not yet held.
	writeFile(t, filepath.Join(root, makingPrefix+"x", instanceLock))

	if err := two.WipeOrphans(); err != nil {
		t.Fatal(err)
	}
	requireThere(t, filepath.Join(live, "seg_000001.ts"))
	requireGone(t, filepath.Join(root, "i-dead"))
	requireThere(t, filepath.Join(root, "i-notmine", "data.txt"))
	requireThere(t, filepath.Join(root, makingPrefix+"x", instanceLock))
	for _, name := range []string{"i-notmine", makingPrefix + "x"} {
		if err := os.RemoveAll(filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}

	instOne := one.instanceDir()
	if err := one.Close(); err != nil {
		t.Fatal(err)
	}
	requireGone(t, instOne)
	if err := two.Close(); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != 1 || entries[0].Name() != rootMarker {
		t.Fatalf("left in the root: %v", entries)
	}
}

func TestScratchDefaultsInsideTheTranscodeDirectory(t *testing.T) {
	t.Setenv(ScratchDirEnv, "")
	if got := DefaultScratchRoot("/srv/transcode/"); got != "/srv/transcode/.livetv" {
		t.Fatal(got)
	}
	t.Setenv(ScratchDirEnv, "/data/live/")
	if got := DefaultScratchRoot("/srv/transcode"); got != "/data/live" {
		t.Fatal(got)
	}
}

const testSegmentBytes = 100 * 188

// waitLast waits for a rendition's current epoch to have reached sequence
// n. Past its patience it fails with what the rendition and the fake FFmpeg
// were doing (stallReport), and writes every goroutine's stack to the file
// SILO_HLS_STALL_DUMP names, when it names one.
func waitLast(t *testing.T, r *rendition, n int64) {
	t.Helper()
	waitLastWatched(t, r, fakeFFmpeg{}, nil, n)
}

// waitLastWatched is waitLast with the fake FFmpeg's log and a watch of the
// rendition for its report.
func waitLastWatched(t *testing.T, r *rendition, ffmpeg fakeFFmpeg, seen *renditionWatch, n int64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	for {
		r.mu.Lock()
		reached := r.cur != nil && r.cur.last >= n
		r.mu.Unlock()
		if reached {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for segment %d\n%s", n, stallReport(r, ffmpeg, seen))
		}
		time.Sleep(20 * time.Millisecond) //nolint:forbidigo // the poll interval of a wait on observable state
	}
}

// renditionWatch records every change of a rendition's served and pending
// epochs, as the test sees them: which epoch, its highest sequence and its
// segments, with when.
type renditionWatch struct {
	mu      sync.Mutex
	changes []string
}

func watchRendition(t *testing.T, r *rendition) *renditionWatch {
	w := &renditionWatch{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done })
	go func() {
		defer close(done)
		last := ""
		for ctx.Err() == nil {
			now := renditionState(r)
			if now != last {
				w.mu.Lock()
				w.changes = append(w.changes, time.Now().Format("15:04:05.000")+" "+now)
				w.mu.Unlock()
				last = now
			}
			time.Sleep(5 * time.Millisecond) //nolint:forbidigo // the sampling interval of what the test watches
		}
	}()
	return w
}

func (w *renditionWatch) tail(n int) []string {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.changes[max(0, len(w.changes)-n):])
}

// renditionState is one line of what the rendition holds: its served and
// pending epochs, whether it ended and why, its restarts and ride-throughs.
func renditionState(r *rendition) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	epoch := func(e *epochState) string {
		if e == nil {
			return "none"
		}
		return fmt.Sprintf("epoch %d last %d segs %d", e.n, e.last, len(e.segs))
	}
	return fmt.Sprintf("served [%s] pending [%s] next %d ended %t err %v restarts %d rides %d epochs %d segments %d",
		epoch(r.cur), epoch(r.pending), r.nextRun, r.ended, r.err, len(r.restarts), len(r.rides), r.stats.epochs, r.stats.segments)
}

// stallReport is what a test that waited too long saw: the rendition's
// state, the files of its epochs, the last changes the watch saw, and the
// tail of the fake FFmpeg's log. It writes every goroutine's stack to
// SILO_HLS_STALL_DUMP when that is set.
func stallReport(r *rendition, ffmpeg fakeFFmpeg, seen *renditionWatch) string {
	var b strings.Builder
	fmt.Fprintf(&b, "rendition: %s\n", renditionState(r))
	r.mu.Lock()
	var dirs []string
	for _, e := range []*epochState{r.cur, r.pending} {
		if e != nil {
			dirs = append(dirs, e.dir)
		}
	}
	r.mu.Unlock()
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		fmt.Fprintf(&b, "files of %s (%v):", filepath.Base(dir), err)
		for _, e := range entries[max(0, len(entries)-12):] {
			if info, err := e.Info(); err == nil {
				fmt.Fprintf(&b, " %s=%d", e.Name(), info.Size())
			}
		}
		b.WriteString("\n")
	}
	b.WriteString("last changes seen:\n")
	for _, line := range seen.tail(30) {
		b.WriteString("  " + line + "\n")
	}
	if data, err := os.ReadFile(ffmpeg.log); ffmpeg.log != "" && err == nil {
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		b.WriteString("fake FFmpeg, last lines:\n")
		for _, line := range lines[max(0, len(lines)-30):] {
			b.WriteString("  " + line + "\n")
		}
	}
	if path := os.Getenv("SILO_HLS_STALL_DUMP"); path != "" {
		stacks := make([]byte, 16<<20)
		stacks = stacks[:runtime.Stack(stacks, true)]
		if err := os.WriteFile(path, stacks, 0o600); err == nil {
			fmt.Fprintf(&b, "goroutines written to %s\n", path)
		}
	}
	return b.String()
}

// A channel that runs for hours at a small budget: the scratch never grows
// past it, the playlist stays a valid window from the live edge, and the
// window served is what the sweeper said.
func TestLongRunStaysInsideTheBudget(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "")
	budget := int64(30 * testSegmentBytes)
	p, scratch := testPackager(t, ffmpeg.path, budget)
	ring := newBoundedRing(1 << 20)
	r := startRendition(t, p, ring, copyPlan(), time.Hour)
	seen := watchRendition(t, r)
	src := newTSSource()

	shortenedTo := time.Duration(0)
	peak := int64(0)
	// The rendition's reader joins the ring at its newest block, as a viewer
	// joins a live channel, when its first epoch starts. Blocks written in a
	// burst before then would be skipped, and the fake would stay as many
	// segments behind as the burst, past what each wait below allows: the
	// first block is written and seen first, so the reader reads every block
	// after it.
	if err := ring.WriteBlocks(src.block(false)); err != nil {
		t.Fatal(err)
	}
	waitLastWatched(t, r, ffmpeg, seen, 1)
	for i := 1; i < 600; i++ { // 20 minutes of a copy's two-second segments
		_ = ring.WriteBlocks(src.block(false))
		if i%10 == 9 {
			waitLastWatched(t, r, ffmpeg, seen, int64(i+1)-2) // the fake may be a segment or two behind
			if err := scratch.Sweep(t.Context()); err != nil {
				t.Fatal(err)
			}
			r.mu.Lock()
			shortenedTo = r.capWindow
			r.mu.Unlock()
			peak = max(peak, r.dirBytes()-r.leaving())
		}
	}
	if shortenedTo == 0 {
		t.Fatal("the sweeper never shortened the window")
	}
	// Between sweeps the rendition writes ten more segments, plus the
	// playlist: that is the most the budget can be passed by.
	if limit := budget + 11*testSegmentBytes; peak > limit {
		t.Fatalf("the scratch reached %d bytes; the budget is %d", peak, budget)
	}
	pl, err := r.Playlist(t.Context(), r.Epoch(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	n := strings.Count(string(pl.Body), "#EXTINF")
	if served := time.Duration(n*copyCut) * time.Second; served < liveEdge || served > shortenedTo+time.Duration(copyCut)*time.Second {
		t.Fatalf("serves %d segments after a cut to %s", n, shortenedTo)
	}
	for _, line := range strings.Split(string(pl.Body), "\n") {
		if strings.HasPrefix(line, "seg_") {
			seg, err := r.OpenSegment(t.Context(), r.Epoch(), line)
			if err != nil {
				t.Fatalf("%s: %v", line, err)
			}
			_ = seg.Close()
		}
	}
}

// A segment a playlist listed a moment ago is still served after the
// sweeper cut it from the window, and a window cut under pressure grows back
// once there is room.
func TestShedSegmentsStayFetchableAndTheWindowRecovers(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "")
	var budget atomic.Int64
	budget.Store(20 * testSegmentBytes)
	p, scratch := testPackager(t, ffmpeg.path, 0)
	scratch.budget = func(context.Context) int64 { return budget.Load() }
	ring := newBoundedRing(1 << 20)
	r := startRendition(t, p, ring, copyPlan(), time.Hour)
	src := newTSSource()
	written := int64(0)
	// One segment at a time, so each is indexed before FFmpeg's own short
	// playlist lets it go.
	feed := func(n int) {
		for range n {
			_ = ring.WriteBlocks(src.block(false))
			written++
			waitLast(t, r, written-1)
		}
	}
	feed(40)
	pl, err := r.Playlist(t.Context(), r.Epoch(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	oldest := "seg_" + strings.SplitN(strings.SplitN(string(pl.Body), "seg_", 2)[1], "\n", 2)[0]
	if err := scratch.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	cut := r.capWindow
	r.mu.Unlock()
	if cut == 0 {
		t.Fatal("not cut")
	}
	seg, err := r.OpenSegment(t.Context(), r.Epoch(), oldest)
	if err != nil {
		t.Fatalf("%s, listed a moment ago: %v", oldest, err)
	}
	_ = seg.Close()

	budget.Store(1 << 30)
	if err := scratch.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	feed(30)
	pl, err = r.Playlist(t.Context(), r.Epoch(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if served := time.Duration(strings.Count(string(pl.Body), "#EXTINF")*livetv.SegmentSeconds) * time.Second; served <= cut {
		t.Fatalf("the window stayed cut: %s served, cut to %s", served, cut)
	}
}

// Two sweeps at once evict no more than one would.
func TestConcurrentSweepsEvictOnce(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "")
	edge := int64(copyEdgeSegments)
	// Room for two channels' live edge and margin, not three.
	p, scratch := testPackager(t, ffmpeg.path, 2*(edge+3)*testSegmentBytes)
	var renditions []*rendition
	for _, id := range []string{"ingesta", "ingestb", "ingestc"} {
		ring := newBoundedRing(1 << 20)
		src := newTSSource()
		for range copyEdgeSegments + 1 {
			_ = ring.WriteBlocks(src.block(false))
		}
		got, err := p.Start(t.Context(), livetv.PackageRequest{IngestID: id, Plan: copyPlan(), Input: ring.Reader})
		if err != nil {
			t.Fatal(err)
		}
		r := got.(*rendition)
		renditions = append(renditions, r)
		feedRing(t.Context(), ring, src, 200*time.Millisecond)
		waitFor(t, "a live edge", func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.cur != nil && len(r.cur.segs) >= copyEdgeSegments
		})
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() { _ = scratch.Sweep(t.Context()) })
	}
	wg.Wait()
	ended := 0
	for _, r := range renditions {
		select {
		case <-r.Done():
			ended++
		case <-time.After(2 * time.Second):
		}
	}
	if ended != 1 {
		t.Fatalf("%d channels ended, want 1", ended)
	}
}

// sweptChannel is a channel as the sweeper sees it, with files of its own on
// disk and its window cut to the live edge already. What it does while the
// sweeper asks it what is going is the test's.
type sweptChannel struct {
	t       *testing.T
	scratch *Scratch
	id      string
	started time.Time
	cut     int64 // of its bytes, what it has on their way out
	ended   error
	// before and after are done once, around the next answer.
	before, after func()
	onEvict       func()
}

func newSweptChannel(t *testing.T, scratch *Scratch, id string, started time.Time, bytes int) *sweptChannel {
	c := &sweptChannel{t: t, scratch: scratch, id: id, started: started}
	c.write(1, bytes)
	scratch.register(c)
	return c
}

// write makes a segment, or gives one another size.
func (c *sweptChannel) write(segment, bytes int) {
	c.t.Helper()
	made, dir, err := c.scratch.openEpoch(c.id, c.id, 1)
	if err != nil {
		c.t.Fatal(err)
	}
	_ = made.Close()
	if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("seg_%06d.ts", segment)), make([]byte, bytes), 0o600); err != nil {
		c.t.Fatal(err)
	}
}

// leave is what a channel does at its end: the sweeper is told, and its files go.
func (c *sweptChannel) leave() {
	c.t.Helper()
	c.scratch.unregister(c)
	if err := c.scratch.removeRendition(c.id, c.id); err != nil {
		c.t.Error(err)
	}
}

func (c *sweptChannel) answer(read func() int64) int64 {
	before, after := c.before, c.after
	c.before, c.after = nil, nil
	if before != nil {
		before()
	}
	n := read()
	if after != nil {
		after()
	}
	return n
}

func (c *sweptChannel) renditionID() string  { return c.id }
func (c *sweptChannel) startedAt() time.Time { return c.started }
func (c *sweptChannel) shed(int64) int64     { return 0 }
func (c *sweptChannel) relax()               {}
func (c *sweptChannel) hurry()               {}
func (c *sweptChannel) leaving() int64       { return c.answer(func() int64 { return c.cut }) }
func (c *sweptChannel) evict(err error) {
	c.ended = err
	if c.onEvict != nil {
		c.onEvict()
	}
}
func (c *sweptChannel) dirBytes() int64 {
	return c.answer(func() int64 { return c.scratch.renditionBytes(c.id, c.id) })
}

func mustSweep(t *testing.T, scratch *Scratch) {
	t.Helper()
	if err := scratch.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// Files on their way out can go between the sweeper's two looks, at what is
// going and at all there is. No channel is ended for that, and the budget
// holds again from the next sweep on.
func TestFilesThatGoDuringASweepEndNoChannel(t *testing.T) {
	const segment = 1000
	begin := time.Now()
	for _, tc := range []struct {
		name   string
		ended  bool // the files are an ended channel's, and not what a running one cut
		before bool // they go just before the sweeper is told of them, and not just after
	}{
		{"an ended channel's, just before it is asked", true, true},
		{"an ended channel's, just after it is asked", true, false},
		{"a running channel's, just before it is asked", false, true},
		{"a running channel's, just after it is asked", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, scratch := testPackager(t, "", 2*segment)
			first := newSweptChannel(t, scratch, "first", begin.Add(time.Minute), segment)
			second := newSweptChannel(t, scratch, "second", begin.Add(2*time.Minute), segment)
			var going *sweptChannel
			if tc.ended {
				// The newest, so the budget ends it.
				going = newSweptChannel(t, scratch, "going", begin.Add(3*time.Minute), segment)
			} else {
				going = newSweptChannel(t, scratch, "going", begin, segment)
				going.cut = segment
			}
			mustSweep(t, scratch)
			if (going.ended != nil) != tc.ended || first.ended != nil || second.ended != nil {
				t.Fatalf("to begin with: going %v, first %v, second %v", going.ended, first.ended, second.ended)
			}

			remove := func() {
				if err := scratch.removeRendition(going.id, going.id); err != nil {
					t.Error(err)
				}
				going.cut = 0
			}
			if tc.before {
				going.before = remove
			} else {
				going.after = remove
			}
			mustSweep(t, scratch)
			requireGone(t, filepath.Join(scratch.instanceDir(), going.id))
			if first.ended != nil || second.ended != nil {
				t.Fatalf("ended for files that were gone: first %v, second %v", first.ended, second.ended)
			}

			second.write(2, segment)
			mustSweep(t, scratch)
			if first.ended != nil || !errors.Is(second.ended, livetv.ErrScratchFull) {
				t.Fatalf("over the budget by a segment: first %v, second %v", first.ended, second.ended)
			}
		})
	}
}

// A channel that was ended and still holds files costs no other its place,
// whatever it goes on writing or deletes, and gives the others no room beyond
// the budget either.
func TestAChannelThatDoesNotFinishEndingNeitherTakesRoomNorMakesIt(t *testing.T) {
	const segment = 1000
	begin := time.Now()
	_, scratch := testPackager(t, "", 2*segment)
	first := newSweptChannel(t, scratch, "first", begin, segment)
	second := newSweptChannel(t, scratch, "second", begin.Add(time.Minute), segment)
	stuck := newSweptChannel(t, scratch, "stuck", begin.Add(2*time.Minute), segment)
	for _, holds := range []int{segment, 5 * segment, 5 * segment, segment / 2, segment / 2} {
		stuck.write(1, holds)
		mustSweep(t, scratch)
		if !errors.Is(stuck.ended, livetv.ErrScratchFull) || first.ended != nil || second.ended != nil {
			t.Fatalf("while it holds %d bytes: stuck %v, first %v, second %v", holds, stuck.ended, first.ended, second.ended)
		}
	}
	second.write(2, 1)
	mustSweep(t, scratch)
	if first.ended != nil || !errors.Is(second.ended, livetv.ErrScratchFull) {
		t.Fatalf("over the budget by a byte: first %v, second %v", first.ended, second.ended)
	}
}

// A channel can end by itself once the sweeper has measured what it holds, and
// before it decides which to end. It is not ended then, no other goes in its
// place, and the sweeper has done with it.
func TestAChannelThatLeavesDuringASweepEndsNoOther(t *testing.T) {
	const segment = 1000
	begin := time.Now()
	for _, tc := range []struct {
		name string
		left time.Time // when the one that leaves began
	}{
		{"the newest leaves", begin.Add(3 * time.Minute)},
		{"the oldest leaves", begin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, scratch := testPackager(t, "", 2*segment)
			first := newSweptChannel(t, scratch, "first", begin.Add(time.Minute), segment)
			second := newSweptChannel(t, scratch, "second", begin.Add(2*time.Minute), segment)
			left := newSweptChannel(t, scratch, "left", tc.left, segment)
			budget := scratch.budget
			// The budget is read between the two.
			scratch.budget = func(ctx context.Context) int64 {
				left.leave()
				return budget(ctx)
			}
			mustSweep(t, scratch)
			if first.ended != nil || second.ended != nil || left.ended != nil {
				t.Fatalf("one left: first %v, second %v, itself %v", first.ended, second.ended, left.ended)
			}

			scratch.budget = budget
			left.before = func() { t.Error("the sweeper still asks the channel that left") }
			second.write(2, segment)
			mustSweep(t, scratch)
			if first.ended != nil || !errors.Is(second.ended, livetv.ErrScratchFull) {
				t.Fatalf("over the budget by a segment: first %v, second %v", first.ended, second.ended)
			}
		})
	}
}

// A sweep ends as many channels as it takes, also when each is gone as soon as
// it is told to end.
func TestASweepEndsAsManyChannelsAsItTakes(t *testing.T) {
	const segment = 1000
	begin := time.Now()
	_, scratch := testPackager(t, "", segment)
	var channels []*sweptChannel
	for i, id := range []string{"first", "second", "third"} {
		c := newSweptChannel(t, scratch, id, begin.Add(time.Duration(i)*time.Minute), segment)
		c.onEvict = c.leave
		channels = append(channels, c)
	}
	mustSweep(t, scratch)
	for i, c := range channels {
		if ended := errors.Is(c.ended, livetv.ErrScratchFull); ended != (i > 0) {
			t.Errorf("%s: %v", c.id, c.ended)
		}
	}
}

func TestExhaustedBudgetEndsTheNewestChannel(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "")
	// Room for one channel's live edge and the segments it has not yet
	// listed, not two.
	budget := int64((copyEdgeSegments + 4) * testSegmentBytes)
	p, scratch := testPackager(t, ffmpeg.path, budget)
	ringA, ringB := newBoundedRing(1<<20), newBoundedRing(1<<20)
	feedRing(t.Context(), ringA, newTSSource(), 100*time.Millisecond)
	a := startRendition(t, p, ringA, copyPlan(), time.Hour)
	waitFor(t, "the first channel's live edge", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.cur != nil && len(a.cur.segs) >= copyEdgeSegments
	})

	got, err := p.Start(t.Context(), livetv.PackageRequest{IngestID: "ingest2", Plan: copyPlan(), Input: ringB.Reader, Window: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	b := got.(*rendition)
	feedRing(t.Context(), ringB, newTSSource(), 100*time.Millisecond)
	waitFor(t, "the second channel's live edge", func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.cur != nil && len(b.cur.segs) >= copyEdgeSegments
	})

	if err := scratch.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitDone(t, b)
	if !errors.Is(b.Err(), livetv.ErrScratchFull) {
		t.Fatalf("the newest channel ended with %v", b.Err())
	}
	requireGone(t, filepath.Join(scratch.instanceDir(), "ingest2"))
	if _, err := os.Stat(a.dirOf()); err != nil {
		t.Fatal("the oldest channel's files went too")
	}
}

// A disk short of free space is made up at once: what a sweep sheds is
// deleted then, not after its grace, and is not shed again.
func TestALowDiskIsMadeUpAtOnce(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "")
	p, scratch := testPackager(t, ffmpeg.path, 0)
	ring := newBoundedRing(1 << 20)
	r := startRendition(t, p, ring, copyPlan(), time.Hour)
	src := newTSSource()
	for i := range 40 {
		_ = ring.WriteBlocks(src.block(false))
		waitLast(t, r, int64(i))
	}
	// The fake cuts one segment a block: once the fortieth is listed it
	// writes nothing more, and what the directory holds from here changes
	// only by what the sweeps delete.
	waitLast(t, r, 40)
	short := int64(10 * testSegmentBytes)
	held := r.dirBytes()
	old := freeSpace
	// The disk gains what the rendition deletes.
	freeSpace = func(string) (int64, bool) { return minFreeBytes - short + held - r.dirBytes(), true }
	t.Cleanup(func() { freeSpace = old })
	if err := scratch.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if left, gone := r.leaving(), held-r.dirBytes(); left != 0 || gone < short {
		t.Fatalf("%d bytes still on their way out, %d deleted of a %d shortage", left, gone, short)
	}
	after := r.dirBytes()
	if err := scratch.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if again := r.dirBytes(); again != after {
		t.Fatalf("the same shortage was made up again: %d bytes held, then %d", after, again)
	}
}

// A disk short of space only until what was leaving goes is not short for
// the rest of the sweep: segments then shed for the budget keep their grace.
func TestADiskMadeUpByWhatWasLeavingLetsShedSegmentsWait(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "")
	p, scratch := testPackager(t, ffmpeg.path, int64(copyEdgeSegments+4)*testSegmentBytes)
	ring := newBoundedRing(1 << 20)
	r := startRendition(t, p, ring, copyPlan(), time.Hour)
	src := newTSSource()
	for i := range 40 {
		_ = ring.WriteBlocks(src.block(false))
		waitLast(t, r, int64(i))
	}
	waitLast(t, r, 40) // nothing more is written during the sweep
	calls := 0
	old := freeSpace
	// Short at the first look, ample once what was leaving has gone.
	freeSpace = func(string) (int64, bool) {
		calls++
		return map[bool]int64{true: minFreeBytes - 1, false: 4 * minFreeBytes}[calls == 1], true
	}
	t.Cleanup(func() { freeSpace = old })
	if err := scratch.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r.leaving() == 0 {
		t.Fatal("segments shed for the budget were deleted at once on a disk no longer short")
	}
}

// A root another user could write is refused, and what the scratch makes is
// its user's alone.
func TestTheScratchRootIsTheServerUsersAlone(t *testing.T) {
	for _, mode := range []os.FileMode{0o777, 0o770, 0o757} {
		root := filepath.Join(t.TempDir(), "scratch")
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(root, mode); err != nil {
			t.Fatal(err)
		}
		if err := NewScratch(root, nil, nil).WipeOrphans(); err == nil || !strings.Contains(err.Error(), ScratchDirEnv) {
			t.Fatalf("a root of mode %#o is used: %v", mode, err)
		}
	}
	root := filepath.Join(t.TempDir(), "scratch")
	s := NewScratch(root, nil, nil)
	t.Cleanup(func() { _ = s.Close() })
	made, epoch, err := s.openEpoch("ingest1", "r1", 1)
	if err != nil {
		t.Fatal(err)
	}
	_ = made.Close()
	for dir := epoch; dir != filepath.Dir(root); dir = filepath.Dir(dir) {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm&0o077 != 0 {
			t.Fatalf("%s has mode %#o", dir, perm)
		}
	}
}

// A scratch used after Close makes no second instance.
func TestAClosedScratchMakesNoInstance(t *testing.T) {
	root := filepath.Join(t.TempDir(), "scratch")
	s := NewScratch(root, nil, nil)
	if err := s.WipeOrphans(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.openEpoch("ingest1", "r1", 1); err == nil {
		t.Fatal("an epoch was made after Close")
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != 1 {
		t.Fatalf("left in the root: %v", entries)
	}
}

// A directory a process was making when it died is wiped once its lock is
// free and it is old enough not to be one being made now.
func TestADeadProcessesHalfMadeInstanceIsWiped(t *testing.T) {
	root := filepath.Join(t.TempDir(), "scratch")
	one := NewScratch(root, nil, nil)
	if err := one.WipeOrphans(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = one.Close() })
	old, fresh := filepath.Join(root, makingPrefix+"old"), filepath.Join(root, makingPrefix+"fresh")
	writeFile(t, filepath.Join(old, instanceLock))
	writeFile(t, filepath.Join(fresh, instanceLock))
	long := time.Now().Add(-2 * makingGrace)
	if err := os.Chtimes(old, long, long); err != nil {
		t.Fatal(err)
	}
	two := NewScratch(root, nil, nil)
	t.Cleanup(func() { _ = two.Close() })
	if err := two.WipeOrphans(); err != nil {
		t.Fatal(err)
	}
	requireGone(t, old)
	requireThere(t, fresh)
}

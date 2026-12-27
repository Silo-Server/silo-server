//go:build unix

package hls

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// servedRun is the number of the run that wrote the newest segment served,
// 0 before there is one. A restart of the packager is a new run, whether an
// epoch begins with it or goes on.
func servedRun(r *rendition) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur == nil {
		return 0
	}
	return r.cur.number
}

// segmentsOfRun are the segments served that a run wrote, as the playlist
// names them.
func segmentsOfRun(r *rendition, run int64) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var names []string
	for _, s := range r.cur.segs {
		if s.run.number == run {
			names = append(names, s.name)
		}
	}
	return names
}

// requirePlaysAcross plays an epoch's segments as a player does, one after
// the other over its discontinuities, and fails on what does not decode.
func requirePlaysAcross(t *testing.T, ffmpeg string, r *rendition, epoch int64) {
	t.Helper()
	pl, err := r.Playlist(t.Context(), epoch, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	// What this playlist lists: the packager may have written more since.
	total := 0.0
	for line := range strings.Lines(string(pl.Body)) {
		if value, ok := strings.CutPrefix(line, "#EXTINF:"); ok {
			seconds, err := strconv.ParseFloat(strings.TrimRight(value, ",\r\n"), 64)
			if err != nil {
				t.Fatal(err)
			}
			total += seconds
		}
	}
	for _, name := range segmentsOf(t, pl.Body) {
		if err := os.WriteFile(filepath.Join(dir, name), bytesOf(t, r, epoch, name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	list := filepath.Join(dir, livetv.MediaName)
	if err := os.WriteFile(list, append(slices.Clone(pl.Body), "#EXT-X-ENDLIST\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.CommandContext(t.Context(), ffmpeg, "-hide_banner", "-nostats", "-loglevel", "error", "-xerror", "-i", list,
		"-map", "0:v", "-f", "framecrc", "-").CombinedOutput()
	if err != nil {
		t.Fatalf("the playlist does not play through: %v\n%s", err, out)
	}
	if frames := bytes.Count(out, []byte("\n0,")); float64(frames) < 0.9*total*25 {
		t.Fatalf("%d frames of %.0f s played", frames, total)
	}
}

func bytesOf(t *testing.T, r *rendition, epoch int64, name string) []byte {
	t.Helper()
	seg, err := r.OpenSegment(t.Context(), epoch, name)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	defer func() { _ = seg.Close() }()
	b, err := io.ReadAll(seg)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A source that drops and comes back as it was leaves the rewind window as
// it was: the same playlist goes on after a discontinuity, its numbers run
// on, and what came before still plays. When those segments have left the
// window, the discontinuity they took with them is counted, and the folder
// of the run that wrote them goes.
func TestRewindSurvivesASourceDrop(t *testing.T) {
	oldGrace := leavingGrace
	leavingGrace = 0
	t.Cleanup(func() { leavingGrace = oldGrace })
	ffmpeg := useFakeFFmpeg(t, "")
	p, scratch := testPackager(t, ffmpeg.path, 0)
	ring := newBoundedRing(1 << 20)
	src := newTSSource()
	for range 6 {
		_ = ring.WriteBlocks(src.block(false))
	}
	r := startRendition(t, p, ring, copyPlan(), time.Minute)
	last := func() int64 {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.cur == nil {
			return 0
		}
		return r.cur.last
	}
	waitFor(t, "the first segments", func() bool {
		_ = ring.WriteBlocks(src.block(false))
		return last() >= 4
	})
	before := bytesOf(t, r, 1, "seg_000002.ts")
	r.mu.Lock()
	firstDir := r.cur.dir
	r.mu.Unlock()

	_ = ring.WriteBlocks(src.block(true)) // back, on another clock
	waitFor(t, "segments after the drop", func() bool {
		_ = ring.WriteBlocks(src.block(false))
		return servedRun(r) == 2 && last() >= 8
	})
	if epoch := r.Epoch(); epoch != 1 {
		t.Fatalf("a player is sent to epoch %d", epoch)
	}
	pl, err := r.Playlist(t.Context(), 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	body := string(pl.Body)
	if strings.Count(body, "#EXT-X-DISCONTINUITY\n") != 1 || !strings.Contains(body, "#EXT-X-MEDIA-SEQUENCE:1\n") || strings.Contains(body, "DISCONTINUITY-SEQUENCE") {
		t.Fatalf("the playlist after the drop:\n%s", body)
	}
	names := segmentsOf(t, pl.Body)
	for i, name := range names {
		if number, _ := segmentNumber(name); number != int64(i+1) {
			t.Fatalf("segment %d is %s:\n%s", i+1, name, body)
		}
	}
	resumes := segmentsOfRun(r, 2)[0]
	if strings.Index(body, resumes) < strings.Index(body, "#EXT-X-DISCONTINUITY\n") {
		t.Fatalf("the discontinuity is not before %s:\n%s", resumes, body)
	}
	// ExoPlayer places the whole playlist by its first segment's date. One
	// that jumps over an outage has it believe it holds that much more, and
	// stop loading, once what came before the outage leaves the window.
	if strings.Contains(body, "PROGRAM-DATE-TIME") {
		t.Fatalf("the playlist is dated:\n%s", body)
	}
	if !bytes.Equal(bytesOf(t, r, 1, "seg_000002.ts"), before) {
		t.Fatal("a segment from before the drop is another one now")
	}

	// A window is half a minute of two-second segments at most here.
	waitFor(t, "the first run out of the window", func() bool {
		_ = ring.WriteBlocks(src.block(false))
		if err := scratch.Sweep(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.dirs) == 1
	})
	if err := scratch.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	requireGone(t, firstDir)
	pl, err = r.Playlist(t.Context(), 1, time.Minute)
	if err != nil || strings.Contains(string(pl.Body), "#EXT-X-DISCONTINUITY\n") || !strings.Contains(string(pl.Body), "#EXT-X-DISCONTINUITY-SEQUENCE:1\n") {
		t.Fatalf("the playlist once the drop left it (%v):\n%s", err, pl.Body)
	}
	if err := r.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	requireGone(t, r.dirOf())
}

func segmentNumber(name string) (int64, bool) {
	m := segmentName.FindStringSubmatch(name)
	if m == nil {
		return 0, false
	}
	var n int64
	for _, c := range m[1] {
		n = 10*n + int64(c-'0')
	}
	return n, true
}

// What a player set up for one shape cannot play another: a source that
// comes back changed begins a new epoch, and the folders of every run of
// the epoch before go.
func TestAChangedStreamBeginsANewEpoch(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "")
	p, scratch := testPackager(t, ffmpeg.path, 0)
	ring := newBoundedRing(1 << 20)
	src := newTSSource()
	src.video = h264AccessUnit(spsFrames, true, false)
	r := startRendition(t, p, ring, copyPlan(), time.Hour)
	run := func(n int64) {
		t.Helper()
		waitFor(t, "a run's first segment", func() bool {
			_ = ring.WriteBlocks(src.block(false))
			return servedRun(r) == n
		})
	}
	run(1)
	src.pcr -= 60 * pcrHz // a flag over a clock that goes on
	_ = ring.WriteBlocks(src.block(true))
	run(2)
	if r.Epoch() != 1 {
		t.Fatalf("the same stream began epoch %d", r.Epoch())
	}
	level := slices.Clone(spsFrames)
	level[7] = 0x28 // level 4.0 in place of 3.0
	src.video = h264AccessUnit(level, true, false)
	src.pcr -= 60 * pcrHz
	_ = ring.WriteBlocks(src.block(true))
	run(3)
	// Numbered on from the epoch before, however many runs that one had: a
	// worker's epochs may not leap ahead (worker.remote).
	if epoch := r.Epoch(); epoch != 2 {
		t.Fatalf("a changed stream goes on in epoch %d", epoch)
	}
	if _, err := r.Playlist(t.Context(), 1, 0); !errors.Is(err, livetv.ErrEpochRetired) {
		t.Fatalf("the epoch before: %v", err)
	}
	if err := scratch.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.dirs) != 1 || r.cur.splice != 0 || r.cur.segs[0].name != "seg_000001.ts" {
		t.Fatalf("%d folders kept; the new epoch begins at %s, discontinuity %d", len(r.dirs), r.cur.segs[0].name, r.cur.splice)
	}
}

// A copy learns its target duration from the keyframes seen so far, so after
// a drop it would often ask for more than the epoch began with. While its
// segments fit, the epoch's target stands and the rewind window with it, at
// every drop. A run that begins with a segment too long for it, or with
// another stream, begins a new epoch, with the target it learned.
func TestAnUnevenCopyKeepsItsRewindAtEveryDrop(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		video      []byte // from the first drop on
		epoch      int64
		target     int
	}{
		{name: "its segments still fit", epoch: 1, target: copyCut},
		{name: "its segments no longer fit", mode: "wider", epoch: 2, target: 5},
		{name: "another stream", video: h264AccessUnit(spsFrames, true, false), epoch: 2, target: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ffmpeg := useFakeFFmpeg(t, tc.mode)
			p, _ := testPackager(t, ffmpeg.path, 0)
			ring := newBoundedRing(1 << 20)
			src := newTSSource()
			r := startRendition(t, p, ring, copyPlan(), time.Hour)
			waitFor(t, "the first segment", func() bool {
				_ = ring.WriteBlocks(src.block(false))
				return servedRun(r) == 1
			})
			// A player is told the target duration.
			if _, err := r.Playlist(t.Context(), 1, time.Hour); err != nil {
				t.Fatal(err)
			}
			// Keyframes one and three seconds apart, which a segment of five
			// would hold.
			idr, at := h264AccessUnit(spsFrames, true, false), int64(pcrHz)
			for i := range 6 {
				b := src.block(false)
				copy(b[3*188:4*188], videoPES(at, idr))
				_ = ring.WriteBlocks(b)
				at += int64(1+2*(i%2)) * pcrHz
			}
			waitFor(t, "uneven keyframes", func() bool {
				_ = ring.WriteBlocks(src.block(false))
				r.mu.Lock()
				defer r.mu.Unlock()
				return r.keys.uneven() && r.keys.room() > r.cur.target
			})
			src.video = tc.video
			for run := int64(2); run <= 4; run++ {
				_ = ring.WriteBlocks(src.block(true))
				waitFor(t, "a run after a drop", func() bool {
					_ = ring.WriteBlocks(src.block(false))
					return servedRun(r) == run
				})
				r.mu.Lock()
				epoch, target := r.cur.n, r.cur.target
				r.mu.Unlock()
				if epoch != tc.epoch || target != tc.target {
					t.Fatalf("after drop %d players are sent to epoch %d of target %d, want %d of %d", run-1, epoch, target, tc.epoch, tc.target)
				}
			}
		})
	}
}

// A copy that needs segments past the cap is given up at the second run that
// does, also when the runs share an epoch, whose target is the cap already.
func TestACopyThatOutgrowsTheCapTwiceInOneEpochIsGivenUp(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "sixes")
	p, _ := testPackager(t, ffmpeg.path, 0)
	ring := newBoundedRing(1 << 20)
	feedRing(t.Context(), ring, newTSSource(), 40*time.Millisecond)
	r := startRendition(t, p, ring, copyPlan(), time.Hour)
	waitDone(t, r)
	if !errors.Is(r.Err(), errKeyframesTooFar) || !errors.Is(r.Err(), livetv.ErrStreamChanged) || ffmpeg.starts() != 2 {
		t.Fatalf("ended with %v after %d runs", r.Err(), ffmpeg.starts())
	}
}

// arrive plays a source's segments of two seconds into a run: each entry is
// when a batch comes, in seconds, and how many segments it has.
type batch struct {
	at    float64
	count int
}

func arrive(e *epochState, from time.Time, batches ...batch) {
	for _, b := range batches {
		fresh := make([]segment, b.count)
		for i := range fresh {
			fresh[i] = segment{duration: 2, run: e.runDir}
		}
		e.take(fresh, from.Add(seconds(b.at)))
	}
}

func every(gap float64, count int, from, until float64) []batch {
	var out []batch
	for at := from; at < until; at += gap {
		out = append(out, batch{at, count})
	}
	return out
}

// A player on an even source is left to its own three target durations. On
// one that comes in bursts it is told to start far enough back to last from
// one to the next, and a player that does, whenever it joins, never runs
// out: its reload and its fetch have two targets of time.
func TestABurstySourceSaysWhereToStart(t *testing.T) {
	for _, c := range []struct {
		name    string
		batches []batch
		hold    int
	}{
		{"even", every(2, 1, 0, 120), 0},
		{"even, after a burst at the start", append([]batch{{0, 15}}, every(2, 1, 2, 120)...), 0},
		{"a burst every ten seconds", every(10, 5, 0, 120), 14},
		{"one long gap", append(every(2, 1, 0, 60), append([]batch{{72, 6}}, every(2, 1, 74, 120)...)...), 18},
		{"stops for a minute", append(every(2, 1, 0, 60), append([]batch{{120, 30}}, every(2, 1, 122, 180)...)...), 24},
		{"just opened with a burst", []batch{{0, 5}, {1, 5}}, 23},
	} {
		e := &epochState{runDir: &runDir{number: 1}, target: 2}
		arrive(e, time.Now(), c.batches...)
		if e.hold != c.hold {
			t.Errorf("%s: start %d s back, want %d", c.name, e.hold, c.hold)
		}
	}
	// Joins at every tenth of a second of a bursty source, after it has been
	// measured: the start position the playlist gives lasts to the end.
	from := time.Now()
	batches := every(10, 5, 0, 200)
	for joined := 30.0; joined < 40; joined += 0.1 {
		e := &epochState{runDir: &runDir{number: 1}, target: 2}
		n := slices.IndexFunc(batches, func(b batch) bool { return b.at > joined })
		arrive(e, from, batches[:n]...)
		_, offset := e.view(time.Minute)
		start := offset.Seconds()
		if start == 0 {
			t.Fatalf("a player that joined at %.1f s is not told where to start", joined)
		}
		held := start // seconds of media ahead of the player
		for _, b := range batches[n:] {
			if left := held - (b.at - joined); left < float64(copyCut) {
				t.Fatalf("a player that joined at %.1f s, %.0f s back, has %.1f s left at %.0f s", joined, start, left, b.at)
			}
			held += 2 * float64(b.count)
		}
		// And it is still inside the window right after the next burst, the
		// smallest there is and none at all included.
		for _, window := range []time.Duration{0, time.Second} {
			_, offset := e.view(window)
			after := *e
			arrive(&after, from, batches[n])
			segs, _ := after.view(window)
			if behind := offset.Seconds() - (batches[n].at - joined) + 10; behind > durationOf(segs).Seconds() {
				t.Fatalf("a player that joined at %.1f s is %.1f s behind a window of %s", joined, behind, durationOf(segs))
			}
		}
	}
}

// What a source was measured to need outlives an outage: the run after it
// has not been measured yet. Nor is an outage a transcode rides through how
// its source sends.
func TestAnOutageIsNotHowASourceSends(t *testing.T) {
	from := time.Now()
	before := &epochState{runDir: &runDir{number: 1}, target: 2}
	arrive(before, from, every(10, 5, 0, 100)...)
	after := &epochState{runDir: &runDir{number: 2}, target: 2}
	after.takeOver(before)
	for i, b := range slices.Concat([]batch{{105, 1}, {105.2, 1}, {105.4, 1}, {105.6, 2}}, every(10, 5, 115, 160)) {
		if arrive(after, from, b); after.hold != 14 {
			t.Fatalf("batch %d after the outage: start %d s back, want 14", i, after.hold)
		}
	}

	even := &epochState{runDir: &runDir{number: 1}, target: 2}
	arrive(even, from, every(2, 1, 0, 60)...)
	even.outage()
	arrive(even, from, every(2, 1, 72, 120)...)
	if even.hold != 0 {
		t.Fatalf("an even source after an outage of twelve seconds: start %d s back", even.hold)
	}
}

// A profile that may not look back is given the newest 24 seconds and no
// more: not for a source that comes in bursts, and not what was on before an
// outage, which 24 seconds of segments would reach once the stream is back.
func TestTheLiveEdgeAloneNeverReachesBack(t *testing.T) {
	from := time.Now()
	bursty := &epochState{runDir: &runDir{number: 1}, target: 2}
	arrive(bursty, from, every(15, 8, 0, 90)...)
	if bursty.hold == 0 || bursty.edge() <= liveEdge {
		t.Fatalf("not an uneven source: hold %d", bursty.hold)
	}
	segs, start := bursty.view(0)
	if held := durationOf(segs); held > liveEdge+time.Second || start > held {
		t.Fatalf("a bursty source: %s of it, to start %s back", held, start)
	}

	before := &epochState{runDir: &runDir{number: 1}, target: 2}
	arrive(before, from, every(2, 1, 0, 60)...)
	after := &epochState{runDir: &runDir{number: 2}, target: 2}
	after.takeOver(before)
	arrive(after, from, batch{120, 1}, batch{122, 1}, batch{124, 1})
	segs, _ = after.view(0)
	if len(segs) != 3 || segs[0].run != after.runDir {
		t.Fatalf("%d segments after an outage of a minute, the first of run %d", len(segs), segs[0].run.number)
	}
	if rewind, _ := after.view(time.Hour); len(rewind) != 33 {
		t.Fatalf("a session that may rewind has %d segments, want all 33", len(rewind))
	}
}

// The start position is what the playlist itself holds when that is less. A
// playlist too short to start three target durations back says nothing. It
// moves, so it is never said as the hold-back (livetv.HoldBackAt).
func TestThePlaylistCarriesItsStartPosition(t *testing.T) {
	e := &epochState{runDir: &runDir{number: 1}, target: 2}
	arrive(e, time.Now(), every(10, 5, 0, 60)...)
	for _, c := range []struct {
		segs int
		want string
	}{
		{len(e.segs), "#EXT-X-START:TIME-OFFSET=-14.0\n"},
		{5, "#EXT-X-START:TIME-OFFSET=-10.0\n"},
		{2, ""},
	} {
		segs := e.segs[len(e.segs)-c.segs:]
		body := string(renderPlaylist(segs, 2, startOffset(segs, e.hold, 2)))
		if !strings.Contains(body, c.want) || strings.Contains(body, "START") != (c.want != "") || strings.Contains(body, "HOLD-BACK") {
			t.Errorf("a playlist of %d segments:\n%s\nwant %q", c.segs, body, c.want)
		}
	}
}

// Segments are dated by the clock they came at, and a session's window with
// them: a burst is of the time before it, never of the time to come, also
// when a source sends what it had again at every reconnect.
func TestSegmentsAreNotDatedAheadOfTheClock(t *testing.T) {
	from := time.Now()
	e := &epochState{runDir: &runDir{number: 1}, target: 2}
	at := 0.0
	take := func(b batch) {
		t.Helper()
		arrive(e, from, b)
		if ahead := e.segs[len(e.segs)-1].end().Sub(from.Add(seconds(b.at))); ahead > time.Millisecond {
			t.Fatalf("the newest segment ends %v ahead of the clock at %.1f s", ahead, b.at)
		}
	}
	for drop := range 6 {
		for _, b := range slices.Concat([]batch{{at + 0.5, 2}, {at + 1, 6}, {at + 1.5, 7}}, every(2, 1, at+3.5, at+40), []batch{{at + 41, 10}}) {
			take(b)
		}
		next := &epochState{runDir: &runDir{number: int64(drop) + 2}, target: 2}
		next.takeOver(e)
		e, at = next, at+45
	}
	take(batch{at, 1})
	// The first segment came as one of two at half a second, before a burst
	// of thirteen.
	if first := e.segs[0].date().Sub(from); first > -seconds(28) {
		t.Fatalf("the first segment is dated %v from its burst", first)
	}
}

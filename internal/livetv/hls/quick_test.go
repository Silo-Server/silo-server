//go:build unix

package hls

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// quickEntry is what a quick playlist lists: a part, or a whole segment.
type quickEntry struct {
	msn   int64
	part  int // -1 for a whole segment
	name  string
	keyed bool
}

var partLine = regexp.MustCompile(`^#EXT-X-PART:DURATION=([0-9.]+),URI="([^"]+)"(,INDEPENDENT=YES)?$`)

// readQuick reads a quick playlist as a player does: segments are numbered on
// from the media sequence, and parts within the segment they come before.
func readQuick(t *testing.T, body []byte) (entries []quickEntry) {
	t.Helper()
	msn, part := int64(-1), 0
	for line := range strings.Lines(string(body)) {
		line = strings.TrimSpace(line)
		switch m := partLine.FindStringSubmatch(line); {
		case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
			n, err := strconv.ParseInt(line[len("#EXT-X-MEDIA-SEQUENCE:"):], 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			msn = n
		case m != nil:
			entries = append(entries, quickEntry{msn: msn, part: part, name: m[2], keyed: m[3] != ""})
			part++
		case line != "" && line[0] != '#':
			entries = append(entries, quickEntry{msn: msn, part: -1, name: line})
			msn, part = msn+1, 0
		}
	}
	return entries
}

// passedPictures is a stream that comes as many pictures at a time as it is told,
// forty a second with a keyframe every two.
type passedPictures struct {
	ring *boundedRing
	all  []byte
	at   int
}

func (p *passedPictures) pass(pictures int) {
	to := min(p.at+pictures*2*188, len(p.all))
	// The reader begins at a block that begins with the tables.
	_ = p.ring.WriteBlocks(slices.Concat(p.all[:2*188], p.all[p.at:to]))
	p.at = to
}

// playlist is r's, once it goes as far as the pictures that were passed. The last of them
// are of a part that is still to end.
func (p *passedPictures) playlist(t *testing.T, r *rendition) livetv.Playlist {
	t.Helper()
	passed := float64(p.at/(2*188)-1) / 40
	late := time.After(20 * time.Second)
	for {
		r.mu.Lock()
		changed := r.changed
		r.mu.Unlock()
		pl := quickPlaylist(t, r, livetv.Await{})
		listed := secondsOf(pl.Body)
		if passed-listed < 2*partTarget {
			return pl
		}
		select {
		case <-changed:
		case <-late:
			t.Fatalf("a playlist of %.2f s, and %.2f s of pictures passed", listed, passed)
		}
	}
}

// secondsOf is how much a playlist lists: its segments, and the parts after the last.
func secondsOf(body []byte) (total float64) {
	last := bytes.LastIndex(body, []byte("#EXTINF"))
	for _, m := range listedLength.FindAllSubmatchIndex(body, -1) {
		if part := body[m[0]+len("#EXT")] == '-'; part == (m[0] > last) {
			seconds, _ := strconv.ParseFloat(string(body[m[2]:m[3]]), 64)
			total += seconds
		}
	}
	return total
}

var listedLength = regexp.MustCompile(`#EXT(?:INF:|-X-PART:DURATION=)([0-9.]+)`)

// lose makes what is still to come lack some packets before it, three times at most.
func (p *passedPictures) lose() {
	for off := p.at; off < len(p.all); off += 188 {
		p.all[off+3] += 5
	}
}

// quickCopy is a copy of such a stream.
func quickCopy(t *testing.T) (r *rendition, pass func(pictures int)) {
	t.Helper()
	r, from := quickCopyOf(t)
	return r, from.pass
}

func quickCopyOf(t *testing.T) (*rendition, *passedPictures) {
	t.Helper()
	ffmpeg := useFakeFFmpeg(t, "through")
	p, _ := testPackager(t, ffmpeg.path, 0)
	from := &passedPictures{ring: newBoundedRing(1 << 20), all: stampedPictures(4000, 80, pcrHz), at: 2 * 188}
	return startRendition(t, p, from.ring, copyPlan(), time.Hour), from
}

func quickPlaylist(t *testing.T, r *rendition, at livetv.Await) livetv.Playlist {
	t.Helper()
	pl, err := r.QuickPlaylist(t.Context(), r.Epoch(), time.Hour, at)
	if err != nil {
		t.Fatal(err)
	}
	return pl
}

// The first playlist of a channel that has just begun is all a player starts on.
// hls.js refuses one without a whole segment. From one without a part it takes it
// that there will be none, and waits for the next whole segment, two seconds. And
// a part of a segment numbered 0 it asks for, and then takes for not loaded.
func TestAPlayerThatTakesPartsBeginsOnTheFirst(t *testing.T) {
	r, pass := quickCopy(t)
	pass(18) // 0.45 s
	select {
	case <-r.Opened():
	case <-time.After(20 * time.Second):
		t.Fatal("nobody can begin on the first part")
	}
	select {
	case <-r.Ready():
		t.Fatal("everybody is told to begin on a third of a second")
	default:
	}
	got := readQuick(t, quickPlaylist(t, r, livetv.Await{}).Body)
	want := []quickEntry{{1, 0, "part_000001_00.ts", true}, {1, -1, "part_000001_00.ts", false}}
	if !slices.Equal(got, want) {
		t.Errorf("the first playlist lists %+v, want %+v", got, want)
	}
	if master := string(r.QuickMaster()); !strings.Contains(master, "e/1/index.m3u8") {
		t.Errorf("the master is %q", master)
	}
	if r.Master() != nil {
		t.Error("there is a master for players that need a whole segment")
	}
}

// Only the first piece of the opening segment begins with a keyframe, and hls.js
// fails for good when it starts at another. Those who come when the distance they
// are to keep ends in there start at the first.
func TestNobodyStartsAtAPieceWithoutAKeyframe(t *testing.T) {
	r, from := quickCopyOf(t)
	from.pass(18)
	<-r.Opened()
	tag := func(body []byte, name string) (value float64) {
		if m := regexp.MustCompile(name + `=-?([0-9.]+)`).FindSubmatch(body); m != nil {
			value, _ = strconv.ParseFloat(string(m[1]), 64)
		}
		return value
	}
	moved := 0
	for range 100 { // ten seconds
		from.pass(4)
		list := from.playlist(t, r)
		body := list.Body
		if said := tag(body, "TIME-OFFSET"); math.Abs(said-list.StartOffset.Seconds()) > 0.001 {
			t.Errorf("the playlist says to start %.1f s from the end, and its session %v", said, list.StartOffset)
		}
		var pieces []float64 // where the pieces begin, and where they end
		at := 0.0
		for line := range strings.Lines(string(body)) {
			var length float64
			if _, err := fmt.Sscanf(line, "#EXTINF:%f,", &length); err == nil {
				if len(pieces) == 0 {
					pieces = append(pieces, 0)
				}
				at += length
				if len(pieces) < 9 && at < 2.1 {
					pieces = append(pieces, at)
				}
			}
		}
		at = secondsOf(body)
		start := tag(body, "TIME-OFFSET")
		if start > 0 {
			moved++
		} else {
			start = tag(body, "PART-HOLD-BACK")
		}
		if from := at - start; from > pieces[1]-0.05 && from < pieces[len(pieces)-1] {
			t.Errorf("a player starts %.2f s into the channel, where there is no keyframe:\n%s", from, body)
		}
	}
	if moved == 0 || moved > 25 {
		t.Errorf("%d of 100 playlists name another start than the usual", moved)
	}
}

// hls.js gives up on a playlist after four fifths of the target duration it names.
func TestAPlaylistIsNotHeldForLongerThanAPlayerWaits(t *testing.T) {
	for _, plan := range []livetv.RenditionPlan{copyPlan(), {VideoCodec: "h264"}} {
		e := &epochState{runDir: &runDir{number: 1}, target: 2}
		r := &rendition{cur: e, req: livetv.PackageRequest{Plan: plan}}
		e.put([]segment{{duration: 2, size: 1, parts: []part{{seconds: 2, keyed: true}}}}, time.Now())
		m := regexp.MustCompile(`#EXT-X-TARGETDURATION:(\d+)`).FindSubmatch(r.quickPlaylistLocked(e, time.Hour).Body)
		target, _ := strconv.Atoi(string(m[1]))
		if hold := r.playlistHold(); hold < time.Second || hold > time.Duration(target)*700*time.Millisecond {
			t.Errorf("held for %v, of a target duration of %d s", hold, target)
		}
	}
}

// However a player takes a channel, in parts or in whole segments or first one
// and then the other, it gets each byte once and in order.
func TestPartsAndSegmentsAreTheSameStream(t *testing.T) {
	r, from := quickCopyOf(t)
	from.pass(18)
	<-r.Opened()
	var parts, whole bytes.Buffer
	seen := map[string]bool{}
	for range 100 { // ten seconds, a player that looks now and then
		from.pass(4)
		for _, e := range readQuick(t, from.playlist(t, r).Body) {
			if key := fmt.Sprint(e.name, e.part >= 0); seen[key] {
				continue
			} else {
				seen[key] = true
			}
			if e.part >= 0 {
				parts.Write(readAll(t, r, e.name))
			} else {
				whole.Write(readAll(t, r, e.name))
			}
		}
	}
	if whole.Len() == 0 || !bytes.HasPrefix(parts.Bytes(), whole.Bytes()) {
		t.Errorf("%d bytes in parts are not what %d bytes in segments are", parts.Len(), whole.Len())
	}
	// Those who take whole segments are given the first undivided, and the rest
	// under the same numbers.
	pl, err := r.Playlist(t.Context(), 1, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	var plain bytes.Buffer
	for _, name := range segmentsOf(t, pl.Body) {
		plain.Write(readAll(t, r, name))
	}
	if !bytes.HasPrefix(parts.Bytes(), plain.Bytes()) || bytes.Contains(pl.Body, []byte("PART")) || !bytes.Contains(pl.Body, []byte("#EXT-X-MEDIA-SEQUENCE:1\n")) {
		t.Errorf("the playlist of a player that takes no parts:\n%s", pl.Body)
	}
}

// A held playlist is answered with the part it was asked for, as soon as there
// is one, and not before.
func TestAPlaylistIsHeldForThePartItIsAskedFor(t *testing.T) {
	r, pass := quickCopy(t)
	pass(18)
	<-r.Opened()
	answered := make(chan livetv.Playlist, 1)
	go func() {
		pl, err := r.QuickPlaylist(context.WithoutCancel(t.Context()), 1, time.Hour, livetv.Await{Set: true, Segment: 3, Part: 0})
		if err != nil {
			t.Error(err)
		}
		answered <- pl
	}()
	pass(8) // the second piece
	waitFor(t, "the piece before it", func() bool { return len(readQuick(t, quickPlaylist(t, r, livetv.Await{}).Body)) == 4 })
	select {
	case pl := <-answered:
		t.Fatalf("answered before there is such a part:\n%s", pl.Body)
	default:
	}
	pass(14)
	select {
	case pl := <-answered:
		if got := readQuick(t, pl.Body); got[len(got)-1].msn < 3 {
			t.Errorf("answered without the piece: %+v", got)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("not answered when the part was there")
	}
}

// A player that waits for a stream that is over is told so, not left waiting.
func TestAHeldPlaylistEndsWithItsRendition(t *testing.T) {
	r, pass := quickCopy(t)
	pass(18)
	<-r.Opened()
	failed := make(chan error, 1)
	go func() {
		_, err := r.QuickPlaylist(context.WithoutCancel(t.Context()), 1, time.Hour, livetv.Await{Set: true, Segment: 2})
		failed <- err
	}()
	if err := r.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-failed:
		if !errors.Is(err, livetv.ErrIngestEnded) {
			t.Errorf("answered %v", err)
		}
	case <-time.After(livetv.QuickWait / 2):
		t.Fatal("still held after the end")
	}
}

// The parts a player was given may not become another segment's: a run that ends
// in the middle of a segment leaves them one, and the next goes on after it.
func TestWhatWasGivenInPartsStaysWhenARunEnds(t *testing.T) {
	r, from := quickCopyOf(t)
	from.pass(18)
	<-r.Opened()
	from.pass(80 + 40) // the first segment, and a second more
	var last quickEntry
	waitFor(t, "parts of the second segment", func() bool {
		got := readQuick(t, quickPlaylist(t, r, livetv.Await{}).Body)
		last = got[len(got)-1]
		return strings.HasPrefix(last.name, "part_000002_") && last.part >= 2
	})
	given := readAll(t, r, last.name)
	from.lose()
	from.pass(4 * 80)
	waitFor(t, "a segment of the next run", func() bool {
		return bytes.Contains(quickPlaylist(t, r, livetv.Await{}).Body, []byte("#EXT-X-DISCONTINUITY\n"))
	})
	if !bytes.Equal(readAll(t, r, last.name), given) {
		t.Error("a part that was given is another now")
	}
	r.mu.Lock()
	closed := forParts(r.cur.segs)[1]
	r.mu.Unlock()
	if whole := int64(len(readAll(t, r, closed.name))); whole != closed.parts[len(closed.parts)-1].to {
		t.Errorf("%s has %d bytes, and its parts %d", closed.name, whole, closed.parts[len(closed.parts)-1].to)
	}
	if r.Epoch() != 1 {
		t.Errorf("players are sent to epoch %d", r.Epoch())
	}
}

// Players that are given parts have a second or two in hand. After a loss they go on
// with the next run's first part, and not with its first segment, also one that came for
// whole segments lately. Nobody else's playlist changes before that is whole, nor when
// such players were there once.
func TestANewRunGoesOnFromItsFirstPart(t *testing.T) {
	for _, players := range []string{"by parts", "by whole segments", "gone", "none"} {
		r, from := quickCopyOf(t)
		from.pass(18)
		<-r.Opened()
		if players == "by whole segments" || players == "gone" {
			quickPlaylist(t, r, livetv.Await{})
		}
		from.pass(320)
		waitFor(t, "four segments", func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.cur != nil && r.cur.last >= 4
		})
		var before livetv.Playlist
		switch players {
		case "by parts":
			quickPlaylist(t, r, livetv.Await{})
			before, _ = r.Playlist(t.Context(), 1, time.Hour)
		case "gone":
			leftForGood(r)
		}
		from.lose()
		from.pass(62 + 30) // to the next keyframe, and three quarters of a second
		served := func() (n, last int64) {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.cur.number, r.cur.last
		}
		if players == "gone" || players == "none" {
			waitFor(t, "the next run's parts", func() bool {
				r.mu.Lock()
				defer r.mu.Unlock()
				return r.cur.number == 2 || r.pending != nil && r.pending.number == 2 && len(r.pending.cut.grown(0).parts) >= 2
			})
			if n, _ := served(); n != 1 {
				t.Errorf("players of parts: %s. The next run is served before it has a segment", players)
			}
			continue
		}
		waitFor(t, "the next run, before anybody asks again", func() bool { n, _ := served(); return n == 2 })
		if now, err := r.Playlist(t.Context(), 1, time.Hour); err != nil || !bytes.HasPrefix(now.Body, before.Body) {
			t.Errorf("players: %s. Those of whole segments had\n%s\nand now, %v:\n%s", players, before.Body, err, now.Body)
		}
		var body []byte
		waitFor(t, "the next run's parts", func() bool {
			body = quickPlaylist(t, r, livetv.Await{}).Body
			_, after, ok := bytes.Cut(body, []byte("#EXT-X-DISCONTINUITY\n#EXT-X-PART:"))
			return ok && bytes.Count(after, []byte("#EXT-X-PART:")) >= 1
		})
		n, last := served()
		if n != 2 || r.Epoch() != 1 || !strings.Contains(string(body), "#EXT-X-DISCONTINUITY\n#EXT-X-PART:DURATION=0.350000,URI=\""+partName(last+1, 0)+"\",INDEPENDENT=YES") {
			t.Errorf("run %d after segment %d:\n%s", n, last, body)
		}
		from.pass(160)
		waitFor(t, "its first segment", func() bool { _, now := served(); return now > last })
		if body := quickPlaylist(t, r, livetv.Await{}).Body; bytes.Count(body, []byte("#EXT-X-DISCONTINUITY\n")) != 1 {
			t.Errorf("the run is set off from the one before it:\n%s", body)
		}
	}
}

// A run can end between its first part and anybody's look at it. It leaves nothing, and
// what the next one writes comes after one discontinuity: a player that is told of it
// before and after the segments ahead of it are gone has to be told the same number.
func TestARunNobodySawIsNoDiscontinuity(t *testing.T) {
	r, from := quickCopyOf(t)
	from.pass(18)
	<-r.Opened()
	from.pass(160)
	waitFor(t, "two segments", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.cur != nil && r.cur.last >= 2
	})
	quickPlaylist(t, r, livetv.Await{})
	run := func(n int64) func() bool {
		return func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.cur.number == n
		}
	}
	from.lose()
	from.pass(62 + 20)
	waitFor(t, "the second run", run(2))
	from.lose()
	from.pass(60 + 14*80 + 20)
	waitFor(t, "the third run", run(3))
	numberOf := func(window time.Duration) (name string, n, listed int) {
		pl, err := r.QuickPlaylist(t.Context(), 1, window, livetv.Await{})
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.Lines(string(pl.Body)) {
			line = strings.TrimSpace(line)
			if after, ok := strings.CutPrefix(line, "#EXT-X-DISCONTINUITY-SEQUENCE:"); ok {
				n, _ = strconv.Atoi(after)
			} else if line == "#EXT-X-DISCONTINUITY" {
				n++
			} else if strings.HasPrefix(line, "seg_") {
				name, listed = line, listed+1
			}
		}
		return name, n, listed
	}
	var name string
	var before, after int
	waitFor(t, "enough segments for some to be left out, and none between two looks", func() bool {
		last, n, all := numberOf(time.Hour)
		now, m, some := numberOf(time.Nanosecond)
		name, before, after = now, n, m
		return now == last && all > some && all >= 4
	})
	if before != 1 || after != before {
		t.Errorf("%s comes after %d discontinuities, and then after %d", name, before, after)
	}
}

// Runs can end one after the other within their first segment. What players were given of
// those is listed for them, but others wait for whole segments: those say how long
// segments are, and they would have to begin again.
func TestPiecesOfRunsThatEndedAreNothingToBeginOn(t *testing.T) {
	r, from := quickCopyOf(t)
	from.all = picturesKeyed(1200, pcrHz, func(i int) bool { return i%160 == 0 })
	from.pass(18)
	<-r.Opened()
	from.pass(38)
	for run := int64(1); run <= 3; run++ {
		waitFor(t, "parts of the run", func() bool {
			body := quickPlaylist(t, r, livetv.Await{}).Body
			return bytes.Contains(body, fmt.Appendf(nil, "part_%06d_02.ts", run))
		})
		from.lose()
		from.pass(160)
	}
	waitFor(t, "parts of the fourth run", func() bool {
		return bytes.Contains(quickPlaylist(t, r, livetv.Await{}).Body, []byte("part_000004_02.ts"))
	})
	select {
	case <-r.Ready():
		t.Error("a player of whole segments is let in before there is one")
	default:
	}
	if pl, err := r.Playlist(t.Context(), 1, time.Hour); !errors.Is(err, livetv.ErrNotFound) {
		t.Errorf("a playlist before there is a whole segment, %v:\n%s", err, pl.Body)
	}
	from.pass(2 * 160)
	select {
	case <-r.Ready():
	case <-time.After(20 * time.Second):
		t.Fatal("no player is let in after two whole segments")
	}
	pl, err := r.Playlist(t.Context(), 1, time.Hour)
	if err != nil || !bytes.Contains(pl.Body, []byte("#EXT-X-TARGETDURATION:4\n")) {
		t.Errorf("%v in:\n%s", err, pl.Body)
	}
}

// A hardware encoder that fails before it has made a segment is broken, also where its
// parts already went on in the epoch of the run before, whose segments they are not.
func TestAnEncoderThatFailsAfterItsFirstPartHasFailed(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "through")
	p, _ := testPackager(t, ffmpeg.path, 0)
	p.cfg.Encoder = func(context.Context) (Encoder, func()) { return Encoder{Backend: BackendNVENC, Device: "0"}, func() {} }
	from := &passedPictures{ring: newBoundedRing(1 << 20), all: stampedPictures(4000, 80, pcrHz), at: 2 * 188}
	r := startRendition(t, p, from.ring, convertedPlan(), time.Hour)
	from.pass(18)
	<-r.Opened()
	from.pass(160)
	served := func(run, segments int64) func() bool {
		return func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.cur != nil && r.cur.number == run && r.cur.last >= segments
		}
	}
	waitFor(t, "two segments", served(1, 2))
	quickPlaylist(t, r, livetv.Await{})
	from.pass(20) // the next run reads from here: no keyframe
	fail := func() {
		t.Helper()
		if err := syscall.Kill(ffmpeg.lastPID(t), syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
	}
	fail()
	waitFor(t, "the next run", func() bool { return ffmpeg.starts() == 2 })
	if !r.currentEncoder().hardware() {
		t.Fatal("an encoder that made segments is given up at its first failure")
	}
	waitFor(t, "its first part", func() bool { from.pass(4); return served(2, 2)() })
	fail()
	waitFor(t, "the third run", func() bool { return ffmpeg.starts() == 3 })
	if r.currentEncoder().hardware() {
		t.Error("an encoder that made no segment is used again")
	}
}

// Nor may one that a player had by its hint, before any playlist listed it.
func TestAPartThatWasHintedAtStaysWhenARunEnds(t *testing.T) {
	r, from := quickCopyOf(t)
	from.pass(18)
	<-r.Opened()
	from.pass(147) // two segments, and an eighth of a second of the third
	const next = "part_000003_00.ts"
	waitFor(t, "the hint", func() bool {
		return bytes.Contains(quickPlaylist(t, r, livetv.Await{}).Body, []byte(`#EXT-X-PRELOAD-HINT:TYPE=PART,URI="`+next+`"`))
	})
	came := make(chan bool, 1)
	go func() { came <- r.AwaitPart(context.WithoutCancel(t.Context()), 1, next) }()
	from.pass(12)
	if !<-came {
		t.Fatal("the part did not come")
	}
	given := readAll(t, r, next)
	from.lose()
	from.pass(4 * 80)
	waitFor(t, "segments of the next run", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.cur.number == 2 && r.cur.last >= 4
	})
	if now := readAll(t, r, next); !bytes.Equal(now, given) {
		t.Errorf("a part of %d bytes is one of %d now", len(given), len(now))
	}
}

// Keyframes that come unevenly are learned from until somebody may have been told a target
// duration: with a source that sends blocks, the first segment is there before the feed has
// read far.
func TestTheTargetHasRoomForWhatIsKnownWhenAChannelIsReady(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	c := newCutter(root, func(n int64) string { return segmentFile(copyPlan(), n) }, copyCut, nil)
	defer func() { _ = c.file.Close() }()
	stream := picturesKeyed(400, 0, func(i int) bool { return i%80 == 0 })
	ep := &epochState{runDir: &runDir{number: 1, root: root}, cut: c}
	r := &rendition{req: livetv.PackageRequest{Plan: copyPlan(), Window: time.Hour}, ctx: t.Context(), logger: slog.New(slog.DiscardHandler), pending: ep,
		changed: make(chan struct{}), opened: make(chan struct{}), ready: make(chan struct{})}
	for segments, gap := range []float64{2, 2.5, 3} {
		r.keys.add([]float64{gap})
		// The tables, and pictures to one after the next keyframe.
		if err := c.write(stream[2*188*(80*segments+2*min(segments, 1)) : 2*188*(80*segments+82)]); err != nil {
			t.Fatal(err)
		}
		if segments == 2 {
			r.readyOnce.Do(func() { close(r.ready) })
		}
		if _, err := r.poll(ep); err != nil {
			t.Fatal(err)
		}
		if want := []int{2, 3, 3}[segments]; ep.last != int64(segments+1) || ep.target != want {
			t.Errorf("after %d segments and a gap of %v s: a target duration of %d s, want %d", ep.last, gap, ep.target, want)
		}
	}
}

// A run that goes on from its first part can turn out to have a first segment that is longer
// than those before it. It is the first of the next epoch then, as it is when nobody takes
// parts, and the run goes on.
func TestARunThatDoesNotFitAfterAllBeginsTheNextEpoch(t *testing.T) {
	r, from := quickCopyOf(t)
	from.all = picturesKeyed(1200, pcrHz, func(i int) bool { return i <= 240 && i%80 == 0 || i > 240 && i%120 == 0 })
	from.pass(18)
	<-r.Opened()
	from.pass(262)
	waitFor(t, "three segments", func() bool {
		return bytes.Contains(quickPlaylist(t, r, livetv.Await{}).Body, []byte("seg_000003.ts"))
	})
	if _, err := r.Playlist(t.Context(), 1, time.Hour); err != nil { // and is told two seconds
		t.Fatal(err)
	}
	from.lose()
	from.pass(120) // to one second into the next run
	waitFor(t, "parts of the next run", func() bool {
		body := quickPlaylist(t, r, livetv.Await{}).Body
		return bytes.Contains(body, []byte("#EXT-X-DISCONTINUITY\n")) && r.Epoch() == 1
	})
	from.pass(230)
	waitFor(t, "two segments of the next epoch", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.cur.n == 2 && r.cur.last >= 2
	})
	r.mu.Lock()
	runs, target, first := r.nextRun, r.cur.target, r.cur.segs[0]
	r.mu.Unlock()
	if runs != 2 || target != 3 || first.duration != 3 || first.splice != 0 {
		t.Errorf("run %d has a target duration of %d s and begins with %+v", runs, target, first)
	}
	whole, err := r.Playlist(t.Context(), 2, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range append(readQuick(t, whole.Body), readQuick(t, quickPlaylist(t, r, livetv.Await{}).Body)...) {
		if seg, err := r.OpenSegment(t.Context(), 2, e.name); err != nil {
			t.Errorf("%s: %v", e.name, err)
		} else {
			_ = seg.Close()
		}
	}
}

// A conversion that has a segment longer than it was told to make begins again, as ever.
func TestAConversionThatDoesNotFitBeginsNoEpoch(t *testing.T) {
	c, root := cutStream(t, picturesKeyed(130, 0, func(i int) bool { return i%120 == 0 }), nil)
	ep := &epochState{runDir: &runDir{number: 2, root: root}, n: 1, target: 2, told: true, whole: true, last: 1, cut: c}
	r := &rendition{req: livetv.PackageRequest{Plan: convertedPlan(), Window: time.Hour}, ctx: t.Context(), logger: slog.New(slog.DiscardHandler), cur: ep,
		changed: make(chan struct{}), opened: make(chan struct{}), ready: make(chan struct{})}
	if _, err := r.poll(ep); !errors.Is(err, errTargetExceeded) || ep.n != 1 || ep.target != 2 {
		t.Errorf("epoch %d with a target duration of %d s: %v", ep.n, ep.target, err)
	}
}

// A run that goes on for another can have its first segments at once, the second
// longer than the first and than those before it.
func TestAReplacementRunLearnsFromAllItHas(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	c := newCutter(root, func(n int64) string { return segmentFile(copyPlan(), n) }, copyCut, nil)
	if err := c.write(picturesKeyed(400, 0, func(i int) bool { return i == 0 || i == 80 || i == 240 || i == 320 })); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.file.Close() }()
	for _, told := range []bool{false, true} {
		before := &epochState{runDir: &runDir{number: 1, root: root}, n: 1, target: 2, told: told}
		ep := &epochState{runDir: &runDir{number: 2, root: root}, cut: c}
		r := &rendition{req: livetv.PackageRequest{Plan: copyPlan(), Window: time.Hour}, ctx: t.Context(), logger: slog.New(slog.DiscardHandler), cur: before, pending: ep,
			changed: make(chan struct{}), opened: make(chan struct{}), ready: make(chan struct{})}
		if _, err := r.poll(ep); (err != nil) != told {
			t.Errorf("a player was told the target duration %v: %v", told, err)
		} else if !told && (ep.last != 3 || ep.target < 4) {
			t.Errorf("%d segments with a target duration of %d s", ep.last, ep.target)
		}
	}
}

// Nor when the segment came to be too long to list: the next run is another epoch.
func TestPartsOfASegmentTooLongToListAreNotReplaced(t *testing.T) {
	r, from := quickCopyOf(t)
	from.all = picturesKeyed(1100, pcrHz, func(i int) bool {
		// The first segment is as long as any may be, and the one from 480 on longer.
		return i == 0 || i%80 == 0 && i >= 240 && (i <= 480 || i >= 780)
	})
	from.pass(18)
	<-r.Opened()
	from.pass(322)
	waitFor(t, "the second segment", func() bool {
		return bytes.Contains(quickPlaylist(t, r, livetv.Await{}).Body, []byte("seg_000002.ts"))
	})
	from.lose() // a stream is given up when its first run has such a gap
	from.pass(180)
	run := func(n int64) bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.cur.number == n
	}
	// What is listed last is of that one once the segment before it was taken in.
	taken := func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.cur.number == 2 && r.cur.read > 0
	}
	var given string
	waitFor(t, "parts of the segment that gets too long", func() bool {
		if !taken() {
			return false
		}
		got := readQuick(t, quickPlaylist(t, r, livetv.Await{}).Body)
		given = got[len(got)-1].name
		return got[len(got)-1].part >= 0
	})
	from.pass(500)
	waitFor(t, "a segment of the third run", func() bool { return run(3) })
	if r.Epoch() != 2 {
		t.Errorf("the epoch %s was given in goes on with other segments", given)
	}
}

// Until that one has a segment, players still have what they were given.
func TestPartsOfASegmentTooLongToListStayUntilTheNextEpoch(t *testing.T) {
	r, from := quickCopyOf(t)
	from.all = picturesKeyed(1100, pcrHz, func(i int) bool { return i%80 == 0 && (i <= 160 || i >= 560) })
	from.pass(18)
	<-r.Opened()
	from.pass(160 + 320) // two segments of two seconds, and eight seconds of the next
	last := func() (e quickEntry, err error) {
		pl, err := r.QuickPlaylist(t.Context(), 1, time.Hour, livetv.Await{})
		if got := readQuick(t, pl.Body); len(got) > 0 {
			e = got[len(got)-1]
		}
		return e, err
	}
	var given quickEntry
	waitFor(t, "parts of the segment that gets too long", func() bool {
		given, _ = last()
		return strings.HasPrefix(given.name, "part_000003_") && given.part >= 29
	})
	// Another player was told a target duration of two seconds.
	if _, err := r.Playlist(t.Context(), 1, time.Hour); err != nil {
		t.Fatal(err)
	}
	from.lose()
	from.pass(20) // no keyframe yet
	waitFor(t, "the end of the first run", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.nextRun > 1 && r.cur.over
	})
	if now, err := last(); err != nil || now.msn < given.msn || now.part < given.part {
		t.Errorf("the playlist went from %+v back to %+v, %v", given, now, err)
	}
	seg, err := r.OpenSegment(t.Context(), 1, given.name)
	if err != nil {
		t.Fatalf("a part that was given is gone: %v", err)
	}
	_ = seg.Close()
	from.pass(400)
	waitFor(t, "the next epoch", func() bool { return r.Epoch() == 2 })
	if _, err := last(); !errors.Is(err, livetv.ErrEpochRetired) {
		t.Errorf("the epoch that is over answers %v", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.dirs) != 1 {
		t.Errorf("%d directories are kept", len(r.dirs))
	}
}

// What a run leaves of a segment is for those who have its parts. It can be longer than
// others were told that any is, and begin with what the next run begins with. The others are
// given what they are without anybody who takes parts, and each segment has one number for
// good.
func TestWhatARunLeavesIsForThoseWithItsParts(t *testing.T) {
	t.Run("a second", func(t *testing.T) {
		testWhatARunLeaves(t, 40, func(i int) bool { return i%80 == 0 })
	})
	t.Run("three seconds", func(t *testing.T) {
		testWhatARunLeaves(t, 120, func(i int) bool { return i%80 == 0 && (i <= 160 || i >= 400) })
	})
}

func testWhatARunLeaves(t *testing.T, left int, keyed func(i int) bool) {
	lengths := regexp.MustCompile(`#EXT.*`)
	var alone string
	for _, byParts := range []bool{false, true} {
		r, from := quickCopyOf(t)
		from.all = picturesKeyed(2400, pcrHz, keyed)
		from.pass(18)
		<-r.Opened()
		from.pass(160 + left) // two segments of two seconds, and what is left of the next
		waitFor(t, "the second segment", func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.cur.last == 2
		})
		whole := func(window time.Duration) string {
			pl, err := r.Playlist(t.Context(), 1, window)
			if err != nil {
				t.Fatalf("by parts %t: %v", byParts, err)
			}
			return string(pl.Body)
		}
		whole(time.Hour) // and is told a target duration of two seconds
		given := partName(3, left/20)
		var part []byte
		if byParts {
			waitFor(t, given, func() bool { return bytes.Contains(quickPlaylist(t, r, livetv.Await{}).Body, []byte(given)) })
			part = readAll(t, r, given)
		}
		from.lose()
		from.pass(20)
		waitFor(t, "the end of the first run", func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.nextRun > 1
		})
		from.pass(300)
		waitFor(t, "segments of the next run", func() bool { return strings.Count(whole(time.Hour), "#EXTINF") >= 4 })
		first := lengths.FindAllString(whole(time.Hour), 9)
		if !byParts {
			alone = strings.Join(first, "\n")
			if !strings.Contains(alone, "#EXT-X-DISCONTINUITY") {
				t.Fatalf("no run was lost:\n%s", alone)
			}
			continue
		}
		if got := strings.Join(first, "\n"); got != alone {
			t.Errorf("beside a player of parts:\n%s\n\nand alone:\n%s", got, alone)
		}
		if now := readAll(t, r, given); !bytes.Equal(now, part) || !bytes.HasPrefix(readAll(t, r, "part_000003.ts"), []byte{tsSync}) ||
			!bytes.Contains(quickPlaylist(t, r, livetv.Await{}).Body, []byte("\npart_000003.ts\n")) {
			t.Errorf("the parts of the third segment are gone, or others")
		}
		// Whoever is not given it may not have it either.
		if _, err := r.OpenSegment(t.Context(), 1, "seg_000003.ts"); !errors.Is(err, livetv.ErrNotFound) {
			t.Errorf("a player of whole segments is let have what its playlist lacks: %v", err)
		}
		number := func(window time.Duration) map[string]int64 {
			numbers := map[string]int64{}
			for _, e := range readQuick(t, []byte(whole(window))) {
				numbers[e.name] = e.msn
			}
			return numbers
		}
		var all map[string]int64
		waitFor(t, "more than fits the live edge", func() bool {
			from.pass(200)
			all = number(time.Hour)
			return len(all) > 16
		})
		some := number(time.Nanosecond)
		if len(some) < livetv.LiveEdgeSegments {
			t.Errorf("a live edge of %d segments", len(some))
		}
		for name, n := range some {
			if had, ok := all[name]; ok && had != n {
				t.Errorf("%s is number %d, and %d in a shorter window", name, had, n)
			}
		}
	}
}

// A window counts what is listed: with what only some are given, a playlist of whole
// segments would lose as much of it as that lasts.
func TestAWindowIsOfWhatIsListed(t *testing.T) {
	e := &epochState{runDir: &runDir{number: 1}, target: 2}
	r := &rendition{cur: e, req: livetv.PackageRequest{Window: time.Minute}, changed: make(chan struct{})}
	listed := func(when string, atLeast, atMost time.Duration) {
		t.Helper()
		for i := range 100 {
			e.put([]segment{{duration: 2, size: 1, parts: []part{{seconds: 2}}, tail: i%10 == 5}}, time.Now())
			r.pruneLocked(e)
			if lasts := durationOf(e.wholes()); (i > 50 || when != "") && (lasts < atLeast || lasts > atMost) {
				t.Fatalf("%s segment %d: a window of %v", when, i, lasts)
			}
			// Nothing that is kept is left out: it would be back with a longer window.
			begins := fmt.Sprintf("#EXT-X-MEDIA-SEQUENCE:%d\n", e.numberOf(e.segs[0].seq, 0))
			if parts := r.quickPlaylistLocked(e, time.Minute).Body; !bytes.Contains(parts, []byte(begins)) {
				t.Fatalf("%s segment %d: not %sbut\n%s", when, i, begins, parts)
			}
		}
	}
	listed("", time.Minute, time.Minute)
	r.shed(10)
	left := durationOf(e.wholes())
	if left > 50*time.Second || left < 30*time.Second {
		t.Errorf("the sweeper left %v of a minute", left)
	}
	listed("after the sweeper,", left, left)
	r.shed(100)
	if left := durationOf(e.wholes()); left < e.edge() {
		t.Errorf("the sweeper left %v, less than the live edge", left)
	}
}

// A full disk ends the cutter, and the run with it.
func TestAFullDiskEndsARun(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "through")
	p, _ := testPackager(t, ffmpeg.path, 0)
	from := &passedPictures{ring: newBoundedRing(1 << 20), all: stampedPictures(400, 80, pcrHz), at: 2 * 188}
	from.pass(200)
	r := newRendition(t.Context(), p, livetv.PackageRequest{IngestID: "ingest1", Plan: copyPlan(), Input: from.ring.Reader})
	run, err := r.newEpoch()
	if err != nil {
		t.Fatal(err)
	}
	run.cut.file = fullDisk(t)
	if got := r.runEpoch(run, r.req.Input(), nil); got.out != outDiskFull {
		t.Errorf("the run ended for %v (%v)", got.out, got.err)
	}
	r.finish(nil)
}

// Other ends of the run can be seen before that one, such as the end of its input. The disk
// is what it ended for all the same.
func TestAFullDiskIsWhatARunEndsFor(t *testing.T) {
	for _, full := range []bool{true, false} {
		c, _ := cutStream(t, nil, nil)
		if full {
			c.file = fullDisk(t)
		}
		cut, err := c.begin()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cut.to.Write(stampedPictures(10, 80, pcrHz)); err != nil {
			t.Fatal(err)
		}
		cut.started() // the process has ended: what it wrote is all there is
		<-cut.done
		stderr := newStderrLog(nil)
		for _, seen := range []outcome{outEOF, outExited, outStalled, outLapped} {
			want := seen
			if full {
				want = outDiskFull
			}
			if got := endOf(seen, cut, stderr); got != want {
				t.Errorf("the disk full %t: ended for %v, and %v was seen; want %v", full, got, seen, want)
			}
		}
		stderr.close()
	}
}

// fullDisk is a file on a disk that is full.
func fullDisk(t *testing.T) *os.File {
	t.Helper()
	full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if err != nil {
		t.Skip("this system has no device that is always full")
	}
	t.Cleanup(func() { _ = full.Close() })
	return full
}

// A source can break off within every segment. What that leaves is kept until there is a
// whole one, so it does not go on for good, whatever its runs end for.
func TestAChannelThatFinishesNoSegmentEnds(t *testing.T) {
	ffmpeg := useFakeFFmpeg(t, "exit")
	p, _ := testPackager(t, ffmpeg.path, 0)
	for name, tc := range map[string]struct {
		tails, wholes int
		goesOn        bool
	}{"a few": {maxBrokenOff, 0, true}, "too many": {maxBrokenOff + 1, 0, false}, "many, and a segment": {maxBrokenOff + 1, 1, true}} {
		r := newRendition(t.Context(), p, livetv.PackageRequest{IngestID: "ingest1", Plan: copyPlan(), Input: newBoundedRing(1 << 20).Reader})
		run, err := r.newEpoch()
		if err != nil {
			t.Fatal(err)
		}
		before := &epochState{runDir: &runDir{number: 1, held: 100}, target: 2}
		for i := range tc.tails + tc.wholes {
			before.put([]segment{{file: "x.ts", duration: 2, run: before.runDir, tail: i < tc.tails}}, time.Now())
		}
		r.cur = before
		r.run(run) // until it has restarted too often
		if goesOn := r.nextRun > 1; goesOn != tc.goesOn || !errors.Is(r.Err(), livetv.ErrPackagerFailed) {
			t.Errorf("%s: goes on %t, want %t, and ended with %v", name, goesOn, tc.goesOn, r.Err())
		}
	}
}

// A channel that begins with a burst is ready before a second is over. How many bits it
// has is known then too, which a player with a limit waits for.
func TestTheRateIsKnownAfterABurst(t *testing.T) {
	e := &epochState{runDir: &runDir{number: 1}, target: 2}
	r := &rendition{cur: e, began: time.Now()}
	r.tookSegmentsLocked(e, []segment{{duration: 2, size: 500_000}, {duration: 2, size: 1_000_000}})
	if got := r.Stats(); got.OutputBitrate != 4_000_000 || got.Speed != 0 {
		t.Errorf("%d bits a second at a speed of %v, want 4000000 and none", got.OutputBitrate, got.Speed)
	}
}

// The file of a segment also has the lead that only players of parts are given of it, and
// a sweeper that is told of less ends a channel that had made enough room.
func TestTheSweeperIsToldOfAllOfAFile(t *testing.T) {
	e := &epochState{runDir: &runDir{number: 1}, target: 2}
	r := &rendition{cur: e, changed: make(chan struct{})}
	for range 30 {
		e.put([]segment{{duration: 2, size: 100, lead: lead{seconds: 0.1, bytes: 10}}}, time.Now())
	}
	if freed, leaving := r.shed(1), r.leaving(); freed != 110 || leaving != 110 {
		t.Errorf("%d bytes are freed, and %d on their way out, of a file of 110", freed, leaving)
	}
}

// What only some are given is nothing for the others to begin on. The first two of theirs
// will do, though one is short: where sound came before the first picture.
func TestAPlayerOfWholeSegmentsBeginsOnThose(t *testing.T) {
	e := &epochState{runDir: &runDir{number: 1}, target: 2, media: 1}
	r := &rendition{cur: e, began: time.Now(), ready: make(chan struct{}), opened: make(chan struct{})}
	for _, s := range []segment{{duration: 5, tail: true}, {duration: 1.5}, {duration: 2}} {
		select {
		case <-r.ready:
			t.Fatalf("ready with %+v", e.segs)
		default:
		}
		e.put([]segment{s}, time.Now())
		r.readyLocked(e)
	}
	select {
	case <-r.ready:
	default:
		t.Error("not ready with two segments")
	}
}

// What is left of a segment that a run ended within can be much longer than the others.
// It would have every player begin that much further back for as long as the epoch goes on.
func TestALongRestHasNobodyBeginFurtherBack(t *testing.T) {
	for name, tc := range map[string]struct {
		keyed  func(i int) bool
		before int // pictures until the loss, after the first 18
		rest   string
	}{
		"of the third segment": {func(i int) bool { return i%80 == 0 && (i <= 160 || i >= 400) }, 160 + 200, "\npart_000003.ts\n"},
		"of the first":         {func(i int) bool { return i == 0 || i%80 == 0 && i >= 240 }, 200, "\npart_000001_00.ts\n"},
	} {
		t.Run(name, func(t *testing.T) {
			r, from := quickCopyOf(t)
			from.all = picturesKeyed(1200, pcrHz, tc.keyed)
			from.pass(18)
			<-r.Opened()
			from.pass(tc.before)
			waitFor(t, "five seconds of the segment", func() bool {
				quickPlaylist(t, r, livetv.Await{})
				r.mu.Lock()
				defer r.mu.Unlock()
				growing := r.cur.cut.grown(r.cur.read)
				return growing.seconds() > 4.5
			})
			from.lose()
			waitFor(t, "segments of the next run", func() bool {
				from.pass(40)
				r.mu.Lock()
				defer r.mu.Unlock()
				return r.nextRun > 1 && r.cur != nil && r.cur.last >= 7
			})
			whole, err := r.Playlist(t.Context(), 1, time.Hour) // the first to ask for one
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(whole.Body, []byte("#EXT-X-TARGETDURATION:2\n")) {
				t.Errorf("a player of whole segments is told:\n%s", whole.Body)
			}
			if parts := quickPlaylist(t, r, livetv.Await{}).Body; !bytes.Contains(parts, []byte("PART-HOLD-BACK=6.0")) || !bytes.Contains(parts, []byte(tc.rest)) {
				t.Errorf("a player of parts is told:\n%s", parts)
			}
		})
	}
}

// What a segment begins with counts for how long it is where parts are taken.
func TestARestIsAsLongAsItsParts(t *testing.T) {
	for more, broken := range map[int]bool{298: false, 312: true} {
		// One keyframe a tenth of a second behind another, and then none.
		stream := picturesKeyed(160+more+1, 0, func(i int) bool { return i == 0 || i == 156 || i == 160 })
		c, root := cutStream(t, stream, nil)
		e := &epochState{runDir: &runDir{number: 1, root: root}, target: 4, cut: c, last: 2, read: 2, given: 3}
		r := &rendition{cur: e, req: livetv.PackageRequest{Plan: copyPlan()}, changed: make(chan struct{}), opened: make(chan struct{})}
		growing := c.grown(2)
		r.closeGrowingLocked(e)
		if e.broken != broken {
			t.Errorf("%.2f s, %.2f of them the segment before: the epoch goes on %t", growing.seconds(), growing.lead.seconds, !e.broken)
		}
	}
}

// Fifteen parts of 0.3 seconds add up to a hair less than 4.5, which a playlist would list
// under a target duration of 4.
func TestARestIsAsLongAsItIsListed(t *testing.T) {
	c, root := cutStream(t, nil, nil)
	if err := root.WriteFile(c.name(1), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, before := range []float64{0, 0.1} {
		c.growing = growing{n: 1, lead: lead{seconds: before}, parts: slices.Repeat([]part{{seconds: 0.3}}, 15)}
		c.growing.parts[0].seconds += before
		e := &epochState{runDir: &runDir{number: 1, root: root}, target: 4, cut: c, given: 1}
		r := &rendition{cur: e, req: livetv.PackageRequest{Plan: copyPlan()}, changed: make(chan struct{}), opened: make(chan struct{})}
		r.closeGrowingLocked(e)
		if len(e.segs) != 1 || e.segs[0].duration != 4.5 || !e.segs[0].tail {
			t.Errorf("behind %v s, for those with a target duration of 4: %+v", before, e.segs)
		}
	}
}

// The last segment a run finished takes the place of the oldest in a full window, as any
// does, when it is taken in only with the end of the run.
func TestTheLastOfARunTakesThePlaceOfTheOldest(t *testing.T) {
	c, root := cutStream(t, picturesKeyed(240+1, 0, func(i int) bool { return i%80 == 0 }), nil)
	dir := &runDir{number: 1, root: root}
	e := &epochState{runDir: dir, target: 2, cut: c, given: 3}
	r := &rendition{cur: e, req: livetv.PackageRequest{Plan: copyPlan(), Window: time.Minute}, changed: make(chan struct{}), opened: make(chan struct{})}
	for range 30 {
		e.put([]segment{{duration: 2, size: 1, run: dir}}, time.Now())
	}
	e.last, e.read = 2, 2
	r.closeGrowingLocked(e)
	if kept := durationOf(e.wholes()); e.last != 3 || len(e.going) != 1 || kept > time.Minute {
		t.Errorf("a window of %v, and %d on their way out", kept, len(e.going))
	}
}

// A keyframe that never comes ends the run, pauses in what comes instead or not. A
// segment would otherwise grow for good, and its parts with it.
func TestASegmentDoesNotGoOnForGood(t *testing.T) {
	oldFirst, oldIdle := firstSegmentTimeout, idleInput
	firstSegmentTimeout, idleInput = 3*time.Second, 50*time.Millisecond
	t.Cleanup(func() { firstSegmentTimeout, idleInput = oldFirst, oldIdle })
	r, from := quickCopyOf(t)
	from.all = picturesKeyed(1200, pcrHz, func(i int) bool { return i%80 == 0 && i <= 160 })
	from.pass(18)
	<-r.Opened()
	from.pass(160)
	longest := 0
	waitFor(t, "the end of the run", func() bool {
		if from.at < len(from.all) {
			from.pass(40) // a second, and then nothing for longer than input may pause
		}
		time.Sleep(3 * idleInput) //nolint:forbidigo // the source's pause
		pl, err := r.QuickPlaylist(t.Context(), 1, time.Hour, livetv.Await{})
		if err == nil {
			longest = max(longest, bytes.Count(pl.Body, []byte("part_000003_")))
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.nextRun > 1
	})
	if most := int((firstSegmentTimeout + 2*time.Second).Seconds() / partSeconds); longest > most {
		t.Errorf("a segment grew to %d parts, and %d are three seconds and what came meanwhile", longest, most)
	}
}

// A part that is hinted at is waited for, and is there at once when it came
// since. Those of older segments are for the player's playlist to allow.
func TestAHintedPartIsWaitedFor(t *testing.T) {
	r, pass := quickCopy(t)
	pass(18)
	<-r.Opened()
	pass(3 * 80)
	var next string
	waitFor(t, "the fourth segment", func() bool {
		body := string(quickPlaylist(t, r, livetv.Await{}).Body)
		_, next, _ = strings.Cut(body, `#EXT-X-PRELOAD-HINT:TYPE=PART,URI="`)
		next = strings.TrimSuffix(next, "\"\n")
		return strings.HasPrefix(next, "part_000004_")
	})
	came := make(chan bool, 1)
	go func() { came <- r.AwaitPart(context.WithoutCancel(t.Context()), 1, next) }()
	select {
	case got := <-came:
		t.Fatalf("answered %v before there is %s", got, next)
	case <-time.After(50 * time.Millisecond):
	}
	pass(40)
	select {
	case got := <-came:
		if !got {
			t.Errorf("%s was given up", next)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("not answered when the part was there")
	}
	for name, want := range map[string]bool{next: true, "part_000001_00.ts": false, "part_000004_99.ts": false} {
		if got := r.AwaitPart(t.Context(), 1, name); got != want {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
}

// hls.js goes back to parts only when what it has loaded goes on for longer after the
// first part that is listed than the segment being written has by now.
func TestPartsAreListedFurtherBackThanASegmentCanLast(t *testing.T) {
	r := &rendition{req: livetv.PackageRequest{Plan: copyPlan()}}
	for _, lengths := range [][]float64{{2}, {2, 2, 2, 2, 2, 2}, {1.2, 1.2, 1.2, 1.2, 1.2, 1.2, 1.2, 1.2}, {6, 6, 6}, {5.6, 1.2, 1.2, 2.4}, {2, 3.3, 3.3}} {
		var segs []segment
		for _, s := range lengths {
			segs = append(segs, segment{duration: s})
		}
		from := r.listedInParts(segs)
		if after := durationOf(segs[from:]).Seconds() - partTarget; from > 0 && (after < float64(r.quickTarget()) || len(segs)-from < quickParts) {
			t.Errorf("of segments of %v seconds the last %d have parts, %.1f s after the first", lengths, len(segs)-from, after)
		}
	}
}

// leftForGood has the players that take parts have left a while ago.
func leftForGood(r *rendition) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.quickAt = time.Now().Add(-time.Minute)
}

// lasting are the segments of the epoch served now, in seconds.
func lasting(r *rendition) (all []float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.cur.segs {
		all = append(all, s.duration)
	}
	return all
}

// readAll is what a name a playlist gave opens.
func readAll(t *testing.T, r *rendition, name string) []byte {
	t.Helper()
	seg, err := r.OpenSegment(t.Context(), 1, name)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	defer func() { _ = seg.Close() }()
	b, err := io.ReadAll(seg)
	if err != nil || int64(len(b)) != seg.Size {
		t.Fatalf("%s: %d bytes of %d, %v", name, len(b), seg.Size, err)
	}
	return b
}

// A segment that ends at the keyframe right behind the one it was cut at is too short
// for a part. Those who go by whole segments are given the same ones whoever else
// watches, or a channel that can be copied for them would be converted for the players of
// parts, whose longer segment could be one too long. Those are given it with the next.
func TestAKeyframeRightBehindAnotherIsNobodyElsesConcern(t *testing.T) {
	for name, c := range map[string]struct {
		rate      int64
		keyframes []int
		want      []float64
	}{
		"every four seconds":    {rate: 40, keyframes: []int{0, 158, 163, 323, 483}, want: []float64{3.95, 0.125, 4, 4}},
		"then as far as may be": {rate: 25, keyframes: []int{0, 10, 99, 102, 262, 312, 362}, want: []float64{3.96, 0.12, 6.4, 2, 2}},
	} {
		for _, byParts := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, by parts too %t", name, byParts), func(t *testing.T) {
				r, from := quickCopyOf(t)
				last := c.keyframes[len(c.keyframes)-1]
				from.all = picturesApart(pcrHz/c.rate, last+20, pcrHz, func(i int) bool { return slices.Contains(c.keyframes, i) })
				from.pass(18)
				<-r.Opened()
				if byParts {
					quickPlaylist(t, r, livetv.Await{})
				}
				from.pass(c.keyframes[len(c.want)-2])
				select {
				case <-r.Ready():
				case <-time.After(20 * time.Second):
					t.Fatal("a player of whole segments still waits after two of them")
				}
				from.pass(last)
				waitFor(t, "all segments", func() bool { return len(lasting(r)) >= len(c.want) })
				if got := lasting(r); r.Epoch() != 1 || !slices.EqualFunc(got, c.want, func(a, b float64) bool { return math.Abs(a-b) < 0.001 }) {
					t.Errorf("epoch %d has segments of %v s, want %v", r.Epoch(), got, c.want)
				}
			})
		}
	}
}

// Players of parts have no sign of such a segment but its pictures, at the start of the
// next: hls.js goes by parts no more after a segment as short.
func TestWhatIsTooShortForAPartIsGivenWithTheNext(t *testing.T) {
	r, from := quickCopyOf(t)
	from.all = picturesKeyed(6000, pcrHz, func(i int) bool { return i == 0 || i == 158 || i >= 163 && (i-163)%160 == 0 })
	from.pass(18)
	<-r.Opened()
	from.pass(150)
	waitFor(t, "both segments", func() bool { return len(lasting(r)) == 2 })
	entries := readQuick(t, quickPlaylist(t, r, livetv.Await{}).Body)
	opened := entries[len(entries)-1].msn // the last piece of the first
	from.pass(30)
	// Its number is that of the segment it is given with.
	parts := readQuick(t, quickPlaylist(t, r, livetv.Await{Set: true, Segment: opened + 1, Part: 1}).Body)[len(entries):]
	for i, e := range parts {
		if want := (quickEntry{msn: opened + 1, part: i, name: partName(3, i), keyed: i == 0}); e != want {
			t.Errorf("%+v follows the first segment, want %+v", e, want)
		}
	}
	if len(parts) < 2 {
		t.Errorf("%d parts after the first segment", len(parts))
	}
	from.pass(160)
	waitFor(t, "the segment after it", func() bool { return len(lasting(r)) == 3 })
	body := quickPlaylist(t, r, livetv.Await{}).Body
	if !bytes.Contains(body, []byte("#EXTINF:4.125000,\npart_000003.ts\n")) || bytes.Contains(body, []byte("_000002")) {
		t.Errorf("the playlist of players of parts:\n%s", body)
	}
	var given []byte
	for _, e := range readQuick(t, body) {
		if strings.HasPrefix(e.name, "part_000003_") {
			given = append(given, readAll(t, r, e.name)...)
		}
		if e.name == "part_000003.ts" && e.msn != opened+1 {
			t.Errorf("it is segment %d, want %d", e.msn, opened+1)
		}
	}
	whole := readAll(t, r, "part_000003.ts")
	if short, next := readAll(t, r, "seg_000002.ts"), readAll(t, r, "seg_000003.ts"); !bytes.Equal(whole, slices.Concat(short, next)) || !bytes.Equal(given, whole) {
		t.Errorf("%d bytes in parts and %d in one, of segments of %d and %d", len(given), len(whole), len(short), len(next))
	}
	pl, err := r.Playlist(t.Context(), 1, time.Hour)
	if err != nil || !bytes.Contains(pl.Body, []byte("#EXTINF:4.000,\nseg_000003.ts\n")) {
		t.Errorf("the playlist of everybody else, %v:\n%s", err, pl.Body)
	}
	for range 8 {
		from.pass(160)
	}
	waitFor(t, "eight more", func() bool { return len(lasting(r)) == 11 })
	requireSameNumbers(t, r)
	before := numbersOf(t, r, time.Hour)
	from.lose()
	for range 6 {
		from.pass(160)
	}
	waitFor(t, "those of the next run", func() bool { return len(lasting(r)) >= 15 })
	requireSameNumbers(t, r)
	for name, n := range before {
		if now := numbersOf(t, r, time.Hour)[name]; now != n {
			t.Errorf("%s was number %d, and is %d after a loss", name, n, now)
		}
	}
}

func numbersOf(t *testing.T, r *rendition, window time.Duration) map[string]int64 {
	t.Helper()
	pl, err := r.QuickPlaylist(t.Context(), 1, window, livetv.Await{})
	if err != nil {
		t.Fatal(err)
	}
	numbers := map[string]int64{}
	for _, e := range readQuick(t, pl.Body) {
		if e.part < 0 {
			numbers[e.name] = e.msn
		}
	}
	return numbers
}

func requireSameNumbers(t *testing.T, r *rendition) {
	t.Helper()
	all, some := numbersOf(t, r, time.Hour), numbersOf(t, r, time.Nanosecond)
	if len(some) >= len(all) {
		t.Errorf("nothing left the window: %d of %d", len(some), len(all))
	}
	for name, n := range some {
		if all[name] != n {
			t.Errorf("%s is number %d, and %d in a shorter window", name, all[name], n)
		}
	}
}

// The segment that begins with one can be the last of its run.
func TestARunThatEndsAfterWhatWasTooShortLeavesBoth(t *testing.T) {
	r, from := quickCopyOf(t)
	from.all = picturesKeyed(1200, pcrHz, func(i int) bool { return i == 0 || i == 158 || i >= 163 && (i-163)%160 == 0 })
	from.pass(18)
	<-r.Opened()
	from.pass(180)
	var given []byte
	waitFor(t, "its parts", func() bool {
		if !bytes.Contains(quickPlaylist(t, r, livetv.Await{}).Body, []byte(partName(3, 1))) {
			return false
		}
		given = slices.Concat(readAll(t, r, partName(3, 0)), readAll(t, r, partName(3, 1)))
		return true
	})
	from.lose()
	from.pass(3 * 160)
	waitFor(t, "a segment of the next run", func() bool { return len(lasting(r)) >= 4 })
	short, whole := readAll(t, r, "seg_000002.ts"), readAll(t, r, "part_000003.ts")
	r.mu.Lock()
	rest, _ := r.cur.find("seg_000003.ts")
	r.mu.Unlock()
	if !bytes.HasPrefix(whole, short) || int64(len(whole)-len(short)) != rest.size || !bytes.HasPrefix(whole, given) || len(given) == 0 {
		t.Errorf("%d bytes of which %d were given are not the %d and %d of two segments", len(whole), len(given), len(short), rest.size)
	}
	if body := quickPlaylist(t, r, livetv.Await{}).Body; !bytes.Contains(body, []byte("\npart_000003.ts\n#EXT-X-DISCONTINUITY\n")) {
		t.Errorf("the playlist of players of parts:\n%s", body)
	}
}

// A player asks for the part after the last it has, and its segment can have ended with
// that. It then waits for the first of the next, and not for nothing.
func TestAPlaylistIsHeldForWhatFollowsTheLastPartOfASegment(t *testing.T) {
	r, pass := quickCopy(t)
	for _, step := range []struct {
		pictures int
		whole    string
	}{{18, partName(1, 0)}, {135, "seg_000002.ts"}} {
		pass(step.pictures)
		<-r.Opened()
		var entries []quickEntry
		waitFor(t, step.whole, func() bool {
			entries = readQuick(t, quickPlaylist(t, r, livetv.Await{}).Body)
			return entries[len(entries)-1].name == step.whole
		})
		last := entries[len(entries)-2]
		at := livetv.Await{Set: true, Segment: last.msn, Part: int64(last.part) + 1}
		soon, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		pl, err := r.QuickPlaylist(soon, 1, time.Hour, at)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%+v after %s is answered with nothing new, %v:\n%s", at, step.whole, err, pl.Body)
		}
		pass(12)
		entries = readQuick(t, quickPlaylist(t, r, at).Body)
		if now := entries[len(entries)-1]; now.msn <= last.msn {
			t.Errorf("%+v is answered with %+v", at, now)
		}
	}
}

// A channel that some already watch by its first part has no segment yet. Players of whole
// ones are answered as before it had anything: a playlist of none would name a target
// duration nothing is known of.
func TestAChannelOfPartsAloneHasNoWholePlaylist(t *testing.T) {
	r, from := quickCopyOf(t)
	from.pass(18)
	<-r.Opened()
	if pl, err := r.Playlist(t.Context(), r.Epoch(), time.Hour); !errors.Is(err, livetv.ErrNotFound) {
		t.Fatalf("a playlist before there is a segment: %v\n%s", err, pl.Body)
	}
	from.pass(100)
	waitFor(t, "the first segment", func() bool { return r.Master() != nil })
	if pl, err := r.Playlist(t.Context(), r.Epoch(), time.Hour); err != nil || !bytes.Contains(pl.Body, []byte("seg_000001.ts")) {
		t.Errorf("a playlist once there is one: %v\n%s", err, pl.Body)
	}
}

// Pictures can be further apart than a part should be long: a station's logo beside its
// radio programme is one a second. The playlist says so.
func TestAPlaylistNamesItsLongestPart(t *testing.T) {
	r, from := quickCopyOf(t)
	from.all = picturesApart(pcrHz, 60, pcrHz, func(i int) bool { return i%2 == 0 })
	from.pass(4)
	<-r.Opened()
	if body := quickPlaylist(t, r, livetv.Await{}).Body; !bytes.Contains(body, []byte("#EXT-X-PART-INF:PART-TARGET=1.0\n")) || !bytes.Contains(body, []byte("DURATION=1.000000")) {
		t.Errorf("parts of a second in:\n%s", body)
	}
}

// A source's clock can put a picture a tick late, and the part it ends is that much
// longer. No part may be longer than the playlist says parts are.
func TestNoPartIsLongerThanTheLongest(t *testing.T) {
	for ticks, want := range map[float64]float64{36000: 0.5, 45000: 0.5, 45001: 0.6, 54000: 0.6, 54001: 0.7} {
		if got := longestPart([]segment{{parts: []part{{seconds: ticks / pcrHz}}}}, growing{}); got != want {
			t.Errorf("%.6f s: the longest is %.1f s, want %.1f", ticks/pcrHz, got, want)
		}
	}
}

// The target duration of whole segments may not change once a player was told it.
// Those that take parts are told the longest there could be, and for them a
// longer segment is no reason to begin another epoch, which stops their picture.
func TestALongerSegmentKeepsTheEpochOfThoseWhoTakeParts(t *testing.T) {
	for name, others := range map[string]bool{"nobody else": false, "beside another player": true} {
		t.Run(name, func(t *testing.T) {
			r, from := quickCopyOf(t)
			from.all = picturesKeyed(1700, pcrHz, func(i int) bool { return i%80 == 0 && (i <= 240 || i >= 440) })
			from.pass(18)
			<-r.Opened()
			from.pass(240)
			waitFor(t, "three segments", func() bool {
				return bytes.Contains(quickPlaylist(t, r, livetv.Await{}).Body, []byte("seg_000003.ts"))
			})
			if others {
				if _, err := r.Playlist(t.Context(), 1, time.Hour); err != nil {
					t.Fatal(err)
				}
			}
			from.pass(1000) // five seconds without a keyframe, and more after them
			waitFor(t, "what comes after the long one", func() bool {
				r.mu.Lock()
				defer r.mu.Unlock()
				return r.cur.last >= 6 || r.cur.n > 1 && r.cur.last >= 2
			})
			r.mu.Lock()
			epoch, target := r.cur.n, r.cur.target
			r.mu.Unlock()
			if want := int64(1); others {
				if epoch != want+1 {
					t.Errorf("the target duration that was told is another in epoch %d", epoch)
				}
			} else if epoch != want || target < 5 {
				t.Errorf("epoch %d with a target duration of %d s", epoch, target)
			}
		})
	}
}

// A run can end before those who were let in for its first part have come for it.
// The next one opens the channel for them, as if it were the first.
func TestARunThatEndsBeforeAnybodyCameLeavesNothing(t *testing.T) {
	r, from := quickCopyOf(t)
	from.pass(18)
	<-r.Opened()
	from.lose()
	from.pass(20) // no keyframe yet
	waitFor(t, "the end of the first run", func() bool { return r.QuickMaster() == nil })
	from.pass(80)
	waitFor(t, "the next run's first part", func() bool { return r.QuickMaster() != nil })
	body := quickPlaylist(t, r, livetv.Await{}).Body
	if got := readQuick(t, body); len(got) == 0 || got[0].name != "part_000001_00.ts" || bytes.Contains(body, []byte("DISCONTINUITY")) {
		t.Errorf("the channel begins with:\n%s", body)
	}
}

// The parts of a segment only count for those who were given them. Without any, a
// run that ends leaves other players what it always did: whole segments, a target
// duration as long as those are, and their place when one is too long.
func TestARunThatEndsLeavesOthersWhatItAlwaysDid(t *testing.T) {
	for name, tc := range map[string]struct {
		keyed  func(i int) bool
		lost   int // pictures before a loss
		target int
	}{
		"in its first segment":          {func(i int) bool { return i%80 == 0 }, 60, 2},
		"at a segment that is too long": {func(i int) bool { return i%240 == 0 && i <= 720 || i >= 1040 && (i-1040)%240 == 0 }, 460, 6},
	} {
		t.Run(name, func(t *testing.T) {
			r, from := quickCopyOf(t)
			from.all = picturesKeyed(12000, pcrHz, tc.keyed)
			from.pass(tc.lost)
			waitFor(t, "the first part", func() bool {
				select {
				case <-r.Opened():
					return true
				default:
					return false
				}
			})
			waitFor(t, "what came", func() bool {
				r.mu.Lock()
				defer r.mu.Unlock()
				return r.cur != nil && r.cur.last >= int64(tc.lost/240)
			})
			from.lose()
			// More comes while runs end one after the other: each begins with what is newest.
			waitFor(t, "segments after the one that is too long", func() bool {
				from.pass(20)
				r.mu.Lock()
				defer r.mu.Unlock()
				return r.cur != nil && r.pending == nil && r.cur.last >= 5
			})
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.cur.n != 1 || r.cur.target != tc.target {
				t.Errorf("epoch %d with a target duration of %d s, want 1 and %d", r.cur.n, r.cur.target, tc.target)
			}
			for _, s := range r.cur.segs {
				if s.duration < 1.9 {
					t.Errorf("segment %d lasts %.3f s", s.seq, s.duration)
				}
			}
		})
	}
}

// Those who were given parts of the first segment keep them when its run ends, and
// the target duration is still the next run's to learn: by its first whole segment, and by
// the gaps between keyframes. What was left says nothing of a wider one.
func TestARunThatEndsInItsFirstSegmentDoesNotSetTheTarget(t *testing.T) {
	for name, tc := range map[string]struct {
		more   int       // pictures after the first part
		gaps   []float64 // between the keyframes so far
		target int
	}{
		"early in it":                       {more: 30, target: 2},
		"late in it, with uneven keyframes": {more: 58, gaps: []float64{0.8, 2.1}, target: 5},
	} {
		t.Run(name, func(t *testing.T) {
			r, from := quickCopyOf(t)
			from.pass(18)
			<-r.Opened()
			r.mu.Lock()
			r.keys.add(tc.gaps)
			r.mu.Unlock()
			from.pass(tc.more)
			given := quickPlaylist(t, r, livetv.Await{Set: true, Segment: 3, Part: 0})
			from.lose()
			from.pass(5 * 80)
			waitFor(t, "segments of the next run", func() bool {
				r.mu.Lock()
				defer r.mu.Unlock()
				return r.cur != nil && len(r.cur.segs) >= 3
			})
			r.mu.Lock()
			target := r.cur.target
			r.mu.Unlock()
			if gap := r.Stats(); gap.GapSure {
				t.Errorf("a gap of %v is taken for measured", gap.Gap)
			}
			if now := quickPlaylist(t, r, livetv.Await{}); target != tc.target || r.Epoch() != 1 || !bytes.Contains(now.Body, []byte(readQuick(t, given.Body)[0].name)) {
				t.Errorf("epoch %d has a target duration of %d s, want %d, and:\n%s", r.Epoch(), target, tc.target, now.Body)
			}
		})
	}
}

// Delivery reads the playlist for every part it serves, so it is rendered once for each
// change to what it lists. Nobody is given one from before a change.
func TestAPlaylistWithPartsIsRenderedOnceForEachChange(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	c := newCutter(root, func(n int64) string { return segmentFile(copyPlan(), n) }, copyCut, nil)
	e := &epochState{runDir: &runDir{number: 1, root: root}, target: 2, cut: c}
	r := &rendition{cur: e, req: livetv.PackageRequest{Window: 20 * time.Second}, changed: make(chan struct{})}
	stream := stampedPictures(40*41, 80, 0)
	rendered := map[string]bool{}
	look := func() {
		t.Helper()
		for _, window := range []time.Duration{time.Hour, time.Nanosecond} {
			first, again := r.quickPlaylistLocked(e, window).Body, r.quickPlaylistLocked(e, window).Body
			if &first[0] != &again[0] {
				t.Fatal("an unchanged playlist was rendered again")
			}
			kept := e.quick
			e.quick = nil
			if now := r.quickPlaylistLocked(e, window).Body; !bytes.Equal(first, now) {
				t.Fatalf("given\n%s\nwhen there was\n%s", first, now)
			}
			e.quick = kept
			rendered[string(first)] = true
		}
	}
	for at := 0; at < len(stream); at += 5 * 188 { // some of a part at a time
		if err := c.write(stream[at:min(at+5*188, len(stream))]); err != nil {
			t.Fatal(err)
		}
		look() // a segment can be whole, and not taken in yet
		if fresh := c.after(e.read); len(fresh) > 0 {
			for i := range fresh {
				fresh[i].file, fresh[i].run = fresh[i].name, e.runDir
			}
			if e.last == 1 {
				e.target++ // before the segment that needs it is taken in (roomier)
				look()
			}
			e.read = fresh[len(fresh)-1].seq
			e.take(fresh, time.Now())
			look()
			r.pruneLocked(e)
			look()
		}
	}
	r.shed(1)
	look()
	_ = c.file.Close()
	if len(rendered) < 100 {
		t.Errorf("%d playlists of twenty segments in parts", len(rendered))
	}
}

// A run that ends after its source was silent leaves what it had of a segment. That
// this comes so late says nothing of how the source sends.
func TestASilenceBeforeARunEndsIsNotHowASourceSends(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root, err := os.OpenRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = root.Close() }()
		c := newCutter(root, func(n int64) string { return segmentFile(copyPlan(), n) }, copyCut, nil)
		e := &epochState{runDir: &runDir{number: 1, root: root}, target: 2, cut: c}
		r := &rendition{cur: e, changed: make(chan struct{}), opened: make(chan struct{})}
		stream := stampedPictures(40*41+20, 80, 0)
		for at := 0; at < len(stream); at += 20 * 188 { // a quarter of a second at a time
			if err := c.write(stream[at:min(at+20*188, len(stream))]); err != nil {
				t.Fatal(err)
			}
			if fresh := c.after(e.read); len(fresh) > 0 {
				for i := range fresh {
					fresh[i].file, fresh[i].run = fresh[i].name, e.runDir
				}
				e.read = fresh[len(fresh)-1].seq
				e.take(fresh, time.Now())
				r.tookSegmentsLocked(e, fresh)
			}
			time.Sleep(250 * time.Millisecond) //nolint:forbidigo // the bubble's clock, which the pictures come by
		}
		_ = c.file.Close()
		last, hold, gap := e.last, e.hold, r.Stats().Gap
		_ = r.quickPlaylistLocked(e, time.Hour) // a player is given its parts
		time.Sleep(15 * time.Second)            //nolint:forbidigo // the bubble's clock
		r.closeGrowingLocked(e)
		if e.last != last+1 || e.hold != hold || r.Stats().Gap != gap {
			t.Errorf("segment %d after %d, to start %d s back and not %d, a gap of %v and not %v", e.last, last, e.hold, hold, r.Stats().Gap, gap)
		}
	})
}

// Nothing but what a playlist names is opened by a name, however it looks.
func TestQuickNamesOpenNothingElse(t *testing.T) {
	r, pass := quickCopy(t)
	pass(18)
	<-r.Opened()
	for _, name := range []string{"part_000001_01.ts", "part_000002_00.ts", "part_000001.ts", "part_000001_00.m4s", "part_000001_00.ts/..", "part_999999_00.ts", fmt.Sprintf("part_%020d_00.ts", 1)} {
		if _, err := r.OpenSegment(t.Context(), 1, name); !errors.Is(err, livetv.ErrNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A playlist lets a segment go only when three target durations are left, by the one it
// names. That is the most there could be where players take parts, and not the epoch's.
func TestAWindowGoesByTheTargetThatIsNamed(t *testing.T) {
	r, _ := quickCopy(t)
	for _, length := range []float64{2, 2.49, 3, 3.49, 4, 4.49, 5, 5.49, 6} {
		ep := &epochState{target: int(math.Round(length))}
		for seq := int64(1); seq <= 30; seq++ {
			ep.segs = append(ep.segs, segment{seq: seq, duration: length})
		}
		segs, _ := ep.viewOf(0, r.quickEdge(ep), true)
		if left := durationOf(segs[1:]); left < 3*time.Duration(r.quickTarget())*time.Second {
			t.Errorf("segments of %v s: %v are left once the oldest is gone, with a target duration of %d s", length, left, r.quickTarget())
		}
		if whole, _ := ep.view(0); durationOf(whole) > edgeOf(ep.target)+500*time.Millisecond {
			t.Errorf("segments of %v s: another player is given %v", length, durationOf(whole))
		}
	}
}

// Runs that ended within their first segment leave nothing for a player of whole segments.
// It gets no master playlist either: that would name one there isn't.
func TestThereIsNoMasterBeforeItsPlaylist(t *testing.T) {
	r, from := quickCopyOf(t)
	from.all = picturesKeyed(1200, pcrHz, func(i int) bool { return i%160 == 0 })
	from.pass(18)
	<-r.Opened()
	from.pass(38)
	waitFor(t, "parts", func() bool {
		return bytes.Contains(quickPlaylist(t, r, livetv.Await{}).Body, []byte("part_000001_02.ts"))
	})
	from.lose()
	from.pass(160)
	waitFor(t, "parts of the next run", func() bool {
		return bytes.Contains(quickPlaylist(t, r, livetv.Await{}).Body, []byte("part_000002_02.ts"))
	})
	if _, err := r.Playlist(t.Context(), 1, time.Hour); err == nil {
		t.Fatal("there is a playlist of whole segments")
	}
	if master := r.Master(); master != nil {
		t.Errorf("a master playlist:\n%s", master)
	}
	if r.QuickMaster() == nil {
		t.Error("none for a player that takes parts")
	}
	from.pass(400)
	waitFor(t, "a whole segment", func() bool {
		_, err := r.Playlist(t.Context(), 1, time.Hour)
		return err == nil
	})
	if r.Master() == nil {
		t.Error("no master playlist when there is a segment")
	}
}

// A segment stays for as long as the playlists that listed it are good for, which name a
// longer target duration to players that take parts.
func TestASegmentThatLeftStaysForThoseWhoTakeParts(t *testing.T) {
	r, from := quickCopyOf(t)
	from.pass(20)
	<-r.Opened()
	from.pass(400)
	waitFor(t, "segments", func() bool { return len(segmentsOfRun(r, 1)) >= 4 })
	quickPlaylist(t, r, livetv.Await{})
	leaves := func() time.Duration {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.leaveLocked(r.cur, 1)
		return time.Until(r.cur.going[len(r.cur.going)-1].at).Round(time.Second)
	}
	if got, want := leaves(), time.Duration(leavingGrace*r.quickTarget())*time.Second; got != want {
		t.Errorf("it stays for %s, want %s", got, want)
	}
	leftForGood(r)
	if got, want := leaves(), time.Duration(leavingGrace*2)*time.Second; got != want {
		t.Errorf("with nobody who takes parts it stays for %s, want %s", got, want)
	}
}

// AVPlayer ends a channel whose playlist changes its hold-back. What a channel is measured
// to need changes, and the playlist of an H.265 copy says it as the start alone.
func TestTheHoldBackOfAnHEVCPlaylistDoesNotChange(t *testing.T) {
	r, _ := quickCopyOf(t)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.req.Plan = livetv.RenditionPlan{VideoCodec: livetv.VideoHEVC, VideoCopy: true}
	ep := &epochState{n: 1, target: 2, last: 1, version: 1, segs: []segment{{seq: 1, name: "seg_000001.m4s", duration: 2, run: &runDir{number: 1}}}}
	for _, now := range []struct{ target, hold int }{{2, 0}, {3, 9}, {3, 14}, {5, 0}} {
		ep.target, ep.hold, ep.version = now.target, now.hold, ep.version+1
		out := r.quickPlaylistLocked(ep, time.Hour)
		body := out.Body
		if want := time.Duration(3*now.target) * time.Second; out.HoldBack != want {
			t.Errorf("with %+v one that comes now is to stay %s behind, want %s", now, out.HoldBack, want)
		}
		if !bytes.Contains(body, []byte("CAN-BLOCK-RELOAD=YES,HOLD-BACK=6.0\n")) {
			t.Errorf("with %+v the playlist says:\n%s", now, body)
		}
		// One that was told to stay further behind by its address stays there.
		if told := livetv.WithHoldBack(body, map[string][]string{livetv.HoldBackParam: {"14"}}); !bytes.Contains(told, []byte("CAN-BLOCK-RELOAD=YES,HOLD-BACK=14.0\n")) {
			t.Errorf("with %+v the playlist at an address that says 14 says:\n%s", now, told)
		}
	}
	parts := []byte("#EXTM3U\n#EXT-X-SERVER-CONTROL:CAN-BLOCK-RELOAD=YES,PART-HOLD-BACK=6.0\n#EXT-X-START:TIME-OFFSET=-6\n")
	if got := livetv.WithHoldBack(parts, map[string][]string{livetv.HoldBackParam: {"14"}}); !bytes.Equal(got, parts) {
		t.Errorf("one with parts says now:\n%s", got)
	}
}

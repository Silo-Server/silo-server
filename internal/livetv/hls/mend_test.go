package hls

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

const mendRate, mendGroup, mendSeconds = 25, 50, 8

// mended is what goes on of a stream that comes in blocks.
func mended(m *mender, stream []byte) (out []byte) {
	for block := range slices.Chunk(stream, 50*188) {
		out = append(out, m.pass(block)...)
	}
	return m.flush(out)
}

// stillMender is one for which no time goes by.
func stillMender() *mender {
	m, at := newMender(), time.Now()
	m.now = func() time.Time { return at }
	return m
}

// begins are the packets each picture of a stream begins with.
func begins(stream []byte) (at []int) {
	for i := range len(stream) / 188 {
		if pkt := stream[i*188:]; isOf(pkt, 0x100) && pkt[1]&0x40 != 0 {
			at = append(at, i)
		}
	}
	return at
}

// shown are the pictures of a stream, one line each that says what is in it. It fails on
// anything a decoder complains of, and on what the packager's FFmpeg takes for damaged.
func shown(t *testing.T, ffmpeg string, stream []byte) []string {
	t.Helper()
	in := filepath.Join(t.TempDir(), "in.ts")
	if err := os.WriteFile(in, stream, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), ffmpeg, "-v", "warning", "-threads", "1", "-fflags", "+genpts+discardcorrupt", "-err_detect", "explode", "-f", "mpegts", "-i", in,
		"-map", "0:v:0", "-fps_mode", "passthrough", "-f", "framemd5", "-")
	var said bytes.Buffer
	cmd.Stderr = &said
	out, err := cmd.Output()
	if err != nil || said.Len() > 0 {
		t.Fatalf("%v\n%s", err, said.Bytes())
	}
	var pictures []string
	for line := range strings.Lines(string(out)) {
		if !strings.HasPrefix(line, "#") {
			pictures = append(pictures, line[strings.LastIndexByte(line, ',')+1:])
		}
	}
	return pictures
}

// requireNoHole fails when a browser would find a hole between two pictures of a stream,
// and drop all from there to the next keyframe.
func requireNoHole(t *testing.T, stream []byte) {
	t.Helper()
	at := append(begins(stream), len(stream)/188)
	last := int64(-1)
	for i := range len(at) - 1 {
		head, es := elementary(nil, stream[at[i]*188:at[i+1]*188], 0x100)
		decoded := mpegts.PESDecodeTime(head)
		if took := clockDelta(last, decoded); last >= 0 && (took <= 0 || took >= 2*pcrHz/mendRate) && !bytes.Contains(es, []byte{0, 0, 1, 0x65}) {
			t.Errorf("picture %d is decoded %.3f s after the one before", i, float64(took)/pcrHz)
		}
		if shownAt := mpegts.PESTime(head); clockDelta(decoded, shownAt) < 0 {
			t.Errorf("picture %d is shown before it is decoded", i)
		}
		last = decoded
	}
}

// Whatever a stream was made with, one that lacks packets of a picture has a decoder
// nothing to stop at: the last whole picture stands still until the next keyframe, and
// each other one is there. Nothing is changed of a stream that lacks none.
func TestRealFFmpegALostPictureIsMended(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	for name, args := range map[string][]string{
		"baseline":           {"-profile:v", "baseline"},
		"variable length":    {"-profile:v", "main", "-coder", "0", "-bf", "2"},
		"in order":           {"-bf", "0"},
		"weighted":           {"-x264-params", "weightp=2:ref=4:bframes=3"},
		"slices":             {"-x264-params", "slices=4:bframes=3"},
		"a pyramid":          {"-x264-params", "b-pyramid=strict:bframes=5:ref=5"},
		"no deblocking":      {"-x264-params", "no-deblock=1:bframes=2"},
		"monochrome":         {"-profile:v", "high", "-pix_fmt", "gray"},
		"a coarse quantizer": {"-qp", "48"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stream := syntheticStream(t, ffmpeg, slices.Concat([]string{"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25", "-t", "8", "-vf", "noise=alls=8:allf=t",
				"-threads", "1", "-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p", "-g", "50", "-keyint_min", "50", "-sc_threshold", "0"}, args)...)
			begin := begins(stream)
			const all = mendRate * mendSeconds
			if len(begin) != all {
				t.Fatalf("%d pictures", len(begin))
			}
			m := stillMender()
			if !bytes.Equal(mended(m, stream), stream) || m.repairs != 0 {
				t.Fatal("a stream that lacks nothing was changed")
			}
			whole := shown(t, ffmpeg, stream)
			third := 2 * mendGroup // the keyframe that begins the third group
			for what, tc := range map[string]struct {
				from, to    int // packets
				lost, still int // pictures at most, that are not there and that repeat another
			}{
				"the end of a picture":      {begin[third+10] + 1, begin[third+11], 1, mendGroup - 10},
				"the start of a picture":    {begin[third+10], begin[third+10] + 1, 2, mendGroup - 10},
				"five pictures":             {begin[third+10], begin[third+15], 6, mendGroup - 10},
				"twenty pictures":           {begin[third+10], begin[third+30], 21, mendGroup - 10},
				"some of a keyframe":        {begin[third] + 2, begin[third] + 4, 0, mendGroup + 1},
				"the start of a keyframe":   {begin[third], begin[third] + 2, 2, mendGroup + 1},
				"a keyframe and what is by": {begin[third-2], begin[third+2], 5, mendGroup + 3},
			} {
				t.Run(what, func(t *testing.T) {
					lossy := slices.Concat(stream[:tc.from*188], stream[tc.to*188:])
					m := stillMender()
					whatIsLeft := mended(m, lossy)
					requireNoHole(t, whatIsLeft)
					got := shown(t, ffmpeg, whatIsLeft)
					again := len(got) - len(slices.Compact(slices.Clone(got)))
					if lost := all - len(got); lost < 0 || lost > tc.lost || again > tc.still {
						t.Errorf("%d pictures are missing and %d repeat another, want %d and %d at most", lost, again, tc.lost, tc.still)
					}
					// The last group is untouched, and the one after the loss as well.
					if n := all - third - mendGroup; !slices.Equal(got[len(got)-n:], whole[all-n:]) {
						t.Error("it does not go on at the next keyframe")
					}
				})
			}
		})
	}
}

// lossesSeen is how often the watcher finds pictures missing in what a mender passes on.
func lossesSeen(m *mender, stream []byte) int { return losses(mended(m, stream)) }

func losses(block []byte) (losses int) {
	w := newTSWatcher()
	w.checkCopy, w.checkPictures = true, true
	for len(block) > 0 {
		ev, off := w.inspect(block)
		if ev == tsNothing {
			break
		}
		if ev == tsPicturesLost {
			losses++
		}
		w.pass()
		block = block[min(off+188, len(block)):]
	}
	return losses
}

// What can't be mended is left for the watcher to find, which begins a new run: a stream
// joined between two keyframes, of whose pictures nothing is known yet. And a source that
// counts its packets as it likes is left alone.
func TestRealFFmpegWhatCannotBeMendedIsNotHidden(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	stream := syntheticStream(t, ffmpeg, "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25", "-t", "8", "-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p",
		"-g", "50", "-keyint_min", "50", "-sc_threshold", "0")
	begin := begins(stream)
	tables := stream[:begin[0]*188]
	lossy := slices.Concat(tables, stream[begin[5]*188:begin[20]*188], stream[(begin[20]+1)*188:])
	if m := stillMender(); lossesSeen(m, lossy) != 1 || m.repairs != 0 {
		t.Errorf("a loss before the first keyframe: %d repairs", m.repairs)
	}
	twice := slices.Concat(stream[:(begin[60]+1)*188], stream[begin[60]*188:])
	if m := stillMender(); !bytes.Equal(mended(m, twice), twice) || m.repairs != 0 {
		t.Error("a packet that is sent twice is taken for a loss")
	}
	if m := stillMender(); lossesSeen(m, slices.Concat(stream[:begin[60]*188], stream[(begin[60]+1)*188:])) != 0 {
		t.Error("the watcher finds a loss that was mended")
	}

	wrong := slices.Clone(stream)
	for i := range len(wrong) / 188 {
		if pkt := wrong[i*188:]; isOf(pkt, 0x100) {
			pkt[3] = pkt[3]&0xF0 | byte(i*7)&0xF
		}
	}
	m := stillMender()
	got := mended(m, wrong)
	if n := len(begins(got)) - len(begins(wrong)); !m.given || n < -maxDamaged {
		t.Errorf("of a source that counts wrongly %d pictures are left out", -n)
	}
}

// Captions are in a picture's notes. They go on while it stands still.
func TestCaptionsGoOnOverALostPicture(t *testing.T) {
	note := []byte{0, 0, 1, suppliedNote, 4, 9, 'c', 'c', 0x80}
	es := slices.Concat([]byte{0, 0, 0, 1, 9, 0xF0, 0}, note, []byte{0, 0, 1, 0x41, 1, 2, 3})
	if got := notesOf(es); !bytes.Equal(got, note) {
		t.Errorf("% x", got)
	}
	if got := withoutNotes(es); bytes.Contains(got, []byte{'c', 'c'}) || !bytes.Contains(got, []byte{0, 0, 1, 0x41, 1, 2, 3}) {
		t.Errorf("a keyframe that stands in says again what was said: % x", got)
	}
}

// The sound of a channel doesn't wait for a picture that is long in coming. And a loss is
// mended or found, and never hidden, however slowly the pictures come.
func TestRealFFmpegASlowPictureHoldsNothingUp(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	stream := syntheticStream(t, ffmpeg, "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25", "-t", "8", "-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p",
		"-g", "50", "-keyint_min", "50", "-sc_threshold", "0")
	begin := begins(stream)
	m, at := newMender(), time.Now()
	m.now = func() time.Time { return at }
	sound := bytes.Repeat(slices.Concat([]byte{tsSync, 1, 1, 0x10}, bytes.Repeat([]byte{7}, 184)), 3)
	var in, out []byte
	give := func(b []byte) { in, out = append(in, b...), append(out, m.pass(b)...) }
	give(stream[:(begin[60]+1)*188])
	give(sound)
	if bytes.Equal(in, out) {
		t.Error("the picture is not held at all")
	}
	at = at.Add(2 * maxHeldFor)
	if give(sound); !bytes.Equal(in, out) {
		t.Errorf("%d packets wait for the next picture", (len(in)-len(out))/188)
	}

	// Each picture comes in a block of its own, that late.
	slow := func(stream []byte) (repairs int, out []byte) {
		m, at := newMender(), time.Now()
		m.now = func() time.Time { at = at.Add(maxHeldFor); return at }
		for block := range slices.Chunk(stream, 188) {
			out = append(out, m.pass(block)...)
		}
		out = m.flush(out)
		return m.repairs, out
	}
	if repairs, out := slow(stream); repairs != 0 || !bytes.Equal(out, stream) {
		t.Error("a slow stream that lacks nothing was changed")
	}
	for _, lost := range []int{begin[60], begin[100], begin[120]} {
		repairs, out := slow(slices.Concat(stream[:lost*188], stream[(lost+1)*188:]))
		if n := losses(slices.Clone(out)); repairs+n != 1 {
			t.Errorf("a loss of packet %d: %d repairs, and the watcher finds %d", lost, repairs, n)
		}
	}
}

// repacked is a stream of the same pictures, in PES packets of as many as each says.
func repacked(stream []byte, each func(picture int) int) []byte {
	begin := append(begins(stream), len(stream)/188)
	w := stillMender()
	w.pid = 0x100
	out := slices.Clone(stream[:begin[0]*188])
	for i := 0; i+1 < len(begin); {
		n := min(each(i), len(begin)-1-i)
		head, es := elementary(nil, stream[begin[i]*188:begin[i+1]*188], w.pid)
		for j := 1; j < n; j++ {
			_, more := elementary(nil, stream[begin[i+j]*188:begin[i+j+1]*188], w.pid)
			es = append(es, more...)
		}
		out = w.replaced(out, nil, head, es)
		i += n
	}
	return out
}

// A stream can be odd and lack nothing.
func TestRealFFmpegAnOddStreamIsNotMended(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	stream := syntheticStream(t, ffmpeg, "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25", "-t", "8", "-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p",
		"-g", "50", "-keyint_min", "50", "-sc_threshold", "0", "-bf", "0")
	for name, each := range map[string]func(int) int{
		"two pictures in each packet":        func(int) int { return 2 },
		"two in one now and then":            func(i int) int { return 1 + i%7/6 },
		"two in one from some keyframe on":   func(i int) int { return 1 + min(1, i/120) },
		"three in one, once":                 func(i int) int { return 1 + 2*(1-min(1, max(i-130, 130-i))) },
		"one in each, as it was written now": func(int) int { return 1 },
	} {
		odd := repacked(stream, each)
		m := stillMender()
		if out := mended(m, odd); !bytes.Equal(out, odd) || m.repairs != 0 {
			t.Errorf("%s: it was changed, with %d repairs", name, m.repairs)
		}
	}
}

// A source that counts its packets anew now and then lacks nothing: no picture is left
// out, however often it does. And one that comes back with another clock is not mended by
// what it was before.
func TestRealFFmpegWhatOnlyLooksLikeALoss(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	stream := syntheticStream(t, ffmpeg, "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25", "-t", "8", "-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p",
		"-g", "50", "-keyint_min", "50", "-sc_threshold", "0")
	begin := begins(stream)
	anew, by := slices.Clone(stream), byte(0)
	for i, at := range begin {
		// One picture in some two hundred ends with a packet that needs no filling, and
		// could be missing its end.
		if last := at - 1; i > 60 && i%3 == 0 && isOf(anew[last*188:], 0x100) && filled(anew[last*188:]) {
			by += 5
		}
		to := len(anew) / 188
		if i+1 < len(begin) {
			to = begin[i+1]
		}
		for ; at < to; at++ {
			if pkt := anew[at*188:]; isOf(pkt, 0x100) {
				pkt[3] = pkt[3]&0xF0 | (pkt[3]+by)&0xF
			}
		}
	}
	m := stillMender()
	got := mended(m, anew)
	if m.repairs != 0 || !slices.Equal(shown(t, ffmpeg, got), shown(t, ffmpeg, stream)) {
		t.Errorf("%d repairs of a source that lacks nothing", m.repairs)
	}

	m = stillMender()
	back := slices.Concat(stream[:begin[120]*188], stream[begin[60]*188:begin[90]*188])
	if got := mended(m, back); m.repairs != 0 || len(begins(got)) < len(begins(back))-1 {
		t.Errorf("%d repairs of a source that went back", m.repairs)
	}
}

// The numbers of reference pictures begin anew after sixteen, at the shortest. After a
// hole that so many fit in, one that seems to follow says nothing.
func TestALossOfAsManyPicturesAsAreCounted(t *testing.T) {
	m := stillMender()
	var ok bool
	// Baseline, 320x192, numbers of four bits, shown in the order they come.
	if m.sequence, ok = mpegts.ParseH264Sequence([]byte{66, 0, 30, 0xDA, 0x05, 0x06, 0x64}); !ok || m.sequence.Numbers() != 16 {
		t.Fatalf("%+v, %t", m.sequence, ok)
	}
	const picture = pcrHz / 50
	m.decodedAt, m.every = pcrHz, picture
	for missing, many := range map[int64]bool{1: false, 5: false, 15: true, 16: true, 31: true} {
		if got := m.manyMissing(pcrHz + (missing+1)*picture); got != many {
			t.Errorf("%d pictures missing: %t", missing, got)
		}
	}
}

// What a replaced picture brings for others goes on: parameter sets, and that the
// program's clock jumps.
func TestWhatAReplacedPictureBringsGoesOn(t *testing.T) {
	set := []byte{0, 0, 1, 0x68, 0xCE, 0x38, 0x80}
	if got := notesOf(slices.Concat([]byte{0, 0, 1, 9, 0xF0}, set, []byte{0, 0, 1, 0x41, 1, 2, 3})); !bytes.Contains(got, set[:6]) {
		t.Errorf("a parameter set is left out: % x", got)
	}
	m := stillMender()
	m.pid = 0x100
	jump := slices.Repeat([]byte{0xFF}, 188)
	copy(jump, []byte{tsSync, 1, 0, 0x30, 1, 0x80})
	if out := m.without(nil, jump); len(out) != 188 || out[5] != 0x80 || payloadStart(out) < 188 {
		t.Error("a jump of the clock that is said without a time is left out")
	}
}

// A keyframe that is lost altogether is no reason to begin a new run or a longer segment:
// the one that stands in for it is where it was to be.
func TestRealFFmpegALostKeyframeStillBeginsASegment(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	stream := syntheticStream(t, ffmpeg, "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25", "-t", "14", "-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p",
		"-g", "50", "-keyint_min", "50", "-sc_threshold", "0", "-bf", "3")
	begin := begins(stream)
	for name, lossy := range map[string][]byte{
		"some of it": slices.Concat(stream[:(begin[200]+2)*188], stream[(begin[200]+4)*188:]),
		"all of it":  slices.Concat(stream[:begin[200]*188], stream[begin[201]*188:]),
	} {
		t.Run(name, func(t *testing.T) {
			r, ring := packageAsPlanned(t, ffmpeg, stream)
			writePaced(t, ring, lossy, 14, 8)
			waitSegments(t, r, 1, 5)
			r.mu.Lock()
			defer r.mu.Unlock()
			for _, s := range r.cur.segs {
				if s.duration > 2.2 {
					t.Errorf("segment %d lasts %.2f s", s.seq, s.duration)
				}
			}
			if r.nextRun != 1 {
				t.Errorf("%d runs", r.nextRun)
			}
		})
	}
}

// A picture that comes in two PES packets, with its slice cut in two, is not replaced in
// part: what follows of it would be read as more of the new one.
func TestRealFFmpegAPictureInPiecesIsNotReplacedInPart(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	stream := syntheticStream(t, ffmpeg, "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25", "-t", "8", "-vf", "noise=alls=8:allf=t", "-c:v", "libx264", "-preset", "veryfast",
		"-b:v", "2M", "-pix_fmt", "yuv420p", "-g", "50", "-keyint_min", "50", "-sc_threshold", "0", "-bf", "0")
	begin := begins(stream)
	w := stillMender()
	w.pid = 0x100
	pieces := slices.Clone(stream[:begin[0]*188])
	for i := range len(begin) - 1 {
		head, es := elementary(nil, stream[begin[i]*188:begin[i+1]*188], w.pid)
		if i < 60 {
			pieces = w.replaced(pieces, nil, head, es)
			continue
		}
		pieces = w.replaced(pieces, nil, head, es[:len(es)/2])
		// The rest has a header, and no delimiter.
		rest := w.replaced(nil, nil, head, es[len(es)/2:])
		mark := bytes.Index(rest, []byte{0, 0, 0, 1, 9, 0xF0})
		copy(rest[mark:mark+6], []byte{7, 7, 7, 7, 7, 7})
		pieces = append(pieces, rest...)
	}
	m := stillMender()
	if out := mended(m, pieces); !bytes.Equal(out, pieces) || m.repairs != 0 {
		t.Errorf("a stream of pieces was changed, with %d repairs", m.repairs)
	}
	at := begins(pieces)
	lossy := slices.Concat(pieces[:(at[100]+1)*188], pieces[(at[100]+2)*188:])
	if n := lossesSeen(stillMender(), lossy); n != 1 {
		t.Errorf("the watcher finds %d losses of 1", n)
	}
}

// A time that is damaged with its picture is no hole to fill.
func TestRealFFmpegADamagedTimeFillsNothing(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	stream := syntheticStream(t, ffmpeg, "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25", "-t", "4", "-vf", "noise=alls=8:allf=t", "-c:v", "libx264", "-preset", "veryfast",
		"-b:v", "2M", "-pix_fmt", "yuv420p", "-g", "50", "-keyint_min", "50", "-sc_threshold", "0", "-bf", "0")
	begin := begins(stream)
	at := begin[20] * 188
	pkt := stream[at : at+188]
	head := pkt[payloadStart(pkt):]
	copy(head, timed(head[:14], pcrHz*3600*3, pcrHz*3600*3)[:14])
	head[7], head[8] = 0x80, 5
	lossy := slices.Concat(stream[:at+188], stream[at+2*188:])
	m := stillMender()
	if n := len(begins(mended(m, lossy))) - len(begin); n > 2 {
		t.Errorf("%d pictures more than there were", n)
	}
}

// The first picture behind a hole can bring a parameter set. Those that fill the hole come
// before it, and go by the last one's.
func TestAHoleIsFilledByTheSetThatIsKnown(t *testing.T) {
	m := stillMender()
	m.sequence, _ = mpegts.ParseH264Sequence([]byte{66, 0, 30, 0xDA, 0x05, 0x06, 0x64})
	m.pid, m.set, m.still, m.every, m.decodedAt, m.shownAt = 0x100, 0, true, 3600, 90_000, 90_000
	head := timed([]byte{0, 0, 1, 0xE0, 0, 0, 0x80, 0x80, 5}, 90_000+3*3600, 90_000+3*3600)
	out, ok := m.fill(nil, head, mpegts.H264Picture{}, 90_000+3*3600, 90_000+3*3600)
	if n := len(begins(out)); !ok || n != 2 {
		t.Fatalf("%d pictures in a hole of two, %t", n, ok)
	}
	_, es := elementary(nil, out[:188], m.pid)
	slice, ok := m.read(es, false)
	if !ok || slice.Set != 0 || slice.Number != 1 {
		t.Errorf("%+v, %t", slice, ok)
	}
}

// A picture that was let go of early is one that came: what is missing later is counted
// from it. And what a damaged picture brings for others is not believed.
func TestRealFFmpegALossBehindASlowPicture(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	stream := syntheticStream(t, ffmpeg, "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25", "-t", "8", "-vf", "noise=alls=8:allf=t", "-c:v", "libx264", "-preset", "veryfast",
		"-b:v", "2M", "-pix_fmt", "yuv420p", "-g", "50", "-keyint_min", "50", "-sc_threshold", "0", "-bf", "0")
	begin := begins(stream)
	m, at := newMender(), time.Now()
	m.now = func() time.Time { return at }
	out := m.pass(stream[:(begin[60]+3)*188])
	at = at.Add(2 * maxHeldFor)
	out = append(out, m.pass(stream[(begin[60]+3)*188:(begin[60]+4)*188])...) // it is let go of
	out = append(out, m.pass(stream[(begin[60]+4)*188:(begin[62]+2)*188])...)
	out = append(out, m.pass(stream[(begin[62]+3)*188:])...)
	out = m.flush(out)
	if m.repairs != 1 || len(begins(out)) != len(begin) {
		t.Errorf("%d repairs, %d pictures of %d", m.repairs, len(begins(out)), len(begin))
	}
	requireNoHole(t, out)
	shown(t, ffmpeg, out)
}

// On a channel that is sent evenly a keyframe takes longer to come than a picture is held.
// The pictures behind it are mended all the same, and it can stand in for the next.
func TestRealFFmpegAKeyframeThatIsLongInComing(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	stream := syntheticStream(t, ffmpeg, "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25", "-t", "8", "-vf", "noise=alls=8:allf=t", "-c:v", "libx264", "-preset", "veryfast",
		"-b:v", "1M", "-pix_fmt", "yuv420p", "-g", "50", "-keyint_min", "50", "-sc_threshold", "0", "-bf", "0")
	begin := begins(stream)
	// So many packets of the second keyframe in twice that time.
	each := 2 * maxHeldFor / time.Duration(begin[51]-begin[50])
	evenly := func(stream []byte) (*mender, []byte) {
		m, at := newMender(), time.Now()
		m.now = func() time.Time { return at }
		var out []byte
		for pkt := range slices.Chunk(stream, 188) {
			at = at.Add(each)
			out = append(out, m.pass(pkt)...)
		}
		out = m.flush(out)
		return m, out
	}
	if m, out := evenly(stream); m.repairs != 0 || !bytes.Equal(out, stream) {
		t.Fatal("a stream that lacks nothing was changed")
	}
	for name, lossy := range map[string][]byte{
		"a picture behind it": slices.Concat(stream[:(begin[110]+1)*188], stream[(begin[110]+2)*188:]),
		"the next one":        slices.Concat(stream[:begin[150]*188], stream[begin[151]*188:]),
	} {
		m, out := evenly(lossy)
		if m.repairs != 1 || losses(slices.Clone(out)) != 0 || len(begins(out)) < len(begin)-1 {
			t.Errorf("%s: %d repairs, %d pictures of %d", name, m.repairs, len(begins(out)), len(begin))
		}
		shown(t, ffmpeg, out)
	}
	// A loss in one keyframe doesn't make the next that is lost be waited for longer.
	inKey := begin[100] + (begin[101]-begin[100])*3/4
	twice := slices.Concat(stream[:inKey*188], stream[(inKey+1)*188:begin[150]*188], stream[begin[151]*188:])
	if m, _ := evenly(twice); m.gap != mendGroup*pcrHz/mendRate {
		t.Errorf("keyframes are taken to be %.2f s apart", float64(m.gap)/pcrHz)
	}
	if _, out := evenly(slices.Concat(stream[:(begin[100]+(begin[101]-begin[100])*3/4)*188], stream[(begin[100]+(begin[101]-begin[100])*3/4+1)*188:])); losses(out) != 1 {
		t.Error("the watcher doesn't find a loss in the rest of a keyframe")
	}
}

// Where whole pictures come so far apart that each is passed on before the next, a loss is
// found once, and never not at all.
func TestRealFFmpegALossBetweenPicturesThatArePassedOn(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	stream := syntheticStream(t, ffmpeg, "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25", "-t", "8", "-vf", "noise=alls=8:allf=t", "-c:v", "libx264", "-preset", "veryfast",
		"-b:v", "2M", "-pix_fmt", "yuv420p", "-g", "50", "-keyint_min", "50", "-sc_threshold", "0", "-bf", "0")
	begin := begins(stream)
	of := func(from, to int) (n int) { // packets of the picture
		for i := from; i < to; i++ {
			if pkt := stream[i*188:]; isOf(pkt, 0x100) && payloadStart(pkt) < 188 {
				n++
			}
		}
		return n
	}
	sixteens := 0
	for ; of(begin[110], begin[112]+sixteens)%16 != 0; sixteens++ {
	}
	into := begin[121] + 4
	for of(begin[120]+4, into)%16 == 0 { // what nobody can see
		into++
	}
	for name, cut := range map[string][2]int{
		"from one into the next": {begin[120] + 4, into},
		"by sixteens":            {begin[110], begin[112] + sixteens},
	} {
		m, at := newMender(), time.Now()
		m.now = func() time.Time { return at }
		var out []byte
		lossy := slices.Concat(stream[:cut[0]*188], stream[cut[1]*188:])
		all := append(begins(lossy), len(lossy)/188)
		out = append(out, m.pass(lossy[:all[0]*188])...)
		for i := range len(all) - 1 {
			out = append(out, m.pass(lossy[all[i]*188:all[i+1]*188])...)
			at = at.Add(maxHeldFor + 1)
			out = append(out, m.pass(nil)...)
		}
		out = m.flush(out)
		if n := losses(slices.Clone(out)); m.repairs+n != 1 {
			t.Errorf("%s, %d packets: %d repairs, and the watcher finds %d", name, of(cut[0], cut[1]), m.repairs, n)
		}
	}
}

// A picture that never ends is not kept for good, and mending begins again with the next
// keyframe. What came is passed on as it was.
func TestRealFFmpegAPictureWithoutEndIsNotKept(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	stream := keyedStream(t, ffmpeg, "testsrc2")
	begin := begins(stream)
	m, now := newMender(), time.Now()
	m.now = func() time.Time { return now }
	first := stream[:(begin[60]+1)*188]
	in, out := slices.Clone(first), m.pass(first)
	endless := slices.Clone(stream[(begin[60]+1)*188 : (begin[60]+2)*188])
	counter := stream[begin[60]*188+3]
	for len(in) < 3*maxHeld {
		var block []byte
		for range 300 {
			counter++
			endless[3] = 0x10 | counter&0xF
			block = append(block, endless...)
		}
		now = now.Add(10 * time.Millisecond)
		in, out = append(in, block...), append(out, m.pass(block)...)
		if len(m.held) > maxHeld {
			t.Fatalf("%d MB are kept of it", len(m.held)>>20)
		}
	}
	if !bytes.Equal(in, out) {
		t.Error("it was changed")
	}
	// The stream goes on, and loses a picture behind its next keyframe.
	shift := counter - stream[(begin[100]-1)*188+3]
	rest := slices.Clone(stream[begin[100]*188:])
	for i := range len(rest) / 188 {
		if pkt := rest[i*188:]; isOf(pkt, 0x100) {
			pkt[3] = pkt[3]&0xF0 | (pkt[3]+shift)&0xF
		}
	}
	lost := (begin[110] - begin[100]) * 188
	m.flush(m.pass(slices.Concat(rest[:lost], rest[lost+188:])))
	if m.repairs != 1 {
		t.Errorf("%d repairs behind it, want 1", m.repairs)
	}
}

// Behind a mark that says that another stream begins, the last keyframe is of no use: it
// shows the stream before. The mark can be on a packet without any of the picture, or on
// those of a clock that has its own, and the clock can go on.
func TestRealFFmpegNoKeyframeStandsInAcrossABreak(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	before, behind := keyedStream(t, ffmpeg, "testsrc2"), keyedStream(t, ffmpeg, "smptebars")
	from, to := begins(before)[100]*188, begins(behind)[100]*188
	const clockPID = 0x155
	seam := func(pid uint16) []byte {
		return tsPacket(pid, false, append([]byte{0x80}, bytes.Repeat([]byte{0xFF}, 182)...), nil)
	}
	// Tables that name a clock of its own, in the place of each that is in a stream.
	program := pmtPacket([]testStream{{ptype: 0x1B, pid: 0x100}})
	program[13], program[14] = 0xE0|clockPID>>8, clockPID&0xFF
	ownClock := func(stream []byte) []byte {
		out := slices.Concat(patPacket(), program)
		for pkt := range slices.Chunk(stream, 188) {
			if isOf(pkt, 0x100) {
				out = append(out, pkt...)
			}
		}
		return out
	}
	// The other stream begins at its keyframe, which lacks two packets.
	lossy := slices.Concat(behind[to:to+188], behind[to+3*188:])
	for name, tc := range map[string]struct {
		stream  []byte
		repairs int
	}{
		"marked":                       {slices.Concat(before[:from], seam(0x100), lossy), 0},
		"not marked":                   {slices.Concat(before[:from], lossy), 1},
		"marked on a clock of its own": {slices.Concat(ownClock(before[:from]), seam(clockPID), ownClock(lossy)), 0},
		"another stream's mark":        {slices.Concat(ownClock(before[:from]), seam(clockPID+1), ownClock(lossy)), 1},
	} {
		m := stillMender()
		m.flush(m.pass(tc.stream))
		if m.repairs != tc.repairs {
			t.Errorf("%s: %d repairs, want %d", name, m.repairs, tc.repairs)
		}
	}
}

// keyedStream is eight seconds of 25 pictures, every fiftieth a keyframe.
func keyedStream(t *testing.T, ffmpeg, source string) []byte {
	t.Helper()
	return syntheticStream(t, ffmpeg, "-f", "lavfi", "-i", source+"=size=320x180:rate=25", "-t", "8", "-c:v", "libx264", "-preset", "veryfast",
		"-pix_fmt", "yuv420p", "-g", "50", "-keyint_min", "50", "-sc_threshold", "0", "-bf", "0")
}

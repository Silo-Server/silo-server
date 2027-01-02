package playback

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A run from segment 5, at 10 seconds of a clock that starts at 100.
func reportedRun(short shortAudio) TranscodeOpts {
	short.fileStart, short.videoStart, short.videoEnd = 100, 100, 130
	return TranscodeOpts{SeekSeconds: 10, StartSegmentNumber: 5, SegmentDuration: 2, TargetCodecVideo: "h264", TargetCodecAudio: audioCodecAACV3, shortAudio: &short}
}

func TestShortAudioReadReleasesSegments(t *testing.T) {
	tests := []struct {
		name  string
		short shortAudio
		// The pipe can split a line anywhere.
		report []string
		ended  bool // as far as a look at the file can tell
		// last is the last segment released, and 99 stands for all of them.
		last int
	}{
		{name: "nothing read", last: 4},
		{name: "one packet short of a segment", report: []string{"#tb 0: 1/1000\n0, 111900, 111900, 99, 9, 0x0\n"}, last: 4},
		{name: "split lines", report: []string{"#tb 0: 1/10", "00\nframe=1\n0, 113900, 11", "3990, 10, 9, 0x0\n0, 1140"}, last: 6},
		{name: "no more sound in the file", report: []string{"#tb 0: 1/1000\n0, 111000, 111000, 10, 9, 0x0\n"}, ended: true, last: 99},
		{name: "end of the track, known from the probe", short: shortAudio{audioEnd: 113}, report: []string{"#tb 0: 1/1000\n0, 112968, 112968, 32, 9, 0x0\n"}, last: 99},
		{name: "track over before the run", short: shortAudio{audioEnd: 105}, last: 99},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			read := newShortAudioRead(reportedRun(tc.short), t.TempDir())
			for _, part := range tc.report {
				if n, err := read.Write([]byte(part)); n != len(part) || err != nil {
					t.Fatal(n, err)
				}
			}
			read.ended = tc.ended
			for number := range 30 {
				if got, want := read.reaches(number), number <= tc.last; got != want && number >= 5 {
					t.Errorf("segment %d released: %v, want %v", number, got, want)
				}
			}
		})
	}
}

// Only a run that ended without reading the track to its end is dropped.
func TestShortAudioReadDropsRuns(t *testing.T) {
	failed := os.ErrProcessDone
	read, end := "#tb 0: 1/1000\n0, 111000, 111000, 10, 9, 0x0\n", "#tb 0: 1/1000\n0, 112968, 112968, 32, 9, 0x0\n"
	tests := []struct {
		name, report string
		over         bool // the track, before the run
		waitErr      error
		demuxError   bool
		want         bool
	}{
		{name: "read to the end", report: end},
		{name: "cut off", report: read, want: true},
		{name: "stopped at a demux error", report: read, waitErr: failed, demuxError: true, want: true},
		{name: "never opened", waitErr: failed, want: true},
		{name: "failed while it encoded", report: read, waitErr: failed},
		{name: "failed after the end of the track", report: end, waitErr: failed},
		{name: "after the track", over: true, report: "frame=40\n"},
		{name: "after the track, never opened", over: true, waitErr: failed, want: true},
		{name: "after the track, failed before the first picture", over: true, report: "frame=0\n", waitErr: failed, want: true},
		{name: "after the track, failed while it encoded", over: true, report: "frame=40\n", waitErr: failed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			short := shortAudio{audioEnd: 113}
			if tc.over {
				short.audioEnd = 105
			}
			r := newShortAudioRead(reportedRun(short), t.TempDir())
			if _, err := r.Write([]byte(tc.report)); err != nil {
				t.Fatal(err)
			}
			if got := r.drop(tc.waitErr, tc.demuxError); got != tc.want {
				t.Fatalf("dropped = %v, want %v", got, tc.want)
			}
		})
	}
}

// A run is stuck when FFmpeg neither reads the second input nor encodes, for a
// reason of its own. Each case is a run that said the last thing a while ago.
func TestShortAudioReadStalls(t *testing.T) {
	sound := "#tb 0: 1/1000\n0, 111000, 111000, 10, 9, 0x0\n"
	over := shortAudio{audioEnd: 111}
	tests := []struct {
		name, report string
		short        shortAudio
		quiet        time.Duration
		// then is reported, or the throttler holds FFmpeg, or a look at the
		// file that began so long ago is over, before the check.
		then            string
		throttled       bool
		looking, looked time.Duration
		lookErr         error
		want            bool
	}{
		{name: "inputs not open", quiet: 11 * time.Second, want: true},
		{name: "inputs not open, after the end of the track", short: shortAudio{audioEnd: 105}, quiet: 11 * time.Second, want: true},
		{name: "nothing read since they opened", report: "frame=0\n", quiet: 11 * time.Second, want: true},
		{name: "stopped in the sound", report: sound + "frame=40\n", quiet: 11 * time.Second, want: true},
		{name: "stopped after the sound", short: over, report: sound + "frame=40\n", quiet: 11 * time.Second, want: true},
		{name: "short pause", report: sound + "frame=40\n", quiet: 9 * time.Second},
		{name: "ahead of a slow encode", report: sound + "frame=40\n", quiet: 11 * time.Second, then: "frame=41\n"},
		{name: "the same count again", report: sound + "frame=40\n", quiet: 11 * time.Second, then: "frame=40\nprogress=continue\n", want: true},
		{name: "long look at the rest of the file", report: sound + "frame=40\n", quiet: 45 * time.Second, looking: 40 * time.Second},
		{name: "just after it", report: sound + "frame=40\n", quiet: 45 * time.Second, looked: 40 * time.Second},
		{name: "well after it", report: sound + "frame=40\n", quiet: 45 * time.Second, looked: 30 * time.Second, want: true},
		{name: "after a look that got stuck", report: sound + "frame=40\n", quiet: 15 * time.Second, looked: 10 * time.Second, lookErr: os.ErrProcessDone, want: true},
		{name: "after a look, with pictures since", report: sound + "frame=40\n", quiet: time.Second, looked: 40 * time.Second},
		{name: "before the first picture", report: sound + "frame=0\n", quiet: 11 * time.Second},
		{name: "no first picture", report: sound + "frame=0\n", quiet: 21 * time.Second, want: true},
		{name: "held by the throttler", report: sound + "frame=40\n", quiet: time.Hour, throttled: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			r := newShortAudioRead(reportedRun(tc.short), dir)
			write := func(report string) {
				if _, err := r.Write([]byte(report)); err != nil {
					t.Fatal(err)
				}
			}
			write(tc.report)
			r.movedAt = r.movedAt.Add(-tc.quiet)
			write(tc.then)
			if tc.looking > 0 {
				r.looked = make(chan struct{})
			}
			if tc.looked > 0 {
				r.sawRest(time.Now().Add(-tc.looked), false, tc.lookErr)
				if r.movedAt.After(time.Now()) {
					t.Fatal("the pause begins in the future")
				}
			}
			if tc.throttled && r.check(dir, true) == shortAudioCut {
				t.Fatal("cut while the throttler holds FFmpeg")
			}
			// The time FFmpeg was held does not count after it is let go.
			if cut := r.check(dir, false) == shortAudioCut; cut != tc.want {
				t.Fatalf("cut = %v, want %v", cut, tc.want)
			}
		})
	}
}

// The server reads the file itself only for silence that nothing accounts for,
// and in a long pause. It does so once for each point the sound has got to.
func TestShortAudioReadLooksAtTheFile(t *testing.T) {
	const more = "0, 111500, 111500, 10, 9, 0x0\n"
	over := make(chan struct{})
	close(over)
	tests := []struct {
		name    string
		short   shortAudio
		quiet   time.Duration
		silence bool
		looked  chan struct{} // closed when the look at the sound so far is over
		then    string        // reported after that look
		want    shortAudioVerdict
	}{
		{name: "sound goes on", want: shortAudioGoOn},
		{name: "pause", quiet: 6 * time.Second, want: shortAudioLook},
		{name: "pause in a track whose end is known", short: shortAudio{audioEnd: 120}, quiet: 6 * time.Second, want: shortAudioGoOn},
		{name: "pause after the known end", short: shortAudio{audioEnd: 111}, quiet: 6 * time.Second, want: shortAudioLook},
		{name: "same pause", quiet: 6 * time.Second, looked: over, want: shortAudioGoOn},
		{name: "silence", silence: true, want: shortAudioLook},
		{name: "silence in a track whose end is known", short: shortAudio{audioEnd: 120}, silence: true, want: shortAudioCut},
		{name: "silence, still looking", silence: true, looked: make(chan struct{}), want: shortAudioGoOn},
		{name: "silence in place of sound", silence: true, looked: over, want: shortAudioCut},
		{name: "silence after more sound", silence: true, looked: over, then: more, want: shortAudioLook},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir, run := t.TempDir(), reportedRun(tc.short)
			r := newShortAudioRead(run, dir)
			write := func(report string) {
				if _, err := r.Write([]byte(report)); err != nil {
					t.Fatal(err)
				}
			}
			write("#tb 0: 1/1000\n0, 111000, 111000, 10, 9, 0x0\nframe=40\n")
			r.looked, r.lookedFrom = tc.looked, r.audio
			write(tc.then)
			r.movedAt = r.movedAt.Add(-tc.quiet)
			r.reportedAt = r.reportedAt.Add(-time.Minute)
			if tc.silence {
				if err := os.WriteFile(filepath.Join(dir, segmentFilename(6, run)), []byte("silence"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if got := r.check(dir, false); got != tc.want {
				t.Fatalf("verdict %d, want %d", got, tc.want)
			}
		})
	}
}

// Once silence follows the last sound, the second input is over. Whatever holds
// FFmpeg up after that, it is not the silence.
func TestShortAudioReadIsOverWithTheSilence(t *testing.T) {
	dir, run := t.TempDir(), reportedRun(shortAudio{audioEnd: 111})
	r := newShortAudioRead(run, dir)
	if _, err := r.Write([]byte("#tb 0: 1/1000\n0, 111000, 111000, 10, 9, 0x0\n")); err != nil {
		t.Fatal(err)
	}
	r.reportedAt = r.reportedAt.Add(-time.Minute)
	if r.check(dir, false) == shortAudioOver {
		t.Fatal("over before any silence")
	}
	if err := os.WriteFile(filepath.Join(dir, segmentFilename(6, run)), []byte("silence"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := r.check(dir, false); got != shortAudioOver {
		t.Fatalf("verdict %d, want over", got)
	}
}

// A dropped run takes away only what may hold silence in place of sound.
func TestDroppedRunLeavesGoodSegments(t *testing.T) {
	dir, run := t.TempDir(), reportedRun(shortAudio{audioEnd: 120})
	run.OutputDir = dir
	path := func(number int) string { return filepath.Join(dir, segmentFilename(number, run)) }
	write := func(path, content string) {
		if err := os.WriteFile(path+".tmp", []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".tmp", path); err != nil {
			t.Fatal(err)
		}
	}
	for _, number := range []int{4, 5, 6, 9} {
		write(path(number), "earlier")
	}
	read := newShortAudioRead(run, dir)
	if _, err := read.Write([]byte("#tb 0: 1/1000\n0, 111990, 111990, 10, 9, 0x0\n")); err != nil {
		t.Fatal(err)
	}
	for _, number := range []int{5, 6, 7} { // the sound of 5 was read
		write(path(number), "this run")
	}
	playlist := filepath.Join(dir, "stream.m3u8")
	write(playlist, "#EXTM3U\n")
	session := &TranscodeSession{outputDir: dir, opts: run, shortAudioRead: read}
	if !read.drop(nil, false) {
		t.Fatal("not dropped")
	}
	session.dropCutShortAudio(t.Context(), read)
	for number, want := range map[int]string{4: "earlier", 5: "this run", 6: "", 7: "", 9: "earlier"} {
		if got, _ := os.ReadFile(path(number)); string(got) != want {
			t.Errorf("segment %d holds %q, want %q", number, got, want)
		}
	}
	if _, err := os.Stat(playlist); !os.IsNotExist(err) {
		t.Error("the playlist still lists the segments that are gone")
	}
}

// Segments that an earlier run wrote are not this run's silence, until it
// replaces them.
func TestShortAudioReadKeepsEarlierSegments(t *testing.T) {
	dir, run := t.TempDir(), reportedRun(shortAudio{audioEnd: 120})
	write := func(number int, content string) string {
		path := filepath.Join(dir, segmentFilename(number, run))
		if err := os.WriteFile(path+".tmp", []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".tmp", path); err != nil {
			t.Fatal(err)
		}
		return path
	}
	released := func(read *shortAudioRead, path string, number int) bool {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return read.covers(number, info)
	}
	before, replaced := write(4, "earlier"), write(6, "earlier")
	read := newShortAudioRead(run, dir)
	read.reportedAt = time.Now().Add(-time.Minute)
	if read.check(dir, false) == shortAudioCut || !released(read, before, 4) || !released(read, replaced, 6) {
		t.Fatal("an earlier run's segment counts as this run's")
	}
	write(6, "silence")
	if read.check(dir, false) != shortAudioCut || released(read, replaced, 6) || !read.drop(os.ErrProcessDone, false) {
		t.Fatal("silence is not noticed")
	}
	read.removeSilenced(dir)
	if _, err := os.Stat(replaced); !os.IsNotExist(err) {
		t.Fatal("silence stays")
	}
	if _, err := os.Stat(before); err != nil {
		t.Fatal(err)
	}
}

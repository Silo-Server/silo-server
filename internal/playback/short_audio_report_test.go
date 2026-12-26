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
		// last is the last segment released, and 99 stands for all of them.
		last int
	}{
		{name: "nothing read", last: 4},
		{name: "one packet short of a segment", report: []string{"#tb 0: 1/1000\n0, 111900, 111900, 99, 9, 0x0\n"}, last: 4},
		{name: "split lines", report: []string{"#tb 0: 1/10", "00\n#tb 1: 1/90000\n0, 113900, 11", "3990, 10, 9, 0x0\n0, 1140"}, last: 6},
		{name: "video alone releases nothing", report: []string{"#tb 0: 1/1000\n#tb 1: 1/10\n0, 111000, 111000, 10, 9, 0x0\n1, 1280, 1280, 1, 9, 0x0\n"}, last: 4},
		{name: "end of the file", report: []string{"#tb 0: 1/1000\n#tb 1: 1/10\n0, 111000, 111000, 10, 9, 0x0\n1, NOPTS, 1299, 1, 9, 0x0, F=0x0\n"}, last: 99},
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
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newShortAudioRead(reportedRun(shortAudio{audioEnd: 113}), t.TempDir())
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
	sound := "#tb 0: 1/1000\n#tb 1: 1/10\n0, 111000, 111000, 10, 9, 0x0\n"
	tests := []struct {
		name, report string
		short        shortAudio
		quiet        time.Duration
		// then is reported, or the throttler holds FFmpeg, before the check.
		then      string
		throttled bool
		want      bool
	}{
		{name: "inputs not open", quiet: 11 * time.Second, want: true},
		{name: "inputs not open, after the end of the track", short: shortAudio{audioEnd: 105}, quiet: 11 * time.Second, want: true},
		{name: "nothing read since they opened", report: "frame=0\n", quiet: 11 * time.Second, want: true},
		{name: "stopped in the sound", report: sound + "frame=40\n", quiet: 11 * time.Second, want: true},
		{name: "stopped after the sound", short: shortAudio{audioEnd: 111}, report: sound + "1, 1200, 1200, 1, 9, 0x0\nframe=40\n", quiet: 11 * time.Second, want: true},
		{name: "short pause", report: sound + "frame=40\n", quiet: 9 * time.Second},
		{name: "ahead of a slow encode", report: sound + "frame=40\n", quiet: 11 * time.Second, then: "frame=41\n"},
		{name: "the same count again", report: sound + "frame=40\n", quiet: 11 * time.Second, then: "frame=40\nprogress=continue\n", want: true},
		{name: "reading on after the sound", short: shortAudio{audioEnd: 111}, report: sound + "frame=40\n", quiet: 11 * time.Second, then: "1, 1201, 1201, 1, 9, 0x0\n"},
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
			if tc.throttled {
				if cut, _ := r.check(dir, true); cut {
					t.Fatal("cut while the throttler holds FFmpeg")
				}
			}
			// The time FFmpeg was held does not count after it is let go.
			if cut, _ := r.check(dir, false); cut != tc.want {
				t.Fatalf("cut = %v, want %v", cut, tc.want)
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
	if _, over := r.check(dir, false); over {
		t.Fatal("over before any silence")
	}
	if err := os.WriteFile(filepath.Join(dir, segmentFilename(6, run)), []byte("silence"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cut, over := r.check(dir, false); cut || !over {
		t.Fatalf("cut = %v, over = %v", cut, over)
	}
}

// Segments that an earlier run wrote are not this run's silence, until it
// replaces them.
func TestShortAudioReadKeepsEarlierSegments(t *testing.T) {
	dir, run := t.TempDir(), reportedRun(shortAudio{})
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
	if cut, _ := read.check(dir, false); cut || !released(read, before, 4) || !released(read, replaced, 6) {
		t.Fatal("an earlier run's segment counts as this run's")
	}
	write(6, "silence")
	if cut, _ := read.check(dir, false); !cut || released(read, replaced, 6) || !read.drop(os.ErrProcessDone, false) {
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

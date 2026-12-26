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
	if !released(read, before, 4) || !released(read, replaced, 6) || read.silences(dir) {
		t.Fatal("an earlier run's segment counts as this run's")
	}
	write(6, "silence")
	if released(read, replaced, 6) || !read.silences(dir) || !read.drop(os.ErrProcessDone, false) {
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

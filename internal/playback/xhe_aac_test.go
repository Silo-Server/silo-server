package playback

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// The decode check's stand-in FFmpeg prints what a real one does. FFmpeg exits
// 0 whether it lacks a decoder for part of the track or met damaged packets.
const (
	ffmpegMissingDecoder = "echo 'Error submitting packet to decoder: Not yet implemented in FFmpeg, patches welcome' >&2\n"
	ffmpegDamagedPackets = "echo 'Error submitting packet to decoder: Invalid data found when processing input' >&2\n"
)

// standInFFmpeg writes a script and returns it with a function that reads the
// arguments of each run so far.
func standInFFmpeg(t *testing.T, body string) (string, func() []string) {
	t.Helper()
	dir := t.TempDir()
	path, calls := filepath.Join(dir, "ffmpeg"), filepath.Join(dir, "calls")
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho \"$@\" >>'"+calls+"'\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
	return path, func() []string {
		data, err := os.ReadFile(calls)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
}

func TestAudioTrackDecodesReadsFFmpegsErrors(t *testing.T) {
	for _, test := range []struct {
		name, body string
		want       bool
		// runs is how often two checks of the file run FFmpeg: an answer is
		// kept, and a failure to answer is not.
		runs int
	}{
		{name: "missing decoder", body: ffmpegMissingDecoder, want: false, runs: 1},
		{name: "damaged packets", body: ffmpegDamagedPackets, want: true, runs: 1},
		{name: "missing decoder after 65 KiB of other errors", body: "head -c 66560 /dev/zero | tr '\\0' x >&2\n" + ffmpegMissingDecoder, want: false, runs: 1},
		{name: "unreadable file", body: "echo 'Input/output error' >&2\nexit 1\n", want: true, runs: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			ffmpeg, calls := standInFFmpeg(t, test.body)
			file := writeProbeFile(t, "audio")
			for range 2 {
				if got := AudioTrackDecodes(context.Background(), ffmpeg, file, 0, 3600, 0); got != test.want {
					t.Fatalf("decodes = %v, want %v", got, test.want)
				}
			}
			if got := len(calls()); got != test.runs {
				t.Fatalf("FFmpeg ran %d times, want %d", got, test.runs)
			}
		})
	}
}

// Plans need no playback session, so many at once could keep every core and the
// disk busy. One that gets no turn goes ahead without an answer.
func TestAudioTrackDecodesWaitsItsTurn(t *testing.T) {
	ffmpeg, _ := standInFFmpeg(t, ffmpegMissingDecoder)
	file := writeProbeFile(t, "audio")
	slots := audioDecodeProbeSlots
	defer func() { audioDecodeProbeSlots = slots }()
	synctest.Test(t, func(t *testing.T) {
		audioDecodeProbeSlots = make(chan struct{}, 1)
		audioDecodeProbeSlots <- struct{}{}
		started := time.Now()

		if !AudioTrackDecodes(t.Context(), ffmpeg, file, 0, 3600, 0) {
			t.Error("a probe ran without a free slot")
		}
		if waited := time.Since(started); waited != audioDecodeProbeTimeout {
			t.Errorf("the plan waited for %v, want %v", waited, audioDecodeProbeTimeout)
		}
		<-audioDecodeProbeSlots
		if AudioTrackDecodes(t.Context(), ffmpeg, file, 0, 3600, 0) {
			t.Error("no probe ran with a free slot")
		}
		if len(audioDecodeProbeSlots) != 0 {
			t.Error("the probe kept its slot")
		}
	})
}

// The pipe can hand over FFmpeg's message in two reads.
func TestTextSearcherFindsTextSplitBetweenWrites(t *testing.T) {
	const message = "Not yet implemented in FFmpeg"
	for split := 1; split < len(message); split++ {
		searcher := &textSearcher{text: ffmpegNotImplemented}
		for _, part := range []string{strings.Repeat("x", 65<<10), message[:split], message[split:]} {
			if n, err := searcher.Write([]byte(part)); n != len(part) || err != nil {
				t.Fatalf("Write = %d, %v", n, err)
			}
		}
		if !searcher.found {
			t.Fatalf("missed the message split after %d bytes", split)
		}
	}
}

func TestAudioTrackDecodesSamplesTheMiddleOfTheTrackItNames(t *testing.T) {
	// Only track 0 lacks a decoder.
	ffmpeg, calls := standInFFmpeg(t, "case \"$*\" in *0:a:0*) "+strings.TrimSpace(ffmpegMissingDecoder)+";; esac\n")
	file := writeProbeFile(t, "audio")
	for index, want := range []bool{false, true} {
		if got := AudioTrackDecodes(context.Background(), ffmpeg, file, index, 20, 0); got != want {
			t.Fatalf("track %d decodes = %v, want %v", index, got, want)
		}
	}
	// A 20-second track is checked to its end.
	if got := calls()[1]; !strings.Contains(got, file+" -ss 10.000 -t 10 ") || !strings.HasSuffix(got, " -map 0:a:1 -map 1:a:1 -f null -") {
		t.Fatalf("arguments = %q, want a second sample from 10 s of track 1", got)
	}
}

// A pass says nothing about a part it did not sample; a failure rules out the
// track wherever playback starts.
func TestAudioTrackDecodesKeepsAPassToItsSamples(t *testing.T) {
	type check struct {
		duration, start float64
		want            bool
	}
	for _, test := range []struct {
		name   string
		broken string
		checks []check
	}{
		{name: "duration learned later", broken: "10.000", checks: []check{{0, 0, true}, {20, 0, false}, {0, 0, false}}},
		{name: "resume in an unsupported part", broken: "53.000", checks: []check{{60, 0, true}, {60, 53.7, false}, {60, 0, false}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ffmpeg, _ := standInFFmpeg(t, "case \"$*\" in *'-ss "+test.broken+" '*) "+strings.TrimSpace(ffmpegMissingDecoder)+";; esac\n")
			file := writeProbeFile(t, "audio")
			for _, check := range test.checks {
				if got := AudioTrackDecodes(context.Background(), ffmpeg, file, 0, check.duration, check.start); got != check.want {
					t.Fatalf("decodes with duration %v from %v = %v, want %v", check.duration, check.start, got, check.want)
				}
			}
		})
	}
}

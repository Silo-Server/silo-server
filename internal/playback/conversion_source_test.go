package playback

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// FFmpeg keeps reading the file it opened when another one takes its place, so
// what it reports says nothing about the new file, even one that a copy tool
// gave the old one's size and modification time.
func TestConversionDoesNotBlameAReplacedFile(t *testing.T) {
	ffmpeg, _ := standInConverter(t, "until [ -e replaced.ts ]; do sleep 0.01; done\n"+ffmpegMissingAACDecoder+"exec sleep 60\n")
	source, replacement := writeProbeFile(t, "xHE-AAC"), writeProbeFile(t, "xHE-AAC")
	info, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(replacement, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	s := startStandInHLS(t, ffmpeg, 0, source)
	if err := os.Rename(replacement, source); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Opts().OutputDir, "replaced.ts"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := awaitExit(t, s); !errors.Is(err, errAudioUndecodable) {
		t.Errorf("the run ended with %v, want %v", err, errAudioUndecodable)
	}

	if !AudioTrackDecodes(t.Context(), ffmpeg, source, 0, 60, 0) {
		t.Error("the replacement is refused for what FFmpeg found in the old file")
	}
}

// A folder that cannot be read for a moment says nothing about the file in it.
func TestConversionDoesNotTakeAnUnreadableFileForAReplacedOne(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read any folder")
	}
	ffmpeg, _ := standInConverter(t, "until [ -e locked.ts ]; do sleep 0.01; done\n"+ffmpegMissingAACDecoder+"sleep 0.2\n")
	source := writeProbeFile(t, "LC")
	s := startStandInHLS(t, ffmpeg, 0, source)
	if err := os.Chmod(filepath.Dir(source), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(source), 0o700) })
	if err := os.WriteFile(filepath.Join(s.Opts().OutputDir, "locked.ts"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := awaitExit(t, s); err != nil {
		t.Errorf("the run ended with %v", err)
	}
}

// How an ask that was cut short ends tells nothing about its file. Counted as a
// try, it can be the file's last, and its unsupported audio is served. So a file
// is asked only if its whole time is left, and not charged when the lookup ends.
func TestJoinedConversionGivesEachFileItsWholeTime(t *testing.T) {
	for _, test := range []struct {
		name  string
		files []string // the last one is checked
		// slow is set if short asks of all files timed out before, and long if
		// they can now be asked for longer.
		slow, long bool
		want       decoderAnswer
		cutOff     bool // cancel while the last file is being probed
	}{
		{name: "long ask after another", files: []string{"slow", "slow"}, slow: true, long: true, want: audioSlow},
		{name: "short ask after many", files: []string{"hangs", "hangs", "hangs", "hangs", "LC"}, want: audioUnanswered},
		{name: "short ask cut off", files: []string{"LC", "hangs"}, want: audioUnanswered, cutOff: true},
		{name: "long ask cut off", files: []string{"LC", "hangs"}, slow: true, long: true, want: audioUnanswered, cutOff: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ffmpeg, _ := standInConverter(t, "")
			writeProbeScript(t, ffmpeg, ": >\"$input.asked\"\ngrep -q hangs \"$input\" && exec sleep 60\ngrep -q slow \"$input\" && sleep 1.2\n")
			opts := standInHLSOpts(t, ffmpeg, 54)
			for i, contents := range test.files {
				file := AudiobookFile{Path: writeProbeFile(t, contents), Duration: 1}
				if i == 0 || i == len(test.files)-1 {
					file.Duration = 60
				}
				opts.AudiobookFiles = append(opts.AudiobookFiles, file)
			}
			source := transcodeConversionSource(t.Context(), opts)
			now := time.Now()
			for i := range source.files {
				if test.cutOff && i == 0 {
					// The first file is known ordinary AAC. Probing it could
					// use up the time to start the one we intend to cancel.
					source.files[i].profiled, source.files[i].opened = true, true
				} else if test.slow {
					source.files[i].slow, source.files[i].failed, source.files[i].failures = true, now, audioLookupTries-1
				}
			}
			file := &source.files[len(source.files)-1]
			before := *file
			lookup := decoderLookup{messages: decoderMessages{first: now, last: now}, retry: now.Add(-time.Second), long: test.long}
			var answer decoderAnswer
			if test.cutOff {
				answer = cancelDuringProbe(t, source, lookup, file.path)
			} else {
				_, answer = source.confirmUndecodable(t.Context(), lookup)
				if _, err := os.Stat(file.path + ".asked"); !os.IsNotExist(err) {
					t.Errorf("expected no probe of the last file, stat returned %v", err)
				}
			}
			if answer != test.want {
				t.Errorf("the lookup answers %v, want %v", answer, test.want)
			}
			if file.failures != before.failures || file.slow != before.slow || !file.failed.Equal(before.failed) {
				t.Errorf("the last file has %d failures, slow %v, last at %v, want %d, %v, %v", file.failures, file.slow, file.failed, before.failures, before.slow, before.failed)
			}
		})
	}
}

// Cancel only once the stand-in ffprobe is reading the target file.
func cancelDuringProbe(t *testing.T, source *conversionSource, lookup decoderLookup, path string) decoderAnswer {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan decoderAnswer, 1)
	go func() {
		_, answer := source.confirmUndecodable(ctx, lookup)
		result <- answer
	}()
	deadline := time.After(20 * time.Second)
	for {
		if _, err := os.Stat(path + ".asked"); err == nil {
			break
		}
		select {
		case <-deadline:
			t.Fatal("the last probe did not start")
		case <-result:
			t.Fatal("the lookup ended before cancellation")
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	select {
	case answer := <-result:
		return answer
	case <-deadline:
		t.Fatal("the lookup did not stop after cancellation")
		return audioUnanswered
	}
}

// A file known to be slow can use up a lookup, so it waits while another one that
// failed fast has a try left, also in a lookup that may take long.
func TestJoinedConversionPutsOffASlowFile(t *testing.T) {
	for _, long := range []bool{false, true} {
		t.Run(fmt.Sprintf("long=%v", long), func(t *testing.T) {
			ffmpeg, _ := standInConverter(t, "")
			writeProbeScript(t, ffmpeg, ": >\"$input.asked\"\nexit 1\n")
			slow, other := writeProbeFile(t, "LC"), writeProbeFile(t, "xHE-AAC")
			source := transcodeConversionSource(t.Context(), standInHLSOpts(t, ffmpeg, 54, slow, other))
			now := time.Now()
			source.files[0].slow, source.files[0].failed = true, now
			source.files[1].failed = now.Add(time.Millisecond)

			_, answer := source.confirmUndecodable(t.Context(), decoderLookup{messages: decoderMessages{first: now, last: now}, retry: now.Add(-time.Second), long: long})

			if answer != audioUnanswered {
				t.Errorf("the lookup answers %v, want %v", answer, audioUnanswered)
			}
			if _, err := os.Stat(other + ".asked"); err != nil {
				t.Errorf("the other file was not asked: %v", err)
			}
			if _, err := os.Stat(slow + ".asked"); err == nil {
				t.Error("the slow file was asked first")
			}
		})
	}
}

// A file of a joined book can be replaced after a message about the file before
// it had it checked. What the check found then says nothing about what FFmpeg
// reads. Once FFmpeg has opened the file the run starts in, that one can be
// replaced. A run that starts in the second file opens the first before it.
func TestJoinedConversionDoesNotTrustAReplacedFile(t *testing.T) {
	for _, test := range []struct {
		name   string
		files  [2]string
		number int     // of the file replaced by one with xHE-AAC
		seek   float64 // where the run starts, in seconds
		wrote  string  // what FFmpeg does before the first message
		want   error
	}{
		{name: "found to decode", files: [2]string{"LC", "xHE-AAC"}, number: 1, seek: 54, want: errAudioUndecodable},
		{name: "found to be ordinary AAC", files: [2]string{"LC", "LC"}, number: 1, seek: 54, want: errAudioUndecodable},
		{name: "open already", files: [2]string{"LC", "LC"}, number: 0, seek: 54},
		{name: "starts there but not open yet", files: [2]string{"LC", "LC"}, number: 1, seek: 72, want: errAudioUndecodable},
		{name: "starts there and open already", files: [2]string{"LC", "LC"}, number: 1, seek: 72, wrote: "echo good >seg_00012.ts\nsleep 0.1\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ffmpeg, _ := standInConverter(t, test.wrote+ffmpegMissingAACDecoder+"until [ -e replaced.ts ]; do sleep 0.01; done\n"+ffmpegMissingAACDecoder)
			writeProbeScript(t, ffmpeg, ": >\"$input.asked\"\n")
			files := []string{writeProbeFile(t, test.files[0]), writeProbeFile(t, test.files[1])}
			replacement := writeProbeFile(t, "xHE-AAC")
			s := startStandInHLS(t, ffmpeg, test.seek, files...)
			asked := func() bool { _, err := os.Stat(files[1] + ".asked"); return err == nil }
			for deadline := time.Now().Add(20 * time.Second); !asked() || unchecked(s.currentAudioGuard()); {
				if time.Now().After(deadline) {
					t.Fatal("the first message was not checked")
				}
				time.Sleep(5 * time.Millisecond) //nolint:forbidigo // Polls observable state: the check runs in processes of its own.
			}
			if err := os.Rename(replacement, files[test.number]); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(s.Opts().OutputDir, "replaced.ts"), nil, 0o600); err != nil {
				t.Fatal(err)
			}

			if err := awaitExit(t, s); !errors.Is(err, test.want) {
				t.Errorf("the run ended with %v, want %v", err, test.want)
			}
		})
	}
}

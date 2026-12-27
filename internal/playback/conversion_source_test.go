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

// A file on a disk that hangs uses up a lookup. The next ones must still get to
// the file after it, also if that one gives no answer at first.
func TestJoinedConversionAsksAHangingFileLast(t *testing.T) {
	for _, test := range []struct {
		name     string
		failures int // of the second file before it answers
	}{{name: "next file answers"}, {name: "next file fails once", failures: 1}} {
		t.Run(test.name, func(t *testing.T) {
			ffmpeg, _ := standInConverter(t, "")
			writeProbeScript(t, ffmpeg, fmt.Sprintf("if grep -q hangs \"$input\"; then : >\"$input.asked\"; exec sleep 60; fi\necho >>\"$input.tries\"\n[ $(wc -l <\"$input.tries\") -gt %d ] || exit 1\n", test.failures))
			failSample(t, ffmpeg, 0, 6)
			hangs := writeProbeFile(t, "hangs")
			source := transcodeConversionSource(t.Context(), standInHLSOpts(t, ffmpeg, 54, hangs, writeProbeFile(t, "xHE-AAC")))
			now := time.Now()
			lookup := func() (answer decoderAnswer) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				ended := make(chan struct{})
				go func() {
					defer close(ended)
					// Asks every file again, as after a pause.
					_, answer = source.confirmUndecodable(ctx, decoderLookup{messages: decoderMessages{first: now, last: now}, retry: time.Now()})
				}()
				for {
					select {
					case <-ended:
						return answer
					case <-time.After(5 * time.Millisecond):
						if os.Remove(hangs+".asked") == nil {
							cancel() // stands in for the timeout
						}
					}
				}
			}

			for range 1 + test.failures {
				if answer := lookup(); answer != audioUnanswered {
					t.Fatalf("an early lookup answers %v, want %v", answer, audioUnanswered)
				}
			}
			if answer := lookup(); answer != audioUndecodable {
				t.Errorf("the next lookup answers %v, want %v", answer, audioUndecodable)
			}
		})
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

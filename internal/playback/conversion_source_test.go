package playback

import (
	"context"
	"errors"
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

// A file on a disk that hangs uses up a lookup. The next one must still get to
// the files after it.
func TestJoinedConversionAsksAHangingFileLast(t *testing.T) {
	ffmpeg, _ := standInConverter(t, "")
	writeProbeScript(t, ffmpeg, "if grep -q hangs \"$input\"; then : >\"$input.asked\"; exec sleep 60; fi\n")
	failSample(t, ffmpeg, 0, 6)
	hangs := writeProbeFile(t, "hangs")
	source := transcodeConversionSource(t.Context(), standInHLSOpts(t, ffmpeg, 54, hangs, writeProbeFile(t, "xHE-AAC")))
	now := time.Now()
	lookup := func() (undecodable, answered bool) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			_, undecodable, answered = source.confirmUndecodable(ctx, decoderMessages{first: now, last: now})
		}()
		for {
			select {
			case <-ended:
				return undecodable, answered
			case <-time.After(5 * time.Millisecond):
				if os.Remove(hangs+".asked") == nil {
					cancel() // stands in for the timeout
				}
			}
		}
	}

	if _, answered := lookup(); answered {
		t.Fatal("the file that hangs has an answer")
	}
	if undecodable, _ := lookup(); !undecodable {
		t.Error("the second lookup did not check the next file")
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

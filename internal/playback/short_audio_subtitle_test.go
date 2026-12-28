package playback

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

func TestShortAudioInheritedSubtitleLaunch(t *testing.T) {
	if !audioSourceFD() {
		t.Skip("requires Linux procfs")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ffmpeg, _ := realFFmpeg(t)
	opts := burnInTestOpts(t, ffmpeg, relayedTestSource(t, ffmpeg))
	opts.TotalDuration, opts.SegmentDuration = 12, 2
	opts.Reconstructed, opts.StartSegmentNumber, opts.SeekSeconds = true, 1, 2
	writeRecoverySegmentFile(t, opts.OutputDir, "seg_00000.ts", "earlier")
	replacement := replacementSubtitleMovie(ctx, t, opts)
	swapped := false
	opts.FFmpegLogSink = swapAtLaunch{NewSlogFFmpegLogSink(nil, ""), "ffmpeg process starting", func() {
		if err := os.Rename(replacement, opts.InputPath); err != nil {
			t.Fatal(err)
		}
		swapped = true
	}}
	stat := currentAudioRevision
	first := true
	currentAudioRevision = func(ctx context.Context, path string) (string, error) {
		if first {
			first = false
			return "", context.DeadlineExceeded
		}
		return stat(ctx, path)
	}
	s, err := StartTranscode(ctx, opts)
	currentAudioRevision = stat
	if s != nil {
		defer func() { _ = s.CloseProcess() }()
		checkStagedLine(t, s, "Replacement line")
	}
	if !swapped || !errors.Is(err, errAudioSourceChanged) {
		t.Fatalf("expected source change after staging, swapped=%v, err=%v", swapped, err)
	}
	if data, err := os.ReadFile(filepath.Join(opts.OutputDir, "seg_00000.ts")); err != nil || string(data) != "earlier" {
		t.Fatalf("refusal lost earlier segment: %v", err)
	}
	opts.FFmpegLogSink = nil
	next, err := StartTranscode(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = next.Close() }()
	waitForRun(ctx, t, next)
	checkStagedLine(t, next, "Replacement line")
	if _, err := next.GetSegment("seg_00001.ts"); err != nil {
		t.Fatal(err)
	}
}

func TestShortAudioSubtitleSpans(t *testing.T) {
	if !audioSourceFD() {
		t.Skip("requires Linux procfs")
	}
	for _, test := range []struct {
		name, source string
		rebuild      bool
	}{
		{"seek", "timeout", false},
		{"rebuild", "timeout", true},
		{"busy rebuild", "busy", true},
		{"verified seek", "same", false},
		{"verified rebuild", "same", true},
		{"changed rebuild", "changed", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			checkSubtitleSpanSource(t, test.source, test.rebuild)
		})
	}
}

func checkSubtitleSpanSource(t *testing.T, source string, rebuild bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ffmpeg, probe := realFFmpeg(t)
	opts := burnInTestOpts(t, ffmpeg, relayedTestSource(t, ffmpeg))
	opts.TotalDuration, opts.SegmentDuration = 12, 2
	opts.SubtitleBurnIn, opts.SubtitleRendition = false, true
	dir := filepath.Dir(opts.InputPath)
	oldLine, newLine := "Second line", "Replacement line"
	var release func()
	switch source {
	case "timeout":
		stat := currentAudioRevision
		release = func() { currentAudioRevision = stat }
		currentAudioRevision = func(context.Context, string) (string, error) { return "", context.DeadlineExceeded }
	case "busy":
		// The path has the same revision on both starts, but the first
		// encoder opened a different movie between the two checks.
		if err := os.Mkdir(dir+".other", 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(replacementSubtitleMovie(ctx, t, opts), filepath.Join(dir+".other", filepath.Base(opts.InputPath))); err != nil {
			t.Fatal(err)
		}
		opts.FFmpegPath = unboundEncoder(t, ffmpeg, probe, dir, true)
		oldLine, newLine = newLine, oldLine
		release = occupyAudioOpens(t)
	}
	s, err := StartTranscode(ctx, opts)
	if release != nil {
		release()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.CloseProcess() }()
	waitForRun(ctx, t, s)
	checkRenditionLine(ctx, t, s, oldLine)
	if source == "busy" {
		restoreMovie(t, dir)
	} else if source != "same" {
		if err := os.Rename(replacementSubtitleMovie(ctx, t, opts), opts.InputPath); err != nil {
			t.Fatal(err)
		}
	}
	if rebuild {
		if err := s.CloseProcess(); err != nil {
			t.Fatal(err)
		}
		opts.Reconstructed, opts.StartSegmentNumber, opts.SeekSeconds = true, 3, 6
	}
	retry := func() (*TranscodeSession, error) {
		if rebuild {
			return StartReconstructTranscode(ctx, &AutoTranscodePipeline{base: opts}, TranscodeStartup{})
		}
		err := s.Restart(ctx, 6, 3)
		return s, err
	}
	if source != "same" {
		release := occupyAudioOpens(t)
		refused, err := retry()
		release()
		if refused != nil && refused != s {
			_ = refused.CloseProcess()
		}
		if !errors.Is(err, fspath.ErrOpensBusy) {
			t.Fatalf("expected a refused launch, got %v", err)
		}
		checkRenditionLine(ctx, t, s, oldLine)
	}
	next, err := retry()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = next.Close() }()
	waitForRun(ctx, t, next)
	if _, err := next.GetSegment("seg_00003.ts"); err != nil {
		t.Fatal(err)
	}
	if source == "same" {
		checkRenditionLine(ctx, t, next, oldLine)
		return
	}
	checkRenditionLine(ctx, t, next, "")
	if err := next.Restart(ctx, 0, 0); err != nil {
		t.Fatal(err)
	}
	waitForRun(ctx, t, next)
	checkRenditionLine(ctx, t, next, newLine)
}

func TestShortAudioSubtitleReadAcrossRebind(t *testing.T) {
	if !audioSourceFD() {
		t.Skip("requires Linux procfs")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	ffmpeg, probe := realFFmpeg(t)
	opts := burnInTestOpts(t, ffmpeg, relayedTestSource(t, ffmpeg))
	opts.TotalDuration, opts.SegmentDuration = 12, 2
	opts.SubtitleBurnIn, opts.SubtitleRendition = false, true
	replacement := replacementSubtitleMovie(ctx, t, opts)

	// Pause the first origin observation after the request has read the
	// cue file but before it can place those cues on the video timeline.
	bin := t.TempDir()
	opts.FFmpegPath = filepath.Join(bin, "ffmpeg")
	if err := os.Symlink(ffmpeg, opts.FFmpegPath); err != nil {
		t.Fatal(err)
	}
	started := filepath.Join(bin, "observing")
	t.Setenv("OBSERVING", started)
	t.Setenv("REAL_PROBE", probe)
	script := `#!/bin/sh
set -e
touch "$OBSERVING"
while test -f "$OBSERVING"; do sleep 0.01; done
exec "$REAL_PROBE" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "ffprobe"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	stat := currentAudioRevision
	currentAudioRevision = func(context.Context, string) (string, error) { return "", context.DeadlineExceeded }
	s, err := StartTranscode(ctx, opts)
	currentAudioRevision = stat
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	waitForRun(ctx, t, s)
	doc := make(chan []byte, 1)
	go func() {
		data, _ := s.SubtitleSegmentVTT(ctx, 1)
		doc <- data
	}()
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("no origin observation")
		case data := <-doc:
			t.Fatalf("request finished before the origin observation: %q", data)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := os.Rename(replacement, opts.InputPath); err != nil {
		t.Fatal(err)
	}
	if err := s.Restart(ctx, 6, 3); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(started); err != nil {
		t.Fatal(err)
	}
	select {
	case data := <-doc:
		if !bytes.HasPrefix(data, []byte("WEBVTT")) || bytes.Contains(data, []byte("-->")) {
			t.Fatalf("expected an empty document after a rebind, got %q", data)
		}
	case <-ctx.Done():
		t.Fatal("subtitle request did not finish")
	}
}

func checkRenditionLine(ctx context.Context, t *testing.T, s *TranscodeSession, want string) {
	t.Helper()
	doc, err := s.SubtitleSegmentVTT(ctx, 1)
	if err != nil || !bytes.HasPrefix(doc, []byte("WEBVTT")) || !bytes.Contains(doc, []byte(want)) ||
		want == "" && bytes.Contains(doc, []byte("-->")) {
		t.Fatalf("expected cue %q in segment 1, got %q, err=%v", want, doc, err)
	}
}

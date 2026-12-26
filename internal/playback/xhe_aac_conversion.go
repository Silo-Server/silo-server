package playback

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/procgroup"
)

// errAudioUndecodable reports a conversion stopped at a part of its xHE-AAC
// track that FFmpeg has no decoder for.
var errAudioUndecodable = errors.New("ffmpeg cannot decode part of the xHE-AAC audio")

const (
	// ffmpegAACDecoderLog marks the lines FFmpeg logs about packets its AAC
	// decoder rejected. Other lines can echo an input path.
	ffmpegAACDecoderLog = "[dec:aac @"
	// segmentClockLag is how far a file's modification time can trail
	// time.Now: the kernel stamps files from a clock it updates once a tick.
	segmentClockLag = 10 * time.Millisecond
)

// audioConversionGuard watches the stderr of an FFmpeg run that converts
// audio, and stops the run when its decoder lacks what part of an xHE-AAC
// track needs. AudioTrackDecodes samples a track, so a long one can still hold
// such a part. FFmpeg would replace it with damaged sound and exit 0.
type audioConversionGuard struct {
	ctx    context.Context //nolint:containedctx // the FFmpeg run's own lifetime; Write takes no context
	cmd    *exec.Cmd
	source *conversionSource

	// mu is held during the lookup, so failed waits for its answer.
	mu       sync.Mutex
	partial  []byte
	checked  bool
	failedAt time.Time
}

func (g *audioConversionGuard) Write(p []byte) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.checked {
		return len(p), nil
	}
	g.partial = append(g.partial, p...)
	for {
		line, rest, complete := bytes.Cut(g.partial, []byte("\n"))
		if !complete {
			return len(p), nil
		}
		g.partial = rest
		if !bytes.Contains(line, []byte(ffmpegAACDecoderLog)) || !bytes.Contains(bytes.ToLower(line), []byte(ffmpegNotImplemented)) {
			continue
		}
		g.checked, g.partial = true, nil
		seenAt := time.Now()
		if !g.source.confirmUndecodable(g.ctx) {
			return len(p), nil
		}
		g.failedAt = seenAt
		_ = killUnreapedFFmpeg(g.cmd)
		slog.WarnContext(g.ctx, "ffmpeg cannot decode part of this xHE-AAC track; stopped the conversion",
			"component", "playback", "input", fspath.RedactRelayed(g.source.files[0].path),
			"files", len(g.source.files), "audio_track", g.source.audioIndex)
		return len(p), nil
	}
}

// failed reports whether the guard stopped the run, and when FFmpeg reported
// the part it cannot decode. A nil guard never fails.
func (g *audioConversionGuard) failed() (time.Time, bool) {
	if g == nil {
		return time.Time{}, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.failedAt, !g.failedAt.IsZero()
}

// killUnreapedFFmpeg kills cmd's process group from the copy of its stderr. It
// reports false when FFmpeg had already ended.
func killUnreapedFFmpeg(cmd *exec.Cmd) bool {
	// Wait reaps FFmpeg before it finishes copying stderr, so a line can
	// arrive after FFmpeg exited on its own. Its group id may then belong to
	// another process, which procgroup.Kill must not signal. The process
	// handle knows whether it was reaped. The kill follows at once, so the
	// window between the check and the signal stays as short as it can be.
	if errors.Is(cmd.Process.Signal(syscall.Signal(0)), os.ErrProcessDone) {
		return false
	}
	// The whole group: a configured FFmpeg path may be a wrapper script whose
	// real FFmpeg would otherwise read on, outside the device allocator.
	return !errors.Is(procgroup.Kill(cmd), os.ErrProcessDone)
}

// currentAudioGuard returns the guard of the FFmpeg run in progress, if any.
func (s *TranscodeSession) currentAudioGuard() *audioConversionGuard {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stderrWriter == nil {
		return nil
	}
	return s.stderrWriter.audioGuard
}

// removeSegmentsSince deletes the segments FFmpeg finished at or after since,
// which can hold damaged sound. A request for one then fails like one FFmpeg
// never wrote. Earlier segments keep playing.
func (s *TranscodeSession) removeSegmentsSince(since time.Time) {
	entries, err := os.ReadDir(s.outputDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if _, err := ParseSegmentNumber(entry.Name()); err != nil {
			continue
		}
		if info, err := entry.Info(); err == nil && !info.ModTime().Before(since.Add(-segmentClockLag)) {
			_ = os.Remove(filepath.Join(s.outputDir, entry.Name()))
		}
	}
}

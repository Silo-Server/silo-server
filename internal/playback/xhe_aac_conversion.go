package playback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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

// errConversionRefused is an HLS conversion not started because an earlier one
// of the same source ended with errAudioUndecodable.
var errConversionRefused = fmt.Errorf("%w: %w", ErrTranscodeFailed, errAudioUndecodable)

const (
	// ffmpegAACDecoderLog marks the lines FFmpeg logs about packets its AAC
	// decoder rejected. Other lines can echo an input path.
	ffmpegAACDecoderLog = "[dec:aac @"
	// decoderMessageLag is how far a segment's modification time can trail
	// the moment Silo reads the message about audio in it: the message
	// crosses a pipe, and the kernel stamps files from a coarse clock.
	decoderMessageLag = 50 * time.Millisecond
)

// audioConversionGuard passes on the stderr of an FFmpeg run that converts
// audio, and stops the run when its decoder lacks what part of an xHE-AAC
// track needs. AudioTrackDecodes samples a track, so a long one can still hold
// such a part. FFmpeg would replace it with damaged sound and exit 0.
type audioConversionGuard struct {
	ctx    context.Context //nolint:containedctx // the FFmpeg run's own lifetime; Write takes no context
	cmd    *exec.Cmd
	source *conversionSource
	// next gets FFmpeg's whole stderr, whatever the guard makes of it.
	next io.Writer

	// Only Write uses these: an unfinished line, when the last write arrived,
	// and when next was done with it.
	partial        []byte
	readAt, idleAt time.Time

	mu sync.Mutex
	// lookup is closed once the run's first message about a missing decoder
	// has been checked. It is nil before that message.
	lookup chan struct{}
	// since is when FFmpeg reported a part it cannot decode. It is zero
	// before that, and again if the lookup finds ordinary AAC.
	since       time.Time
	undecodable bool
}

func (g *audioConversionGuard) Write(p []byte) (int, error) {
	now := time.Now()
	since := now
	if now.Sub(g.idleAt) < decoderMessageLag {
		// A slow log sink may have held up the last write until just now,
		// with these bytes waiting behind it.
		since = g.readAt
	}
	g.readAt = now
	g.watch(p, since)
	n, err := g.next.Write(p)
	g.idleAt = time.Now()
	return n, err
}

// watch looks for the message about a missing decoder in p, which FFmpeg wrote
// at since or later. One lookup settles the run, so only the first counts.
func (g *audioConversionGuard) watch(p []byte, since time.Time) {
	if g.lookup != nil { // set below only, so no lock
		return
	}
	g.partial = append(g.partial, p...)
	for {
		line, rest, complete := bytes.Cut(g.partial, []byte("\n"))
		if !complete {
			return
		}
		g.partial = rest
		if bytes.Contains(line, []byte(ffmpegAACDecoderLog)) && bytes.Contains(bytes.ToLower(line), []byte(ffmpegNotImplemented)) {
			g.partial = nil
			g.mu.Lock()
			g.since, g.lookup = since, make(chan struct{})
			g.mu.Unlock()
			// Not here: Wait gives up on a copy of stderr that takes long.
			go g.confirm()
			return
		}
	}
}

// confirm checks the message against the source, and stops the run if its
// audio cannot be decoded.
func (g *audioConversionGuard) confirm() {
	// A seek or a stop can end the run first. The verdict still decides which
	// segments stay and whether another run may start.
	undecodable := g.source.confirmUndecodable(context.WithoutCancel(g.ctx))
	g.mu.Lock()
	g.undecodable = undecodable
	if !undecodable {
		g.since = time.Time{}
	}
	close(g.lookup)
	g.mu.Unlock()
	if !undecodable {
		return
	}
	_ = killUnreapedFFmpeg(g.cmd)
	slog.WarnContext(g.ctx, "ffmpeg cannot decode part of this xHE-AAC track; stopped the conversion",
		"component", "playback", "input", fspath.RedactRelayed(g.source.files[0].path),
		"files", len(g.source.files), "audio_track", g.source.audioIndex)
}

// failed reports whether FFmpeg cannot decode the audio, waiting for a lookup
// under way. A nil guard never fails.
func (g *audioConversionGuard) failed() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	lookup := g.lookup
	g.mu.Unlock()
	if lookup == nil {
		return false
	}
	<-lookup
	return g.undecodable // final once lookup is closed
}

// suspected reports whether FFmpeg logged a missing decoder and the lookup has
// not found that harmless. It does not wait for the lookup.
func (g *audioConversionGuard) suspected() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.since.IsZero()
}

// withholds reports whether a segment finished at modTime can hold damaged
// sound. While the lookup runs, that is every one since the message.
func (g *audioConversionGuard) withholds(modTime time.Time) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.since.IsZero() && !modTime.Before(g.since.Add(-decoderMessageLag))
}

// killUnreapedFFmpeg kills cmd's process group on something its stderr said.
// It reports false when FFmpeg had already ended.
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
	return s.currentAudioGuardLocked()
}

// currentAudioGuardLocked is currentAudioGuard for a caller that holds s.mu. A
// run keeps its guard until its monitor has deleted what the guard withholds.
func (s *TranscodeSession) currentAudioGuardLocked() *audioConversionGuard {
	if s.stderrWriter == nil {
		return nil
	}
	return s.stderrWriter.audioGuard
}

// removeWithheldSegments deletes the segments that can hold damaged sound. A
// request for one then fails like one FFmpeg never wrote. Earlier segments
// keep playing.
func (s *TranscodeSession) removeWithheldSegments(guard *audioConversionGuard) {
	entries, err := os.ReadDir(s.outputDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if _, err := ParseSegmentNumber(entry.Name()); err != nil {
			continue
		}
		if info, err := entry.Info(); err == nil && guard.withholds(info.ModTime()) {
			_ = os.Remove(filepath.Join(s.outputDir, entry.Name()))
		}
	}
}

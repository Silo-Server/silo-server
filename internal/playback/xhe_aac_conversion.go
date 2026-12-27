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
	"slices"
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
	// ffmpegRepeatedLog is what FFmpeg prints for repeats of its last line,
	// once another line follows.
	ffmpegRepeatedLog = "    Last message repeated "
	// decoderMessageLag is how far a segment's modification time can trail
	// the moment Silo reads the message about audio in it: the message
	// crosses a pipe, and the kernel stamps files from a coarse clock.
	decoderMessageLag = 50 * time.Millisecond
	// audioLookupTries is how many of a run's lookups may fail, for example on
	// a hung mount. Each holds back segments for up to audioProfileProbeTimeout.
	audioLookupTries = 2
)

// audioConversionGuard passes on the stderr of an FFmpeg run that converts
// audio, and stops the run when its decoder lacks what part of an xHE-AAC
// track needs. AudioTrackDecodes samples a track, so a long one can still hold
// such a part. FFmpeg would replace it with damaged sound and exit 0.
type audioConversionGuard struct {
	ctx    context.Context //nolint:containedctx // the FFmpeg run's own lifetime; Write takes no context
	cmd    *exec.Cmd
	source *conversionSource
	// next gets FFmpeg's whole stderr, whatever the guard makes of it. It must
	// not block, or the message about a missing decoder waits behind it while
	// FFmpeg finishes segments.
	next io.Writer
	// partial is an unfinished line, and reported whether the last finished one
	// is about a missing decoder. Only Write uses them.
	partial  []byte
	reported bool

	mu sync.Mutex
	// messages are when FFmpeg reported a missing decoder. One lookup at a
	// time checks the first and drops it if it is harmless: a joined book can
	// have a damaged packet in one file and an unsupported part in a later one.
	messages []time.Time
	// lookup is closed once messages are all checked, and nil while there are
	// none.
	lookup chan struct{}
	// unanswered counts lookups that failed, and ends them at
	// audioLookupTries.
	unanswered int
	// undecodable is final. messages then starts with the one that proved it.
	undecodable bool
}

func (g *audioConversionGuard) Write(p []byte) (int, error) {
	g.watch(p)
	return g.next.Write(p)
}

// watch looks for messages about a missing decoder in p.
func (g *audioConversionGuard) watch(p []byte) {
	now := time.Now()
	g.partial = append(g.partial, p...)
	for {
		line, rest, complete := bytes.Cut(g.partial, []byte("\n"))
		if !complete {
			// The message is far shorter than this.
			if excess := len(g.partial) - stderrTailMaxBytes; excess > 0 {
				g.partial = append(g.partial[:0], g.partial[excess:]...)
			}
			return
		}
		g.partial = rest
		if !bytes.Contains(line, []byte(ffmpegRepeatedLog)) {
			g.reported = bytes.Contains(line, []byte(ffmpegAACDecoderLog)) && bytes.Contains(bytes.ToLower(line), []byte(ffmpegNotImplemented))
		}
		if g.reported {
			g.suspect(now)
		}
	}
}

// suspect queues a message read at now for a lookup.
func (g *audioConversionGuard) suspect(now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.undecodable || g.unanswered >= audioLookupTries {
		return
	}
	// FFmpeg can log every packet. One waiting message stands for those right
	// after it, but not the message under lookup, whose answer may be out.
	if last := len(g.messages) - 1; last > 0 && now.Sub(g.messages[last]) < decoderMessageLag {
		return
	}
	g.messages = append(g.messages, now)
	if g.lookup == nil {
		g.lookup = make(chan struct{})
		// Not here: Wait gives up on a copy of stderr that takes long.
		go g.confirm()
	}
}

// confirm checks the messages against the source, and stops the run if its
// audio cannot be decoded.
func (g *audioConversionGuard) confirm() {
	// A seek or a stop can end the run first. The verdict still decides which
	// segments stay and whether another run may start.
	ctx := context.WithoutCancel(g.ctx)
	for {
		g.mu.Lock()
		since := g.messages[0]
		g.mu.Unlock()
		undecodable, answered := g.source.confirmUndecodable(ctx, since)
		if undecodable {
			break
		}
		if g.harmless(answered) {
			return
		}
	}
	g.mu.Lock()
	g.undecodable = true
	close(g.lookup)
	g.mu.Unlock()
	_ = killUnreapedFFmpeg(g.cmd)
	slog.WarnContext(g.ctx, "ffmpeg cannot decode part of this xHE-AAC track; stopped the conversion",
		"component", "playback", "input", fspath.RedactRelayed(g.source.files[0].path),
		"files", len(g.source.files), "audio_track", g.source.audioIndex)
}

// harmless drops the message just checked and reports whether it was the last.
// A lookup without an answer lets the audio through, like AudioTrackDecodes,
// and the next message gets another one.
func (g *audioConversionGuard) harmless(answered bool) (last bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.messages = g.messages[1:]
	if !answered {
		g.unanswered++
	}
	if g.unanswered >= audioLookupTries {
		g.messages = nil
	}
	if len(g.messages) > 0 {
		return false
	}
	close(g.lookup)
	g.lookup = nil
	return true
}

// failed reports whether FFmpeg cannot decode the audio, waiting for lookups
// under way. A nil guard never fails.
func (g *audioConversionGuard) failed() bool {
	if g == nil {
		return false
	}
	for {
		g.mu.Lock()
		lookup, undecodable := g.lookup, g.undecodable
		g.mu.Unlock()
		if undecodable || lookup == nil {
			return undecodable
		}
		<-lookup
	}
}

// suspected reports whether FFmpeg logged a missing decoder and no lookup has
// found that harmless. It does not wait for one.
func (g *audioConversionGuard) suspected() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.messages) > 0
}

// withholds reports whether a segment finished at modTime can hold damaged
// sound. While a lookup runs, that is every one since the message it checks.
func (g *audioConversionGuard) withholds(modTime time.Time) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.messages) > 0 && !modTime.Before(g.messages[0].Add(-decoderMessageLag))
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

// segmentTimes is a span of segment modification times, both ends included.
type segmentTimes struct{ from, to time.Time }

func (t segmentTimes) contain(modTime time.Time) bool {
	return !modTime.Before(t.from) && !modTime.After(t.to)
}

// withholdsLocked reports whether a segment finished at modTime can hold
// damaged sound, from this run or a failed one before it. The caller holds s.mu.
func (s *TranscodeSession) withholdsLocked(modTime time.Time) bool {
	return s.currentAudioGuardLocked().withholds(modTime) || s.leftDamagedLocked(modTime)
}

// leftDamaged reports whether a segment finished at modTime is one a failed run
// left behind. Only another run can replace it.
func (s *TranscodeSession) leftDamaged(modTime time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.leftDamagedLocked(modTime)
}

func (s *TranscodeSession) leftDamagedLocked(modTime time.Time) bool {
	return slices.ContainsFunc(s.damaged, func(times segmentTimes) bool { return times.contain(modTime) })
}

// removeWithheldSegments deletes the segments that can hold damaged sound,
// after a failed run that exited at exitedAt. A request for one then fails like
// one FFmpeg never wrote. Earlier segments keep playing. If one cannot be
// deleted, the session goes on refusing what the run wrote since the failure,
// but not a segment a later run writes in its place.
func (s *TranscodeSession) removeWithheldSegments(guard *audioConversionGuard, exitedAt time.Time) {
	if err := s.deleteWithheldSegments(guard); err != nil {
		s.mu.Lock()
		s.damaged = append(s.damaged, segmentTimes{from: guard.messages[0].Add(-decoderMessageLag), to: exitedAt}) // final once the guard failed
		s.mu.Unlock()
		slog.WarnContext(guard.ctx, "could not delete the segments after undecodable audio; they stay blocked",
			"component", "playback", "error", err)
	}
}

func (s *TranscodeSession) deleteWithheldSegments(guard *audioConversionGuard) error {
	entries, err := os.ReadDir(s.outputDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	errs := []error{err}
	for _, entry := range entries {
		if _, err := ParseSegmentNumber(entry.Name()); err != nil {
			continue
		}
		info, err := entry.Info()
		if err == nil && guard.withholds(info.ModTime()) {
			err = os.Remove(filepath.Join(s.outputDir, entry.Name()))
		}
		if !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

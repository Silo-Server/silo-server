package playback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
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
	// audioLookupTries is how many lookups in a row may fail, for example on a
	// hung mount, before the audio is let through. The lookups go on, one per
	// audioLookupPause, but hold nothing back until one has an answer.
	audioLookupTries = 2
	audioLookupPause = 10 * time.Second
	// audioHoldLimit is how long after a message its lookups can hold back
	// audio, and how long they can go on after the run.
	audioHoldLimit = audioLookupTries * audioProfileProbeTimeout
	// maxDecoderMessageBatches bounds the lookups that can queue up.
	maxDecoderMessageBatches = 8
)

// decoderMessages are when the first and the last of some messages about a
// missing decoder were read. One lookup checks them together: FFmpeg can log
// every packet of a file.
type decoderMessages struct{ first, last time.Time }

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
	// partial is an unfinished line. Only Write uses it.
	partial []byte

	mu sync.Mutex
	// messages are FFmpeg's reports of a missing decoder. check looks at the
	// first batch and drops it once found harmless: a joined book can have a
	// damaged packet in one file and an unsupported part in a later one.
	messages []decoderMessages
	// checking is closed when check returns, and nil while it does not run. It
	// runs as long as there are messages, and wake ends its pauses.
	checking chan struct{}
	wake     context.CancelFunc
	// settled is closed, and replaced, after each lookup.
	settled chan struct{}
	// unanswered counts lookups that failed since the last answer.
	unanswered int
	// finishBy is when check gives up, and zero while FFmpeg runs.
	finishBy time.Time
	// closed drops messages that arrive after the verdict.
	closed bool
	// undecodable is final. The first batch then starts where damaged sound can.
	undecodable bool
}

func (g *audioConversionGuard) Write(p []byte) (int, error) {
	g.watch(p)
	return g.next.Write(p)
}

// watch looks for messages about a missing decoder in p. "Last message
// repeated" is not one: FFmpeg prints it when another line follows or it exits,
// so it does not tell when the repeats were. A joined book, where that matters,
// runs with every message logged (buildAudiobookHLSArgs). For a single file the
// first message settles it.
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
		if bytes.Contains(line, []byte(ffmpegAACDecoderLog)) && bytes.Contains(bytes.ToLower(line), []byte(ffmpegNotImplemented)) {
			g.suspect(now)
		}
	}
}

// suspect queues a message read at now for a lookup.
func (g *audioConversionGuard) suspect(now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.undecodable || g.closed {
		return
	}
	// Join the last batch if it still waits, unless nothing was logged for a
	// while: the messages can then be about different files, and a batch that
	// fails costs the good segments between its messages.
	if waiting := g.messages[min(1, len(g.messages)):]; len(waiting) > 0 {
		batch := &waiting[len(waiting)-1]
		if now.Sub(batch.last) < decoderMessageLag || len(g.messages) == maxDecoderMessageBatches {
			batch.last = now
			return
		}
	}
	g.messages = append(g.messages, decoderMessages{first: now, last: now})
	if g.checking != nil {
		return
	}
	var ended context.Context
	ended, g.wake = context.WithCancel(g.ctx)
	g.checking = make(chan struct{})
	if g.settled == nil {
		g.settled = make(chan struct{})
	}
	// Not here: Wait gives up on a copy of stderr that takes long.
	go g.check(ended)
}

// check looks at the messages until none is left, and stops the run if its audio
// cannot be decoded. ended is done when the run is over.
func (g *audioConversionGuard) check(ended context.Context) {
	for {
		g.mu.Lock()
		batch, by := g.messages[0], time.Now().Add(audioProfileProbeTimeout)
		if !g.finishBy.IsZero() && g.finishBy.Before(by) {
			by = g.finishBy
		}
		g.mu.Unlock()
		// A seek or a stop can end the run first. The verdict still decides
		// which segments stay and whether another run may start.
		ctx, cancel := context.WithDeadline(context.WithoutCancel(g.ctx), by)
		since, undecodable, answered := g.source.confirmUndecodable(ctx, batch)
		cancel()
		pause, more := g.settle(ended, since, undecodable, answered)
		if undecodable {
			_ = killUnreapedFFmpeg(g.cmd)
			slog.WarnContext(g.ctx, "ffmpeg cannot decode part of this xHE-AAC track; stopped the conversion",
				"component", "playback", "input", fspath.RedactRelayed(g.source.files[0].path),
				"files", len(g.source.files), "audio_track", g.source.audioIndex)
		}
		if !more {
			return
		}
		select {
		case <-ended.Done():
		case <-time.After(pause):
		}
	}
}

// settle takes the outcome of a lookup, and returns how long to wait for the
// next, if there is one. A batch without an answer stays: FFmpeg may not log
// another message about the same audio. Once the run is over, it is dropped
// after audioLookupTries lookups, or after one more if those had failed before.
func (g *audioConversionGuard) settle(ended context.Context, since time.Time, undecodable, answered bool) (pause time.Duration, more bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	close(g.settled)
	g.settled = make(chan struct{})
	// While FFmpeg logs every packet of a damaged file, look at the output once
	// per decoderMessageLag, not without a pause.
	pause = time.Until(g.messages[0].first.Add(decoderMessageLag))
	switch {
	case undecodable:
		g.messages[0].first, g.undecodable = since, true
	case answered:
		g.messages, g.unanswered = g.messages[1:], 0
	default:
		if g.unanswered++; g.unanswered >= audioLookupTries {
			pause = audioLookupPause
		}
	}
	if ended.Err() != nil && g.finishBy.IsZero() {
		// Stopped, and its owner may not ask for a verdict.
		g.finishBy = time.Now().Add(audioHoldLimit)
	}
	gaveUp := !g.finishBy.IsZero() && (g.unanswered >= audioLookupTries || !time.Now().Before(g.finishBy))
	if len(g.messages) > 0 && !g.undecodable && !gaveUp {
		return pause, true
	}
	if !g.undecodable {
		g.messages = nil
	}
	g.wake()
	close(g.checking)
	g.checking = nil
	return 0, false
}

// verdict is failed for a run that has ended. It checks what is left at once,
// for up to audioHoldLimit, and no lookup outlasts it. A nil guard never fails.
func (g *audioConversionGuard) verdict() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.finishBy.IsZero() {
		g.finishBy = time.Now().Add(audioHoldLimit)
	}
	for g.checking != nil {
		checking := g.checking
		g.wake()
		g.mu.Unlock()
		<-checking
		g.mu.Lock()
	}
	g.closed = true
	return g.undecodable
}

// failed reports whether FFmpeg cannot decode the audio, waiting while that
// holds back audio. A nil guard never fails.
func (g *audioConversionGuard) failed() bool {
	for g != nil {
		g.mu.Lock()
		undecodable, hold, settled := g.undecodable, g.holdLocked(), g.settled
		g.mu.Unlock()
		if undecodable || hold <= 0 {
			return undecodable
		}
		select {
		case <-settled:
		case <-time.After(hold):
		}
	}
	return false
}

// holdLocked returns how much longer audio since the first message waits for
// its lookup, or no positive time if it does not. The caller holds g.mu.
func (g *audioConversionGuard) holdLocked() time.Duration {
	if g.checking == nil || g.unanswered >= audioLookupTries {
		return 0
	}
	return time.Until(g.messages[0].first.Add(audioHoldLimit))
}

// withholds reports whether a segment finished at modTime can hold damaged
// sound and has to wait. During a hold that is every one since the message
// being checked, so none waits for more than audioHoldLimit.
func (g *audioConversionGuard) withholds(modTime time.Time) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return (g.undecodable || g.holdLocked() > 0) && !modTime.Before(g.messages[0].first.Add(-decoderMessageLag))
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

// awaitsAudioCheck reports whether a segment is written but held back by the
// guard of the run in progress. It is let go or the run ends, both soon.
func (s *TranscodeSession) awaitsAudioCheck(name string) bool {
	guard := s.currentAudioGuard()
	if guard == nil {
		return false
	}
	if _, err := ParseSegmentNumber(name); err != nil {
		return false
	}
	info, err := os.Stat(filepath.Join(s.outputDir, name))
	return err == nil && info.Size() > 0 && guard.withholds(info.ModTime())
}

// damagedSegments are the segments of failed runs that could not be deleted.
type damagedSegments struct {
	// since blocks every segment finished from then on. It is zero unless the
	// last run failed and no other has started, so nothing else writes any.
	since time.Time
	// left are, by name, those still there when another run started. That run
	// can write the same names, even within one tick of the file clock, or on
	// an inode freed since, so a segment is one of them only if both match.
	left map[string]os.FileInfo
}

func (d damagedSegments) contain(segment os.FileInfo) bool {
	if !d.since.IsZero() && !segment.ModTime().Before(d.since) {
		return true
	}
	left := d.left[segment.Name()]
	return left != nil && os.SameFile(left, segment) && left.ModTime().Equal(segment.ModTime())
}

// withholdsLocked reports whether a segment can hold damaged sound, from this
// run or a failed one before it. The caller holds s.mu.
func (s *TranscodeSession) withholdsLocked(segment os.FileInfo) bool {
	return s.currentAudioGuardLocked().withholds(segment.ModTime()) || s.damaged.contain(segment)
}

// leftDamaged reports whether a segment is one a failed run left behind. Only
// another run can replace it.
func (s *TranscodeSession) leftDamaged(segment os.FileInfo) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.damaged.contain(segment)
}

// removeWithheldSegments deletes the segments that can hold damaged sound,
// after a failed run whose output is complete. A request for one then fails
// like one FFmpeg never wrote. Earlier segments keep playing. If one cannot be
// deleted, the session goes on refusing what the run wrote since the failure.
func (s *TranscodeSession) removeWithheldSegments(guard *audioConversionGuard) {
	since := guard.messages[0].first.Add(-decoderMessageLag) // final once the guard failed
	_, _, err := s.deleteSegmentsSince(since)
	if err == nil {
		return
	}
	s.mu.Lock()
	if s.damaged.since.IsZero() {
		s.damaged.since = since
	}
	s.mu.Unlock()
	slog.WarnContext(guard.ctx, "could not delete the segments after undecodable audio; they stay blocked",
		"component", "playback", "error", err)
}

// settleDamagedSegments tries again to delete what a failed run left, and tells
// what stays from what the next run writes. Call it between the two. If the
// directory cannot be read, the next run's segments are refused as well.
func (s *TranscodeSession) settleDamagedSegments() {
	s.mu.Lock()
	since := s.damaged.since
	s.mu.Unlock()
	if since.IsZero() {
		return
	}
	left, complete, _ := s.deleteSegmentsSince(since)
	if !complete {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.damaged.left == nil {
		s.damaged.left = left
	}
	maps.Copy(s.damaged.left, left)
	s.damaged.since = time.Time{}
}

// deleteSegmentsSince deletes the segments finished at since or later. left are
// those it could not delete, by name, and complete is false if there can be
// others.
func (s *TranscodeSession) deleteSegmentsSince(since time.Time) (left map[string]os.FileInfo, complete bool, err error) {
	left = make(map[string]os.FileInfo)
	entries, err := os.ReadDir(s.outputDir)
	if errors.Is(err, os.ErrNotExist) {
		return left, true, nil
	}
	complete = err == nil
	errs := []error{err}
	for _, entry := range entries {
		number, err := ParseSegmentNumber(entry.Name())
		if err != nil {
			continue
		}
		info, err := entry.Info()
		if err == nil {
			if info.ModTime().Before(since) {
				continue
			}
			if s.copyGroups != nil {
				s.copyGroups.discard(number)
			}
			err = os.Remove(filepath.Join(s.outputDir, entry.Name()))
		}
		if err == nil || errors.Is(err, os.ErrNotExist) {
			continue
		}
		errs = append(errs, err)
		if info == nil {
			complete = false
			continue
		}
		left[entry.Name()] = info
	}
	return left, complete, errors.Join(errs...)
}

// discard marks segment n as not assembled, whether or not its file is gone:
// the session refuses to serve it, and only another run can replace it.
func (a *copyGroupAssembler) discard(n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if n >= 0 && n < len(a.assembled) {
		a.assembled[n] = false
	}
}

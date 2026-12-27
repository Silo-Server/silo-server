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
	// hung mount, before the audio is let through. Each holds back segments for
	// up to audioProfileProbeTimeout.
	audioLookupTries = 2
	// audioLookupPause is how long the audio is then let through. After it, a
	// message gets one lookup again, so a mount that hangs on and off holds back
	// segments for no more than a third of the time.
	audioLookupPause = 2 * audioProfileProbeTimeout
	// maxDecoderMessageBatches bounds the lookups that can queue up, and with
	// them how long segments are held back.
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
	// messages are FFmpeg's reports of a missing decoder. One lookup at a time
	// checks the first batch and drops it if it is harmless: a joined book can
	// have a damaged packet in one file and an unsupported part in a later one.
	messages []decoderMessages
	// lookup is closed when the lookups under way end, and nil while there are
	// none. Messages can wait without one during a pause.
	lookup chan struct{}
	// unanswered counts lookups that failed since the last answer.
	unanswered int
	// pausedUntil is when a message gets a lookup again after audioLookupTries
	// of them failed.
	pausedUntil time.Time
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
	if g.undecodable {
		return
	}
	g.addLocked(now)
	if g.lookup == nil && !now.Before(g.pausedUntil) {
		g.checkLocked()
	}
}

// addLocked adds a message read at now to messages. The caller holds g.mu.
func (g *audioConversionGuard) addLocked(now time.Time) {
	waiting := g.messages
	if g.lookup != nil {
		waiting = waiting[1:]
	}
	// Join the last batch if it still waits, unless nothing was logged for a
	// while: the messages can then be about different files, and a batch that
	// fails costs the good segments between its messages.
	if len(waiting) > 0 {
		batch := &waiting[len(waiting)-1]
		if now.Sub(batch.last) < decoderMessageLag || len(g.messages) == maxDecoderMessageBatches {
			batch.last = now
			return
		}
	}
	g.messages = append(g.messages, decoderMessages{first: now, last: now})
}

// checkLocked starts the lookups for messages, which must not be empty. The
// caller holds g.mu.
func (g *audioConversionGuard) checkLocked() {
	g.lookup = make(chan struct{})
	// Not here: Wait gives up on a copy of stderr that takes long.
	go g.confirm()
}

// confirm checks the messages against the source, and stops the run if its
// audio cannot be decoded.
func (g *audioConversionGuard) confirm() {
	// A seek or a stop can end the run first. The verdict still decides which
	// segments stay and whether another run may start.
	ctx := context.WithoutCancel(g.ctx)
	var since time.Time
	for {
		g.mu.Lock()
		batch := g.messages[0]
		g.mu.Unlock()
		var undecodable, answered bool
		if since, undecodable, answered = g.source.confirmUndecodable(ctx, batch); undecodable {
			break
		}
		if g.settle(answered) {
			return
		}
		// While FFmpeg logs every packet of a damaged file, look at the output
		// once per decoderMessageLag, not without a pause.
		time.Sleep(time.Until(batch.first.Add(decoderMessageLag)))
	}
	g.mu.Lock()
	g.messages[0].first = since
	g.undecodable = true
	close(g.lookup)
	g.mu.Unlock()
	_ = killUnreapedFFmpeg(g.cmd)
	slog.WarnContext(g.ctx, "ffmpeg cannot decode part of this xHE-AAC track; stopped the conversion",
		"component", "playback", "input", fspath.RedactRelayed(g.source.files[0].path),
		"files", len(g.source.files), "audio_track", g.source.audioIndex)
}

// settle takes a lookup that did not fail the run, and reports whether the
// lookups end here. One without an answer is tried again, since FFmpeg may not
// log another message. After audioLookupTries of them its batch is dropped and
// the audio is let through for a while, like AudioTrackDecodes does.
func (g *audioConversionGuard) settle(answered bool) (end bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if answered {
		g.unanswered = 0
	} else if g.unanswered++; g.unanswered < audioLookupTries {
		return false
	}
	g.messages = g.messages[1:]
	if answered && len(g.messages) > 0 {
		return false
	}
	if !answered {
		g.pausedUntil = time.Now().Add(audioLookupPause)
		time.AfterFunc(audioLookupPause, g.resume)
	}
	close(g.lookup)
	g.lookup = nil
	return true
}

// resume checks the messages read during a pause once it is over. FFmpeg may log
// no other: the throttler can have stopped it.
func (g *audioConversionGuard) resume() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.lookup == nil && len(g.messages) > 0 {
		g.checkLocked()
	}
}

// verdict is failed for a run that has ended. It does not wait out a pause to
// check the messages from it, and lets them go if a lookup fails once more.
func (g *audioConversionGuard) verdict() bool {
	if g == nil || g.failed() {
		return g != nil
	}
	g.mu.Lock()
	if g.lookup == nil && len(g.messages) > 0 {
		g.checkLocked()
	}
	g.mu.Unlock()
	if g.failed() {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.lookup == nil {
		g.messages = nil
	}
	return false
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

// suspected reports whether FFmpeg logged a missing decoder that is being checked
// or was confirmed. It does not wait for a lookup.
func (g *audioConversionGuard) suspected() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.lookup != nil
}

// withholds reports whether a segment finished at modTime can hold damaged
// sound. While a lookup runs, that is every one since the message it checks,
// and during a pause none.
func (g *audioConversionGuard) withholds(modTime time.Time) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.lookup != nil && !modTime.Before(g.messages[0].first.Add(-decoderMessageLag))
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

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
	// decoderMessageLag is how far a segment's modification time can trail
	// the moment Silo reads the message about audio in it: the message
	// crosses a pipe, and the kernel stamps files from a coarse clock.
	decoderMessageLag = 50 * time.Millisecond
	// audioLookupTries is how often in a row a file may give no answer, for
	// example on a hung mount, before audio is let through. From then on it is
	// asked every audioLookupPause, which holds back nothing any more. Messages
	// that can be about another file as well still ask that one at once.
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

// decoderMessageBatch are messages that wait for an answer.
type decoderMessageBatch struct {
	decoderMessages
	// asked is when the last lookup for them began, and due when the next can.
	asked, due time.Time
	// letGo is set once audio no longer waits for their answer.
	letGo bool
	// answer is that of the last lookup.
	answer decoderAnswer
}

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
	// messages are FFmpeg's reports of a missing decoder, oldest first. check
	// drops a batch once found harmless: a joined book can have a damaged packet
	// in one file and an unsupported part in a later one.
	messages []*decoderMessageBatch
	// asking is the batch being looked up, and asked when the last lookup began.
	asking *decoderMessageBatch
	asked  time.Time
	// longEnded is when the last long lookup did.
	longEnded time.Time
	// checking is closed when check returns, and nil while it does not run. It
	// runs as long as there are messages, and wake ends its pauses.
	checking, wake chan struct{}
	// settled is closed, and replaced, after each lookup.
	settled chan struct{}
	// over is when the run ended, and zero while FFmpeg runs.
	over time.Time
	// closed drops messages that arrive after the verdict.
	closed bool
	// undecodable is final, and since is where damaged sound can then start.
	undecodable bool
	since       time.Time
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
	if waiting := len(g.messages); waiting > 0 {
		// Join the last batch if it still waits for its first answer, unless
		// nothing was logged for a while: the messages can then be about different
		// files, and a batch that fails costs the good segments between its
		// messages. One that was let go holds back nothing, but FFmpeg can have
		// gone on to another file. All messages of a single file get the same
		// answer.
		last := g.messages[waiting-1]
		if len(g.source.files) == 1 || last != g.asking && !last.letGo && now.Sub(last.last) < decoderMessageLag {
			last.last = now
			return
		}
		if waiting == maxDecoderMessageBatches {
			g.mergeLocked()
		}
	}
	g.messages = append(g.messages, &decoderMessageBatch{decoderMessages: decoderMessages{first: now, last: now}, due: now})
	if g.checking != nil {
		g.wakeLocked() // not to wait behind messages without an answer
		return
	}
	g.checking = make(chan struct{})
	if g.settled == nil {
		g.settled, g.wake = make(chan struct{}), make(chan struct{}, 1)
	}
	// Not here: Wait gives up on a copy of stderr that takes long.
	go g.check()
}

// mergeLocked makes one batch of the two oldest that were let go, or else of the
// two oldest that were not. Audio that was let go is not held back again. The
// caller holds g.mu, and the queue is full.
func (g *audioConversionGuard) mergeLocked() {
	for _, letGo := range []bool{true, false} {
		var older *decoderMessageBatch
		for i, batch := range g.messages {
			switch {
			case batch == g.asking || batch.letGo != letGo:
			case older == nil:
				older = batch
			default:
				older.last = batch.last
				if batch.asked.IsZero() || batch.due.Before(older.due) {
					older.asked, older.due, older.answer = batch.asked, batch.due, batch.answer
				}
				g.messages = slices.Delete(g.messages, i, i+1)
				return
			}
		}
	}
}

// wakeLocked ends a pause of check. The caller holds g.mu.
func (g *audioConversionGuard) wakeLocked() {
	select {
	case g.wake <- struct{}{}:
	default:
	}
}

// check looks at the messages until none is left, and stops the run if its audio
// cannot be decoded.
func (g *audioConversionGuard) check() {
	for {
		lookup, pause, more := g.nextLookup()
		if !more {
			return
		}
		if pause > 0 {
			select {
			case <-time.After(pause):
			case <-g.wake:
			case <-g.ctx.Done():
			}
			continue
		}
		// A seek or a stop can end the run first. The verdict still decides
		// which segments stay and whether another run may start.
		ctx, cancel := context.WithDeadline(context.WithoutCancel(g.ctx), lookup.by)
		since, answer := g.source.confirmUndecodable(ctx, lookup)
		cancel()
		g.settle(lookup, since, answer)
		if answer == audioUndecodable {
			_ = killUnreapedFFmpeg(g.cmd)
			slog.WarnContext(g.ctx, "ffmpeg cannot decode part of this xHE-AAC track; stopped the conversion",
				"component", "playback", "input", fspath.RedactRelayed(g.source.files[0].path),
				"files", len(g.source.files), "audio_track", g.source.audioIndex)
		}
	}
}

// decoderLookup is a lookup to do now. It ends at by, also in the middle of an
// ask, which then does not count. A file that had its tries is asked again only
// if the last one was before retry.
type decoderLookup struct {
	messages  decoderMessages
	by, retry time.Time
	// long lets it ask files again that a short ask found slow. All others were
	// asked before, so one slow file can use up its time.
	long bool
}

// nextLookup returns the lookup to do, or how long to wait first. If more is
// false, check is done.
//
// Messages without an answer stay, because FFmpeg may not log another one about
// the same audio. Once the run is over, the files they can be about are asked
// again, up to audioLookupTries times in a row, all within audioHoldLimit.
func (g *audioConversionGuard) nextLookup() (lookup decoderLookup, pause time.Duration, more bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	if g.over.IsZero() && g.ctx.Err() != nil {
		g.over = now // Stopped, and its owner may not ask for a verdict.
	}
	batch := g.nextBatchLocked()
	giveUp := g.over.Add(audioHoldLimit)
	if batch == nil || g.undecodable || !g.over.IsZero() && !now.Before(giveUp) {
		g.messages = nil
		close(g.checking)
		g.checking = nil
		return decoderLookup{}, 0, false
	}
	lookup = decoderLookup{
		messages: batch.decoderMessages, by: now.Add(audioHoldLimit), retry: now.Add(-audioLookupPause),
		long: g.needsLongLocked(batch),
	}
	if g.over.IsZero() {
		// While FFmpeg logs every packet of a damaged file, look at the output
		// once per decoderMessageLag, not without a pause.
		if pause := max(g.asked.Add(decoderMessageLag).Sub(now), batch.due.Sub(now)); pause > 0 {
			return decoderLookup{}, pause, true
		}
	} else {
		lookup.retry = g.over.Add(-1)
		if giveUp.Before(lookup.by) {
			lookup.by = giveUp
		}
	}
	batch.asked, g.asked, g.asking = now, now, batch
	return lookup, 0, true
}

// hadTurnLocked reports whether batch was looked up before, and once the run is
// over, whether that was since. The caller holds g.mu.
func (g *audioConversionGuard) hadTurnLocked(batch *decoderMessageBatch) bool {
	return !batch.asked.IsZero() && !batch.asked.Before(g.over)
}

// needsLongLocked reports whether the next lookup of batch is a long one. The
// caller holds g.mu.
func (g *audioConversionGuard) needsLongLocked(batch *decoderMessageBatch) bool {
	return batch.answer == audioSlow && g.hadTurnLocked(batch)
}

// nextBatchLocked returns the batch whose turn it is, or nil. While FFmpeg runs,
// one that holds back audio goes before one that was let go. Of those, a batch
// that came in during a long lookup goes before the next long one, and one that
// came later does not, or FFmpeg logging on and on would put that off forever.
// Once the run is over, long lookups come last. The caller holds g.mu.
func (g *audioConversionGuard) nextBatchLocked() (next *decoderMessageBatch) {
	var nextRank int
	var nextTurn time.Time
	for _, batch := range g.messages {
		rank, turn := 0, batch.due
		long := g.needsLongLocked(batch)
		if long && turn.Before(g.longEnded) {
			turn = g.longEnded
		}
		switch {
		case g.over.IsZero():
			if batch.letGo {
				rank = 1
			}
		case !g.hadTurnLocked(batch):
		case batch.answer == audioOutOfTries:
			continue // That was its last.
		case long:
			rank = 2
		default:
			rank = 1
		}
		sooner := turn.Before(nextTurn) || turn.Equal(nextTurn) && next != nil && batch.due.Before(next.due)
		if next == nil || rank < nextRank || rank == nextRank && sooner {
			next, nextRank, nextTurn = batch, rank, turn
		}
	}
	return next
}

// settle takes the outcome of a lookup, which was for g.asking.
func (g *audioConversionGuard) settle(lookup decoderLookup, since time.Time, answer decoderAnswer) {
	g.mu.Lock()
	defer g.mu.Unlock()
	close(g.settled)
	g.settled = make(chan struct{})
	batch := g.asking
	g.asking = nil
	if lookup.long {
		g.longEnded = time.Now()
	}
	switch answer {
	case audioUndecodable:
		g.undecodable, g.since = true, since
		if g.source.files[g.source.startFile()].xheAAC {
			// Then every message was about audio FFmpeg cannot decode, also one
			// that was let go.
			g.since = g.messages[0].first
		}
		for _, other := range g.messages {
			// This says nothing about audio that still waits for another answer.
			if other != batch && !other.letGo && time.Since(other.first) < audioHoldLimit && other.first.Before(g.since) {
				g.since = other.first
			}
		}
	case audioHarmless:
		g.messages = slices.DeleteFunc(g.messages, func(other *decoderMessageBatch) bool { return other == batch })
	case audioUnanswered, audioSlow, audioOutOfTries:
		batch.answer = answer
		switch now := time.Now(); {
		case answer == audioOutOfTries:
			batch.due = now.Add(audioLookupPause)
		case answer == audioSlow || batch.due.After(now):
			batch.due = now
		default:
			// It keeps its turn: a file that failed fast must not wait behind a
			// long lookup for its next try.
		}
		// Past the limit it holds back nothing, and must not keep newer messages
		// waiting either.
		batch.letGo = batch.letGo || answer == audioOutOfTries || time.Since(batch.first) >= audioHoldLimit
	}
}

// verdict is failed for a run that has ended. It checks what is left at once,
// for up to audioHoldLimit, and no lookup outlasts it. A nil guard never fails.
func (g *audioConversionGuard) verdict() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.over.IsZero() {
		g.over = time.Now()
	}
	for g.checking != nil {
		checking := g.checking
		g.wakeLocked()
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
		undecodable, hold, settled := g.undecodable, g.holdLocked(time.Now()), g.settled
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

// holdLocked returns how much longer audio finished at modTime waits for the
// lookup of a message before it, or 0 if it does not. The caller holds g.mu.
func (g *audioConversionGuard) holdLocked(modTime time.Time) time.Duration {
	for _, batch := range g.messages {
		hold := time.Until(batch.first.Add(audioHoldLimit))
		if !batch.letGo && hold > 0 && !modTime.Before(batch.first.Add(-decoderMessageLag)) {
			return hold
		}
	}
	return 0
}

// withholds reports whether a segment finished at modTime can hold damaged
// sound and has to wait. That is every one since a message being checked, for up
// to audioHoldLimit after the message.
func (g *audioConversionGuard) withholds(modTime time.Time) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.undecodable && !modTime.Before(g.since.Add(-decoderMessageLag)) || g.holdLocked(modTime) > 0
}

// stopping reports whether the run is known to be undecodable.
func (g *audioConversionGuard) stopping() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.undecodable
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
// guard of the run in progress. It is let go or the run ends, both soon. If the
// run is being stopped for its audio, that goes for every segment: its error is
// the answer to all requests, also while the damaged segments are deleted.
func (s *TranscodeSession) awaitsAudioCheck(name string) bool {
	guard := s.currentAudioGuard()
	if guard == nil {
		return false
	}
	if guard.stopping() {
		return true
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
	since := guard.since.Add(-decoderMessageLag) // final once the guard failed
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

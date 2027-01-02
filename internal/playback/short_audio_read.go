package playback

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

const (
	// shortAudioEndTolerance is how far the last packet that a run read may end
	// from the last one the probe saw: some containers leave a packet's length
	// to be guessed.
	shortAudioEndTolerance = 0.1
	// shortAudioWatchInterval is how often a filled run is checked for silence
	// in place of sound it did not read.
	shortAudioWatchInterval = 500 * time.Millisecond
	// shortAudioReportGrace is how long after the last report such silence is
	// taken as such. Reports arrive through a pipe, segments through the disk.
	shortAudioReportGrace = time.Second
	// shortAudioStallTimeout is how long a run may take to open its inputs, or
	// go on without reading the second one or encoding a picture. It leaves most
	// of ManifestStartupTimeout for another attempt. A request for a segment can
	// begin to wait well before the pause does (shortAudioPauses).
	shortAudioStallTimeout = 10 * time.Second
	// shortAudioWarmupTimeout replaces it until the first picture is encoded:
	// after a seek FFmpeg can have a lot to decode before that.
	shortAudioWarmupTimeout = 2 * shortAudioStallTimeout
	// shortAudioLookAfter is how long such a pause lasts before the server looks
	// whether FFmpeg reads through a part of the file without the sound.
	shortAudioLookAfter = shortAudioStallTimeout / 2
)

// shortAudioRead follows how far one filled run has read the short track. The
// run lists the packets of its second input on stdout, and twice a second how
// many pictures it has encoded (appendShortAudioReport).
//
// FFmpeg takes the end of that input for the end of the sound, and need not say
// anything when a file is cut off there: it writes silence and exits 0. So a
// segment counts as written only once all sound up to its end was read, or once
// the read got to the end of the track. Where that is, the probe has seen, or
// the server looks for itself after the last sound that was read (look).
type shortAudioRead struct {
	run   TranscodeOpts
	start float64 // of the run, on the file's clock
	// source is inherited by FFmpeg and any later ffprobe until settle.
	source *os.File
	// Only the monitor publishes staged fragments, first while watching
	// FFmpeg and then once more after the final audio check.
	pending string
	next    int
	// kept holds the segments that earlier runs left where this one writes. A
	// segment that is still the same file is not this run's.
	kept map[int]os.FileInfo

	mu         sync.Mutex
	partial    []byte
	tick       float64 // seconds per timestamp tick
	audio      float64 // end of the sound read
	reported   bool
	reportedAt time.Time // or when the run began
	started    bool      // all inputs are open
	pictures   int
	movedAt    time.Time // last packet, picture, or moment that the throttler held FFmpeg; later by the time looks took
	over       bool      // past the second input
	cut        bool      // stopped by watch
	dropped    bool
	retried    bool

	looked     chan struct{} // closed when the last look is over; nil before the first
	lookedFrom float64
	ended      bool // a look found no sound after what was read
	stopLook   context.CancelFunc
}

// The playlist alone cannot prove which segments a lost encoder verified.
// Bind its verdict to each file revision: FFmpeg renames new output over
// the same names. A crash before the next checkpoint leaves those new files
// untrusted, including ones below the reconstruction's resume point.
const shortAudioRecord = ".short-audio.json"

type audioCheckpoint struct {
	SourceRevision string
	Recipe         string
	Files          map[string]string
}

// A burn-in is part of the video bytes. A checkpoint for another
// subtitle track (or one with no burn-in) cannot certify them.
func checkpointRecipe(opts TranscodeOpts) string {
	recipe := audioRecipeKey(opts)
	if opts.SubtitleBurnIn {
		recipe += fmt.Sprintf("/burn/%d", opts.SubtitleTrackIndex)
	}
	return recipe
}

// A crash can precede the first checkpoint. Leave a marker even on the
// unpadded startup retry, which starts in a new directory. Never overwrite
// a previous verdict here. An audio switch hands over the file it verified
// before stopping the previous run. Close it even on a failed launch.
func (s *TranscodeSession) startWithAudioCheckpoint(ctx context.Context, cmd *exec.Cmd, path string, input sessionAudioSource, optionalOpenUntil time.Time, source *os.File) (io.WriteCloser, error) {
	defer func() {
		if source != nil {
			_ = source.Close()
		}
	}()
	if s.audioSource().unboundLocal && input.revision != "" {
		// A recovered mount identifies only the next run. The old encoder
		// has stopped, so record every file it left as needing regeneration.
		if err := input.excludeSegments(s.outputDir, nil); err != nil {
			return nil, err
		}
	}
	read, _ := cmd.Stdout.(*shortAudioRead)
	if read != nil || input.unverified != nil {
		s.audioCheckpointActive.Store(true)
	}
	if source != nil {
		if err := useAudioSource(cmd, path, source); err != nil {
			return nil, err
		}
	} else if input.unboundLocal && input.revision != "" && s.opts.subtitleFilterInputPath != "" {
		// A slot may have freed up during staging. Binding only the video
		// now would certify a track and fonts read through the path.
		if err := checkAudioSource(ctx, path, input.revision); err != nil {
			return nil, err
		}
	} else {
		var err error
		source, err = s.bindLaunchAudioSource(ctx, cmd, path, input.revision, optionalOpenUntil)
		if err != nil {
			return nil, err
		}
	}
	if source != nil {
		if s.opts.subtitleFilterInputPath != "" && s.opts.subtitleFilterFontsDir == "" {
			if err := bindFallbackSubtitle(cmd, source, s.opts.subtitleFilterInputPath, s.opts.SubtitleTrackIndex); err != nil {
				return nil, err
			}
		}
		input.unboundLocal = false
	} else if input.revision != "" && audioSourceFD() {
		// A successful path check cannot tell which movie FFmpeg opens.
		// Keep the revision for retries, but never certify this run's files.
		input.unboundLocal = true
	}
	// Record full-length burn-ins too. Decide after the optional open so
	// a fresh encode can still fall back to playing without padding.
	if input.unboundLocal || input.revision != "" && s.opts.SubtitleBurnIn {
		s.audioCheckpointActive.Store(true)
	}
	if s.audioCheckpointActive.Load() {
		root, err := os.OpenRoot(cmd.Dir)
		if err != nil {
			return nil, err
		}
		defer func() { _ = root.Close() }()
		f, err := root.OpenFile(shortAudioRecord, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = f.Close()
		} else if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("mark pending audio: %w", err)
		}
	}
	if read != nil {
		if err := read.stageSegments(cmd); err != nil {
			return nil, err
		}
		defer func() {
			if cmd.Process == nil {
				_ = os.RemoveAll(read.pending)
			}
		}()
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("create stdin pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	// Until launch succeeds the previous run still owns its segments.
	// Discard its local end and subtitle timeline together with the
	// source change. A refused launch still owns both.
	s.mu.Lock()
	if s.audioSource().unboundLocal {
		s.streamEnd = learnedStreamEnd{}
		s.subtitleSpans = nil
	}
	s.audioInput.Store(&input)
	s.mu.Unlock()
	if read != nil {
		read.source, source = source, nil // the monitor owns it now
	}
	return stdin, nil
}

// Older servers know nothing about the checkpoint. A crash must not leave
// speculative silence under a numbered filename they can serve. HLS writes
// basenames to the playlist even when the segments go to a subdirectory.
func (r *shortAudioRead) stageSegments(cmd *exec.Cmd) error {
	i := slices.Index(cmd.Args, "-hls_segment_filename")
	if i < 0 || i+1 >= len(cmd.Args) {
		return errors.New("missing HLS segment pattern")
	}
	dir, err := os.MkdirTemp(cmd.Dir, ".short-audio-")
	if err != nil {
		return err
	}
	r.pending, r.next = dir, r.run.StartSegmentNumber
	cmd.Args[i+1] = filepath.Join(dir, filepath.Base(cmd.Args[i+1]))
	return nil
}

// FFmpeg writes consecutive numbers and renames each completed fragment
// into place. Stop at the first missing or unverified file.
func (r *shortAudioRead) publishSegments() {
	if r.pending == "" {
		return
	}
	for r.reaches(r.next) {
		name := segmentFilename(r.next, r.run)
		if err := os.Rename(filepath.Join(r.pending, name), filepath.Join(r.run.OutputDir, name)); err != nil {
			return
		}
		r.next++
	}
}

// loadAudioCheckpoint runs before FFmpeg can replace any files. Keep the
// excluded revisions across seeks, even if the next run uses one input.
func (s *TranscodeSession) loadAudioCheckpoint(input *sessionAudioSource, unpaddedRetry bool) error {
	data, err := s.readOutputFile(shortAudioRecord)
	checkAudio := !errors.Is(err, os.ErrNotExist) || unpaddedRetry || fillsShortAudio(s.opts)
	checkCues := input.revision != "" && subtitleRenditionActive(s.opts)
	if !checkAudio && input.revision == "" {
		return nil
	}
	// Without a stable local revision (including relays), regenerate
	// inherited segments.
	var saved audioCheckpoint
	if err != nil || json.Unmarshal(data, &saved) != nil || saved.Recipe != checkpointRecipe(s.opts) ||
		input.revision == "" || saved.SourceRevision != input.revision {
		saved = audioCheckpoint{}
	}
	// A cached video bypasses seek recovery. When its subtitle timeline
	// could not be restored, only regenerating the video will produce the
	// missing cues. Without a rendition, only a matching checkpoint can
	// identify inherited local video, even if the audio needed no padding.
	err = input.excludeSegments(s.outputDir, func(number int, info os.FileInfo) bool {
		if checkAudio || !checkCues {
			revision, _, ok := fspath.FileRevision(nil, info)
			if !ok || saved.Files[info.Name()] != revision {
				return false
			}
		}
		return !checkCues || slices.ContainsFunc(s.subtitleSpans, func(span subtitleCueSpan) bool {
			return span.start <= number && number <= span.end
		})
	})
	if !checkAudio && len(input.unverified) == 0 {
		// A fresh encode still allows the optional path fallback.
		input.unverified = nil
	}
	return err
}

func (input *sessionAudioSource) excludeSegments(dir string, verified func(int, os.FileInfo) bool) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	input.unverified = make(map[string]os.FileInfo)
	for _, entry := range entries {
		name := entry.Name()
		number, err := ParseSegmentNumber(name)
		if err != nil {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if verified == nil || !verified(number, info) {
			input.unverified[name] = info
		}
	}
	return nil
}

func (s *TranscodeSession) audioCovered(read *shortAudioRead, number int, info os.FileInfo) bool {
	if old := s.audioSource().unverified[info.Name()]; old != nil && sameManifestFile(info, old) {
		return false
	}
	return read.covers(number, info)
}

// saveAudioCheckpoint records only segments the session could serve. Called
// after the monitor has settled the read and before another generation starts.
func (s *TranscodeSession) saveAudioCheckpoint(run TranscodeOpts, read *shortAudioRead) {
	input := s.audioSource()
	if !s.audioCheckpointActive.Load() || input.unboundLocal {
		// Leave the empty marker in place even after a clean path-only run.
		return
	}
	saved := audioCheckpoint{SourceRevision: input.revision, Recipe: checkpointRecipe(run), Files: make(map[string]string)}
	// Without inherited descriptors a path can still change while FFmpeg
	// runs. Leave the marker untrusted if the input no longer matches.
	if !s.audioSourceTrusted() {
		saved.SourceRevision = ""
	}
	run.StartSegmentNumber = 0 // earlier runs' segments are still on disk
	eachAudioSegment(run, s.outputDir, func(number int, info os.FileInfo) {
		if s.audioCovered(read, number, info) {
			if revision, _, ok := fspath.FileRevision(nil, info); ok {
				saved.Files[info.Name()] = revision
			}
		}
	})
	data, _ := json.Marshal(saved)
	if err := writeFileAtomic(s.outputDir, shortAudioRecord, data); err != nil {
		slog.Warn("record verified audio segments", "component", "playback", "playback_session_id", run.LogSessionID(), "error", err)
	}
}

// newShortAudioRead returns nil for a run that fills no short audio.
func newShortAudioRead(run TranscodeOpts, outputDir string) *shortAudioRead {
	if !fillsShortAudio(run) {
		return nil
	}
	start := run.shortAudio.fileStart + run.SeekSeconds
	now := time.Now()
	read := &shortAudioRead{run: run, start: start, audio: start, reportedAt: now, movedAt: now, kept: map[int]os.FileInfo{}}
	eachAudioSegment(run, outputDir, func(number int, info os.FileInfo) { read.kept[number] = info })
	return read
}

// eachAudioSegment calls visit for the segments on disk that the run writes or replaces.
func eachAudioSegment(run TranscodeOpts, outputDir string, visit func(number int, info os.FileInfo)) {
	entries, err := os.ReadDir(outputDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		number, err := ParseSegmentNumber(entry.Name())
		if err != nil || number < run.StartSegmentNumber || entry.Name() != segmentFilename(number, run) {
			continue
		}
		if info, err := entry.Info(); err == nil {
			visit(number, info)
		}
	}
}

// Write takes FFmpeg's framecrc output for the short track: "#tb 0: 1/1000",
// then "0, dts, pts, duration, ..." for each packet. Between them come the
// blocks of -progress, with "frame=123" among others.
func (r *shortAudioRead) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rest := append(r.partial, p...)
	for {
		line, after, found := bytes.Cut(rest, []byte("\n"))
		if !found {
			r.partial = append(r.partial[:0:0], rest...)
			return len(p), nil
		}
		r.reportLocked(string(line))
		rest = after
	}
}

func (r *shortAudioRead) reportLocked(line string) {
	if frames, ok := strings.CutPrefix(line, "frame="); ok {
		pictures, _ := strconv.Atoi(strings.TrimSpace(frames))
		if !r.started || pictures != r.pictures {
			r.started, r.pictures, r.movedAt = true, pictures, time.Now()
		}
		return
	}
	var num, den float64
	if n, _ := fmt.Sscanf(line, "#tb 0: %f/%f", &num, &den); n == 2 && den > 0 {
		r.tick = num / den
		return
	}
	fields := strings.Split(line, ",")
	if len(fields) < 4 || fields[0] != "0" {
		return
	}
	r.started, r.reported, r.reportedAt = true, true, time.Now()
	r.movedAt = r.reportedAt
	pts, err := strconv.ParseInt(strings.TrimSpace(fields[2]), 10, 64)
	if err != nil {
		return
	}
	duration, _ := strconv.ParseInt(strings.TrimSpace(fields[3]), 10, 64)
	r.audio = max(r.audio, float64(pts+duration)*r.tick)
}

// doneLocked reports whether the read got to the end of the track.
func (r *shortAudioRead) doneLocked() bool {
	known := r.run.shortAudio.audioEnd
	return r.ended || known > 0 && r.audio >= known-shortAudioEndTolerance
}

// A final playlist can appear before the monitor has verified the end of
// the track. No further packet report is needed once it has done so.
func (r *shortAudioRead) awaitingEnd() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.doneLocked()
}

// segmentStart is where the run cuts the segment, on the file's clock.
func (r *shortAudioRead) segmentStart(number int) float64 {
	duration := r.run.SegmentDuration
	if duration <= 0 {
		duration = defaultSegmentDuration
	}
	return max(r.start, r.run.shortAudio.videoStart) + float64((number-r.run.StartSegmentNumber)*duration)
}

// covers reports whether a segment on disk holds all sound that belongs there.
func (r *shortAudioRead) covers(number int, info os.FileInfo) bool {
	if r == nil || number < r.run.StartSegmentNumber {
		return true
	}
	if kept := r.kept[number]; kept != nil && sameManifestFile(info, kept) {
		return true
	}
	return r.reaches(number)
}

// reaches reports whether all sound up to the end of the segment was read.
func (r *shortAudioRead) reaches(number int) bool {
	if r == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.doneLocked() || r.segmentStart(number+1) <= r.audio
}

// removeSilenced deletes the segments that a stopped run may have written
// silence into.
func (r *shortAudioRead) removeSilenced(outputDir string) {
	if r == nil {
		return
	}
	eachAudioSegment(r.run, outputDir, func(number int, info os.FileInfo) {
		if !r.covers(number, info) {
			_ = os.Remove(filepath.Join(outputDir, segmentFilename(number, r.run)))
		}
	})
}

// watch calls stop when FFmpeg gets nothing more from the second input, or
// writes silence in place of sound that it did not read. The segments are held
// back anyway; this keeps a player from waiting for them until the run is over.
func (r *shortAudioRead) watch(ctx context.Context, outputDir string, exited <-chan struct{}, throttled func() bool, stop func()) {
	ticker := time.NewTicker(shortAudioWatchInterval)
	defer ticker.Stop()
	over := false
	for {
		select {
		case <-exited:
			return
		case <-ticker.C:
		}
		r.publishSegments()
		if over {
			continue
		}
		switch r.check(outputDir, throttled()) {
		case shortAudioCut:
			stop()
			return
		case shortAudioOver:
			over = true
		case shortAudioLook:
			r.look(ctx)
		case shortAudioGoOn:
		}
	}
}

type shortAudioVerdict int

const (
	shortAudioGoOn shortAudioVerdict = iota
	// shortAudioCut: the run must be stopped.
	shortAudioCut
	// shortAudioOver: the run is past the second input, so that nothing can go
	// wrong with that any more.
	shortAudioOver
	// shortAudioLook: only a look at the file can tell.
	shortAudioLook
)

func (r *shortAudioRead) check(outputDir string, throttled bool) shortAudioVerdict {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.silencedLocked(outputDir) {
		switch {
		case r.doneLocked():
			r.over = true
			return shortAudioOver
		case r.unsureLocked():
			return shortAudioLook
		case r.run.shortAudio.audioEnd == 0 && r.lookingLocked():
			return shortAudioGoOn
		}
		r.cut = true
		return shortAudioCut
	}
	if throttled {
		r.movedAt = time.Now()
	}
	if r.lookingLocked() {
		return shortAudioGoOn // for as long as the look gets on
	}
	if r.stalledLocked() {
		r.cut = true
		return shortAudioCut
	}
	if r.started && time.Since(r.movedAt) >= shortAudioLookAfter && (r.unsureLocked() || r.doneLocked() && r.looked == nil) {
		return shortAudioLook
	}
	return shortAudioGoOn
}

func (r *shortAudioRead) lookingLocked() bool {
	select {
	case <-r.looked:
		return false
	default:
		return r.looked != nil
	}
}

// unsureLocked reports whether a look has yet to tell if the sound read so far
// is all there is.
func (r *shortAudioRead) unsureLocked() bool {
	return !r.doneLocked() && r.run.shortAudio.audioEnd == 0 && !r.lookingLocked() && (r.looked == nil || r.lookedFrom != r.audio)
}

// look starts to read the file after the last sound that the run got. It reads
// what FFmpeg has just read or is about to, so mostly from memory.
func (r *shortAudioRead) look(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	looked, began := make(chan struct{}), time.Now()
	r.mu.Lock()
	from := r.audio
	r.looked, r.lookedFrom, r.stopLook = looked, from, cancel
	r.mu.Unlock()
	go func() {
		defer close(looked)
		defer cancel()
		ended, err := soundIsOver(ctx, r.run, from, r.source)
		if err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "end of the audio not found", "component", "playback", "playback_session_id", r.run.LogSessionID(), "error", err)
		}
		r.sawRest(began, ended, err)
	}()
}

// sawRest takes the result of a look. FFmpeg needs as long for the part of the
// file that the look got through, so a pause does not count that time. The time
// of a look that got stuck does count: FFmpeg is probably stuck as well.
func (r *shortAudioRead) sawRest(began time.Time, ended bool, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ended = r.ended || ended
	if err == nil && r.movedAt.Before(began) {
		r.movedAt = r.movedAt.Add(time.Since(began))
	}
}

// settle ends the looks of a run whose FFmpeg is gone. If that ended by itself,
// it can have written silence just before, so a look must tell first.
func (r *shortAudioRead) settle(ctx context.Context, endedByItself bool) {
	if r == nil {
		return
	}
	if r.pending != "" {
		defer func() {
			r.publishSegments()
			_ = os.RemoveAll(r.pending)
		}()
	}
	if r.source != nil {
		defer func() { _ = r.source.Close() }()
	}
	for {
		r.mu.Lock()
		looked, stop := r.looked, r.stopLook
		r.mu.Unlock()
		if looked != nil {
			if !endedByItself {
				stop()
			}
			<-looked
		}
		r.mu.Lock()
		unsure := r.unsureLocked()
		r.mu.Unlock()
		if !endedByItself || !unsure {
			return
		}
		r.look(ctx)
	}
}

// foundEnd is where the run found the end of the track, or 0. A run that began
// after it cannot tell where it is.
func (r *shortAudioRead) foundEnd() float64 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.ended || r.audio <= r.start {
		return 0
	}
	return r.audio
}

// stalledLocked reports whether FFmpeg waits for the second input. A source can
// accept one reader and keep the next one waiting, from the start or from
// anywhere in the file, and FFmpeg does not go on without it.
//
// FFmpeg also leaves the input alone for as long as it is ahead of the video.
// Pictures come out all that time, unless the first one is still being decoded.
// No picture and no packet means that it is stuck, or that it reads through a
// part of the file without the sound. While the server looks at that part itself,
// and that look gets on, it is not taken for stuck.
func (r *shortAudioRead) stalledLocked() bool {
	timeout := shortAudioStallTimeout
	if r.started && r.pictures == 0 && (r.reported || r.doneLocked()) {
		timeout = shortAudioWarmupTimeout
	}
	return time.Since(r.movedAt) >= timeout
}

// silencedLocked looks for a segment that starts after the last sound read. The
// muxer writes it only with sound, so it holds silence.
func (r *shortAudioRead) silencedLocked(outputDir string) bool {
	if time.Since(r.reportedAt) < shortAudioReportGrace {
		return false
	}
	number := r.run.StartSegmentNumber
	first := r.segmentStart(number)
	number += int(max(math.Ceil((r.audio+shortAudioEndTolerance-first)/(r.segmentStart(number+1)-first)), 0))
	if r.pending != "" {
		if _, err := os.Stat(filepath.Join(r.pending, segmentFilename(number, r.run))); err == nil {
			return true
		}
	}
	info, err := os.Stat(filepath.Join(outputDir, segmentFilename(number, r.run)))
	kept := r.kept[number]
	return err == nil && (kept == nil || !sameManifestFile(info, kept))
}

// drop reports whether a run that was not stopped by the session failed to read
// the track to its end, and remembers it for the requests that wait for the run.
// A run that failed before it read any of the track counts too, whatever failed:
// if it was something else, the next run fails for that. After the end of the
// track there is nothing to read, so there pictures show that the input opened.
func (r *shortAudioRead) drop(waitErr error, demuxError bool) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	done := r.doneLocked()
	unread := !r.reported && (!done || r.pictures == 0)
	r.dropped = demuxError || r.cut || waitErr == nil && !done || waitErr != nil && unread
	return r.dropped
}

// retryDroppedStart starts FFmpeg again, without silence, when the run that a
// caller waits on was dropped before it was ready. It reports whether there is
// something to wait for. A run without silence is never dropped, so there is one
// such attempt. It goes on by itself: checking the source and stopping the old
// run can take longer than the caller has, and others may wait for it too.
func (s *TranscodeSession) retryDroppedStart(ctx context.Context) bool {
	s.mu.Lock()
	read, opts, closing := s.shortAudioRead, s.opts, s.closing
	s.mu.Unlock()
	if !read.wasDropped() || closing {
		return false
	}
	if ctx.Err() != nil {
		return true // the caller sees that itself
	}
	read.mu.Lock()
	claimed := !read.retried
	read.retried = true
	read.mu.Unlock()
	if !claimed {
		return true // another caller's attempt
	}
	go func() {
		err := s.restart(context.WithoutCancel(ctx), opts.SeekSeconds, opts.StartSegmentNumber, opts.StreamOriginSeconds, opts.CopySeekAnchorResolved, read, nil)
		if err == nil || errors.Is(err, errRunReplaced) || errors.Is(err, errSessionClosing) {
			return
		}
		slog.WarnContext(ctx, "transcode not started again", "component", "playback", "playback_session_id", opts.LogSessionID(), "error", err)
		s.mu.Lock()
		if s.shortAudioRead == read {
			// Validation can fail before restart touches the process state.
			// Preserve its cause for the startup waiter choosing a fallback.
			if startupSourceUnverified(err) {
				s.waitErr = err
			}
			s.shortAudioRead = nil // ends the callers' wait
		}
		s.mu.Unlock()
	}()
	return true
}

// lastDroppedAudioRead lets a request that waits for a segment see that the run
// it waited for was dropped, also when another request has replaced it since.
func (s *TranscodeSession) lastDroppedAudioRead() *shortAudioRead {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.droppedAudioRead
}

// errRunReplaced refuses to restart FFmpeg in place of a dropped run that
// another restart has already replaced.
var errRunReplaced = errors.New("another run has replaced the dropped one")

type droppedRunKey struct{}

// withDroppedRun marks a restart that is made only because the run of dropped
// failed. It goes through the caller's restart function to RestartSegmentSince,
// which must not end any other run for it.
func withDroppedRun(ctx context.Context, dropped *shortAudioRead) context.Context {
	return context.WithValue(ctx, droppedRunKey{}, dropped)
}

func droppedRunOf(ctx context.Context) *shortAudioRead {
	dropped, _ := ctx.Value(droppedRunKey{}).(*shortAudioRead)
	return dropped
}

// shortAudioPauses reports whether the run has read none of the short track for
// a while, so that it may yet turn out to be stuck there. A run that is held up
// by the video instead reads on with every picture or two.
func (s *TranscodeSession) shortAudioPauses() bool {
	s.mu.Lock()
	r, running := s.shortAudioRead, s.running || s.restarting != nil
	s.mu.Unlock()
	if r == nil || !running {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.over && time.Since(r.reportedAt) >= shortAudioLookAfter
}

// isRetried reports whether the run was a start that is being made again.
func (r *shortAudioRead) isRetried() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.retried
}

// wasDropped reports whether the session threw the run away and needs another.
func (r *shortAudioRead) wasDropped() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dropped
}

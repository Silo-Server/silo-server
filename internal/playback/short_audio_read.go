package playback

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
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
	// go on without reading the second one or encoding a picture. It is below
	// activeSegmentWait, so the request that waits gets the next run's segment,
	// and leaves most of ManifestStartupTimeout for another attempt.
	shortAudioStallTimeout = 10 * time.Second
	// shortAudioWarmupTimeout replaces it until the first picture is encoded:
	// after a seek FFmpeg can have a lot to decode before that.
	shortAudioWarmupTimeout = 2 * shortAudioStallTimeout
)

// shortAudioRead follows how far one filled run has read the short track. The
// run lists the packets of its second input on stdout, and twice a second how
// many pictures it has encoded (appendShortAudioReport).
//
// FFmpeg takes the end of that input for the end of the sound, and need not say
// anything when a file is cut off there: it writes silence and exits 0. So a
// segment counts as written only once all sound up to its end was read, or once
// the read got to the end of the track.
type shortAudioRead struct {
	run   TranscodeOpts
	start float64 // of the run, on the file's clock
	// kept holds the segments that earlier runs left where this one writes. A
	// segment that is still the same file is not this run's.
	kept map[int]os.FileInfo

	mu           sync.Mutex
	partial      []byte
	ticks        [2]float64 // seconds per timestamp tick, for each reported stream
	audio, video float64    // end of what was read
	reported     bool
	reportedAt   time.Time // or when the run began
	started      bool      // all inputs are open
	pictures     int
	movedAt      time.Time // last packet, picture, or moment that the throttler held FFmpeg
	cut          bool      // stopped by watch
	dropped      bool
	retried      bool
}

// newShortAudioRead returns nil for a run that fills no short audio.
func newShortAudioRead(run TranscodeOpts, outputDir string) *shortAudioRead {
	if !fillsShortAudio(run) {
		return nil
	}
	start := run.shortAudio.fileStart + run.SeekSeconds
	now := time.Now()
	read := &shortAudioRead{run: run, start: start, audio: start, reportedAt: now, movedAt: now, kept: map[int]os.FileInfo{}}
	read.eachSegment(outputDir, func(number int, info os.FileInfo) { read.kept[number] = info })
	return read
}

// eachSegment calls visit for the segments on disk that the run writes or replaces.
func (r *shortAudioRead) eachSegment(outputDir string, visit func(number int, info os.FileInfo)) {
	entries, err := os.ReadDir(outputDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		number, err := ParseSegmentNumber(entry.Name())
		if err != nil || number < r.run.StartSegmentNumber || entry.Name() != segmentFilename(number, r.run) {
			continue
		}
		if info, err := entry.Info(); err == nil {
			visit(number, info)
		}
	}
}

// Write takes FFmpeg's framecrc output: "#tb 0: 1/1000" for each stream, then
// "0, dts, pts, duration, ..." for each packet. Stream 0 is the short track.
// Between them come the blocks of -progress, with "frame=123" among others.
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
	var stream int
	var num, den float64
	if n, _ := fmt.Sscanf(line, "#tb %d: %f/%f", &stream, &num, &den); n == 3 && stream >= 0 && stream < len(r.ticks) && den > 0 {
		r.ticks[stream] = num / den
		return
	}
	fields := strings.Split(line, ",")
	if len(fields) < 4 {
		return
	}
	stream, err := strconv.Atoi(strings.TrimSpace(fields[0]))
	if err != nil || stream < 0 || stream >= len(r.ticks) {
		return
	}
	r.started, r.reported, r.reportedAt = true, true, time.Now()
	r.movedAt = r.reportedAt
	pts, err := strconv.ParseInt(strings.TrimSpace(fields[2]), 10, 64)
	if err != nil {
		return
	}
	duration, _ := strconv.ParseInt(strings.TrimSpace(fields[3]), 10, 64)
	end := float64(pts+duration) * r.ticks[stream]
	if stream == 0 {
		r.audio = max(r.audio, end)
	} else {
		r.video = max(r.video, end)
	}
}

// doneLocked reports whether the read got to the end of the track. If the probe
// saw no sound at the end of the file, only the video there can tell.
func (r *shortAudioRead) doneLocked() bool {
	short := r.run.shortAudio
	if short.audioEnd > 0 {
		return r.audio >= short.audioEnd-shortAudioEndTolerance
	}
	return r.video >= short.videoEnd-shortAudioSeconds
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
	r.eachSegment(outputDir, func(number int, info os.FileInfo) {
		if !r.covers(number, info) {
			_ = os.Remove(filepath.Join(outputDir, segmentFilename(number, r.run)))
		}
	})
}

// watch calls stop when FFmpeg gets nothing more from the second input, or
// writes silence in place of sound that it did not read. The segments are held
// back anyway; this keeps a player from waiting for them until the run is over.
func (r *shortAudioRead) watch(outputDir string, exited <-chan struct{}, throttled func() bool, stop func()) {
	ticker := time.NewTicker(shortAudioWatchInterval)
	defer ticker.Stop()
	for over := false; !over; {
		select {
		case <-exited:
			return
		case <-ticker.C:
		}
		var cut bool
		if cut, over = r.check(outputDir, throttled()); cut {
			stop()
			return
		}
	}
}

// check reports whether the run must be stopped, and whether it is past the
// second input, so that nothing can go wrong with that any more.
func (r *shortAudioRead) check(outputDir string, throttled bool) (cut, over bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.silencedLocked(outputDir) {
		over = r.doneLocked()
		r.cut = !over
		return r.cut, over
	}
	if throttled {
		r.movedAt = time.Now()
	}
	r.cut = r.stalledLocked()
	return r.cut, false
}

// stalledLocked reports whether FFmpeg waits for the second input. A source can
// accept one reader and keep the next one waiting, from the start or from
// anywhere in the file, and FFmpeg does not go on without it.
//
// FFmpeg also leaves the input alone for as long as it is ahead of the video.
// Pictures come out all that time, unless the first one is still being decoded.
// No picture and no packet means that it is stuck. The input being read to the
// end of the file does not look like that either: all of it is reported.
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
	info, err := os.Stat(filepath.Join(outputDir, segmentFilename(number, r.run)))
	kept := r.kept[number]
	return err == nil && (kept == nil || !sameManifestFile(info, kept))
}

// drop reports whether a run that was not stopped by the session failed to read
// the track to its end, and remembers it for the requests that wait for the run.
// A run that failed before it read any of the track counts too, whatever failed:
// if it was something else, the next run fails for that.
func (r *shortAudioRead) drop(waitErr error, demuxError bool) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dropped = demuxError || r.cut || !r.doneLocked() && (waitErr == nil || !r.reported)
	return r.dropped
}

// retryDroppedStart starts FFmpeg again, without silence, when the run that a
// caller waits on was dropped before it was ready. It reports whether there is
// something to wait for. A run without silence is never dropped, so there is one
// such attempt.
func (s *TranscodeSession) retryDroppedStart(ctx context.Context) bool {
	s.mu.Lock()
	read, opts, closing := s.shortAudioRead, s.opts, s.closing
	s.mu.Unlock()
	if !read.wasDropped() || closing {
		return false
	}
	read.mu.Lock()
	claimed := !read.retried
	read.retried = true
	read.mu.Unlock()
	if !claimed {
		return true // another caller's attempt
	}
	err := s.restart(ctx, opts.SeekSeconds, opts.StartSegmentNumber, opts.StreamOriginSeconds, opts.CopySeekAnchorResolved)
	if err != nil {
		s.mu.Lock()
		if s.shortAudioRead == read {
			s.shortAudioRead = nil // ends the other callers' wait
		}
		s.mu.Unlock()
	}
	return err == nil
}

// shortAudioDropCount lets a request that waits for a segment see that the run
// it waited for was dropped, also when another request has replaced it since.
func (s *TranscodeSession) shortAudioDropCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shortAudioDrops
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

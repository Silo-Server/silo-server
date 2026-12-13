package playback

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A player that fetches an HLS playlist in order over parallel connections
// asks for a few segments past the one it is about to play. Roku requests up
// to five at once, and they can reach the server up to two places out of
// order. When the encoder is behind the player, those requests land past the
// window a request waits in (maxSequentialMissingSegments). Restarting FFmpeg
// at the farthest one strands the nearer ones: the new run starts past them,
// their waits time out, and the player's retry restarts FFmpeg again.
//
// An encoded session therefore tells a prefetch from a seek (prefetchWaits).
// A request past the window waits for the running FFmpeg when a request for
// one of the segments just before it is already waiting, or when it lands
// within prefetchReorderSegments of the highest segment requested from this
// run and FFmpeg, at the rate it is writing segments, reaches it within
// activeSegmentWait. Any other request past the window is a seek, and
// restarts FFmpeg at once as before. A restart starts at the lowest segment
// of the run of requests waiting just below the one it is for
// (lowestWaitingSegment), so it never strands them.
//
// Copy-video sessions keep their own windows.

// prefetchReorderSegments is how far past the highest segment a player has
// requested its next in-order request can land, and how far below a request
// another of the same fetch can be waiting.
const prefetchReorderSegments = 3

// productionRateSegments is how many of the running FFmpeg's newest segments
// measure how fast it writes them.
const productionRateSegments = 4

// noteSegmentRequest records a request for media segment segNum.
func (s *TranscodeSession) noteSegmentRequest(segNum int) {
	s.mu.Lock()
	s.requestFrontier = max(s.requestFrontier, segNum)
	s.mu.Unlock()
}

// awaitSegment counts a request as waiting for media segment segNum, or
// restarting FFmpeg for it, until the returned func is called.
func (s *TranscodeSession) awaitSegment(segNum int) func() {
	s.mu.Lock()
	if s.segmentWaiters == nil {
		s.segmentWaiters = make(map[int]int)
	}
	s.segmentWaiters[segNum]++
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		s.segmentWaiters[segNum]--
		if s.segmentWaiters[segNum] <= 0 {
			delete(s.segmentWaiters, segNum)
		}
		s.mu.Unlock()
	}
}

// lowestWaitingSegment returns the lowest segment of the run of requests
// waiting just below segNum, each within prefetchReorderSegments of the next,
// or segNum when none is.
func (s *TranscodeSession) lowestWaitingSegment(segNum int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.waitingRunEndLocked(segNum, -1)
}

// waitingRunEndLocked follows the run of requests waiting next to segNum,
// each within prefetchReorderSegments of the next, below it (dir -1) or above
// it (dir 1), and returns the run's last segment, or segNum when none is.
func (s *TranscodeSession) waitingRunEndLocked(segNum, dir int) int {
	end := segNum
	for gap := 1; gap <= prefetchReorderSegments; gap++ {
		if s.segmentWaiters[end+dir*gap] > 0 {
			end += dir * gap
			gap = 0
		}
	}
	return end
}

// prefetchWaits reports whether a request for segNum of an encoded session,
// past the window the running FFmpeg is about to write, is part of the
// player's in-order fetch and waits for FFmpeg rather than restarting it.
// Restarting FFmpeg can't serve the player sooner while it waits for an
// earlier segment, so such a request always waits while FFmpeg is writing.
// One without a request waiting below it continues the fetch only within
// prefetchReorderSegments of the highest segment requested, and waits only
// if FFmpeg reaches it within the wait: past that, a restart there is the
// faster way to it.
//
// A segment at or behind the running FFmpeg's head is never one: FFmpeg has
// passed it and won't write it again.
func (s *TranscodeSession) prefetchWaits(segNum int, progress SegmentProgress, now time.Time) bool {
	if !progress.Running || segNum <= progress.ProducedHead || segNum < progress.StartSegmentNumber ||
		s.IsCopyVideo() || s.producedOutputStale(segNum, progress, now) {
		return false
	}
	waitingBelow, nearFrontier := s.fetchNear(segNum)
	if waitingBelow {
		return true
	}
	if !nearFrontier {
		return false
	}
	return time.Duration(segNum-progress.ProducedHead)*s.productionInterval(progress) <= activeSegmentWait
}

// fetchNear reports whether a request is waiting just below segNum, and
// whether segNum lands within prefetchReorderSegments of the highest segment
// requested from the running FFmpeg: the two ways a request continues the
// player's fetch.
func (s *TranscodeSession) fetchNear(segNum int) (waitingBelow, nearFrontier bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.waitingRunEndLocked(segNum, -1) < segNum, segNum <= s.requestFrontier+prefetchReorderSegments
}

// productionInterval is how long the running FFmpeg takes to write a
// segment: the time between its newest segment and one up to
// productionRateSegments before it, or the segment duration (real time)
// until it has written two.
func (s *TranscodeSession) productionInterval(progress SegmentProgress) time.Duration {
	realTime := time.Duration(progress.SegmentDuration) * time.Second
	span := min(productionRateSegments, progress.ProducedHead-progress.StartSegmentNumber)
	if span < 1 || progress.LastProducedAt.IsZero() {
		return realTime
	}
	earlier, err := os.Stat(filepath.Join(s.outputDir, segmentFilename(progress.ProducedHead-span, s.Opts())))
	if err != nil || earlier.ModTime().Before(progress.GenerationStartedAt) {
		return realTime
	}
	return progress.LastProducedAt.Sub(earlier.ModTime()) / time.Duration(span)
}

// belowRestartStart reports whether segNum of an encoded session lies just
// below the segment the restart under way starts FFmpeg at, within
// prefetchReorderSegments: a request of the same parallel fetch as the one
// that restarted FFmpeg.
func (s *TranscodeSession) belowRestartStart(segNum int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.restarting == nil || strings.EqualFold(s.opts.TargetCodecVideo, "copy") {
		return false
	}
	start := s.restarting.startSegment
	return segNum < start && segNum >= start-prefetchReorderSegments
}

// encodedRunCoversSince reports whether a request that decided to restart
// FFmpeg for segNum, while the run started at seenGeneration was running, no
// longer needs to: the segment is on disk (no request can open one while a
// restart is under way), or a newer run writes it soon enough that the
// request waits for it, as a request deciding now would.
func (s *TranscodeSession) encodedRunCoversSince(segNum int, seenGeneration time.Time) bool {
	if info, err := os.Stat(filepath.Join(s.outputDir, segmentFilename(segNum, s.Opts()))); err == nil && info.Size() > 0 {
		return true
	}
	decision := s.SegmentRecoveryDecision(segNum, time.Now())
	return !decision.Progress.GenerationStartedAt.Equal(seenGeneration) &&
		decision.Wait && !decision.Progress.Restarting
}

// videoPrefetchWaits reports whether a video request for segNum, past the
// window the running FFmpeg is about to write, would wait for it as part of
// the player's prefetch rather than restart it (prefetchWaits). Subtitle
// rendition segments follow their video segment.
func (s *TranscodeSession) videoPrefetchWaits(segNum int) bool {
	if s.IsCopyVideo() {
		return false
	}
	// A subtitle request polls while it waits. Most far ahead of FFmpeg have
	// no video request near them, and those skip reading FFmpeg's playlist.
	if waitingBelow, nearFrontier := s.fetchNear(segNum); !waitingBelow && !nearFrontier {
		return false
	}
	now := time.Now()
	return s.prefetchWaits(segNum, s.SegmentProgress(now), now)
}

// producedOutputStale reports when to restart a running encoder.
// A slow encode can take longer than the usual stale window to write one
// segment. Allow two measured intervals plus grace, but never extend the
// window beyond the time a request waits for the segment.
func (s *TranscodeSession) producedOutputStale(segNum int, progress SegmentProgress, now time.Time) bool {
	age := now.Sub(progress.LastProducedAt)
	if progress.ProducedHead < progress.StartSegmentNumber || age <= staleProducedWindow(progress.SegmentDuration) {
		return false
	}
	if age > activeSegmentWait || s.IsCopyVideo() {
		return true
	}
	// Beyond the next segment keep the original seek behavior unless
	// restarting would interrupt a request waiting just below this one.
	if segNum > progress.ProducedHead+1 {
		return s.lowestWaitingSegment(segNum) == segNum
	}
	// This request already registered itself. Give an earlier request for
	// the same segment its full wait even if the encoder just slowed down.
	s.mu.Lock()
	duplicate := s.segmentWaiters[segNum] > 1
	s.mu.Unlock()
	if duplicate {
		return false
	}
	// The first segment after startup or a seek gives no rate estimate.
	// Allow one full wait for the next segment before declaring a stall.
	return progress.ProducedHead > progress.StartSegmentNumber &&
		age > 2*s.productionInterval(progress)+segmentWaitGrace
}

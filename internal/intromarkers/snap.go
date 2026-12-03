package intromarkers

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/Silo-Server/silo-server/internal/mediasample"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Boundary snapping.
//
// The audio comparison places an edge where the *sound* changes, and that is
// usually a fraction of a second away from the picture's cut: the title card
// ends on a hard cut back to the story, and the credits begin on a cut to the
// roll. A skip a few seconds wide is not a fault, but the frame an edge lands
// on is the one the player shows, and an intro that ends in the middle of the
// last title card — or four seconds into the episode — reads as approximate.
//
// Two pieces of evidence place the cut exactly, and both are already at hand:
// an authored chapter that names the segment (the release says where its
// opening and its credits begin), and the picture itself, where a cut is a
// change of mean luma and saturation between the sampled keyframes around the
// edge. A snap only ever moves an edge a short way, and only onto an
// unambiguous mark; an edge with no evidence near it keeps the time the
// comparison placed.
const (
	// snapChapterSeconds is how far a boundary may move onto a chapter edge
	// that does not name the segment: a chapter is a release's own mark and
	// the comparison lands within a few frames of it.
	snapChapterSeconds = 2.5
	// snapChapterLabelSeconds is the reach onto a chapter whose title names
	// the segment ("Intro", "Opening", "End Credits"). An authored title is
	// worth more than a bare boundary: a cold open of five minutes still
	// starts where the chapter titled "Opening" starts.
	snapChapterLabelSeconds = 8.0
	// snapFrameRadiusSeconds is how far a boundary may move onto a picture
	// cut, and snapFrameStepSeconds the sampling step inside that radius.
	snapFrameRadiusSeconds = 3.0
	snapFrameStepSeconds   = 0.5
	// snapFrameMinimumDelta is the least change of mean luma plus half the
	// change of mean saturation, on the 8-bit scale signalstats reports, that
	// counts as a cut. A dissolve moves the picture less between any two
	// frames than a cut does.
	snapFrameMinimumDelta = 18.0
	// snapFrameWidth is the width the statistics are measured at: a cut's
	// mean is stable well below the source's size.
	snapFrameWidth = 320
	// snapShortestSeconds is the shortest span a snapped intro may keep.
	snapShortestSeconds = 5.0
)

// frameSampler measures picture statistics at given media times. The
// ChromaprintExtractor implements it.
type frameSampler interface {
	SampleFrames(ctx context.Context, candidate Candidate, times []float64) ([]mediasample.FrameStats, error)
}

// frameDelta is the change of the picture between two sampled keyframes, at
// the time of the later one.
type frameDelta struct {
	Seconds float64
	Delta   float64
}

// frameDeltas returns the picture's changes between consecutive samples, in
// time order. Several requested times share a keyframe, so equal times are
// dropped.
func frameDeltas(frames []mediasample.FrameStats) []frameDelta {
	ordered := append([]mediasample.FrameStats(nil), frames...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Seconds < ordered[j].Seconds })
	deltas := make([]frameDelta, 0, len(ordered))
	for i := 1; i < len(ordered); i++ {
		previous, current := ordered[i-1], ordered[i]
		if current.Seconds <= previous.Seconds {
			continue
		}
		delta := math.Abs(float64(current.YAvg)-float64(previous.YAvg)) +
			math.Abs(float64(current.SatAvg)-float64(previous.SatAvg))/2
		deltas = append(deltas, frameDelta{Seconds: current.Seconds, Delta: delta})
	}
	return deltas
}

// singleCut returns the time of the only cut within radius of value, and
// whether there was exactly one. A window with two cuts does not say which
// one the edge belongs to — a title sequence cuts every few seconds — and a
// guess there is worse than the time the comparison placed. One cut in reach
// is unambiguous: the edge is on it.
func singleCut(deltas []frameDelta, value, radius float64) (float64, bool) {
	best, bestDelta := 0.0, 0.0
	count := 0
	for _, delta := range deltas {
		if delta.Delta < snapFrameMinimumDelta || math.Abs(delta.Seconds-value) > radius {
			continue
		}
		if count > 0 && math.Abs(delta.Seconds-best) < snapFrameStepSeconds {
			// Two samples of the same cut.
			if delta.Delta > bestDelta {
				best, bestDelta = delta.Seconds, delta.Delta
			}
			continue
		}
		count++
		if count == 1 || delta.Delta > bestDelta {
			best, bestDelta = delta.Seconds, delta.Delta
		}
	}
	return best, count == 1
}

// snapToChapter moves one boundary onto the nearest chapter edge, preferring a
// chapter whose title names the kind the boundary belongs to. It returns the
// value unchanged when no chapter is in reach.
func snapToChapter(value float64, chapters []models.MediaChapter, named func(string) bool) float64 {
	best, bestDistance, bestNamed, found := value, 0.0, false, false
	consider := func(boundary float64, isNamed bool) {
		distance := math.Abs(boundary - value)
		reach := snapChapterSeconds
		if isNamed {
			reach = snapChapterLabelSeconds
		}
		if distance > reach || distance == 0 {
			return
		}
		switch {
		case isNamed && !bestNamed:
		case isNamed == bestNamed && (!found || distance < bestDistance):
		default:
			return
		}
		best, bestDistance, bestNamed, found = boundary, distance, isNamed, true
	}
	for _, chapter := range chapters {
		isNamed := named != nil && named(strings.TrimSpace(chapter.Title))
		consider(chapter.StartSeconds, isNamed)
		consider(chapter.EndSeconds, isNamed)
	}
	return best
}

// snapIntroEdges moves an intro's edges onto the release's own chapter edges
// when it has them, then onto the picture's cuts.
func (a *Analyzer) snapIntroEdges(ctx context.Context, candidate Candidate, segment Segment) Segment {
	if segment.End <= segment.Start {
		return segment
	}
	if len(candidate.Chapters) > 0 {
		segment.Start = snapToChapter(segment.Start, candidate.Chapters, isIntroChapterTitle)
		segment.End = snapToChapter(segment.End, candidate.Chapters, isIntroChapterTitle)
	}
	if !candidate.hasVideo() || a.frameSampler == nil {
		return segment
	}
	times := snapSampleTimes(segment.Start, segment.End)
	if len(times) == 0 {
		return segment
	}
	frames, err := a.frameSampler.SampleFrames(ctx, candidate, times)
	if err != nil {
		if a.logger != nil {
			a.logger.DebugContext(ctx, "intro edge frames unavailable", "file_id", candidate.FileID, "error", err)
		}
		return segment
	}
	deltas := frameDeltas(frames)
	start, end := segment.Start, segment.End
	if start > 0 {
		if cut, ok := singleCut(deltas, start, snapFrameRadiusSeconds); ok {
			start = cut
		}
	}
	if cut, ok := singleCut(deltas, end, snapFrameRadiusSeconds); ok {
		end = cut
	}
	if end-start < snapShortestSeconds {
		return segment
	}
	segment.Start, segment.End = start, end
	return segment
}

// episodeCreditsChapterTitle names the credits of an episode's chapters; a
// movie's "Ending" can be its final scene, so it is not read here.
func episodeCreditsChapterTitle(title string) bool {
	return isCreditsChapterTitle(title, false)
}

// snapCreditsStart moves a placed credits start onto the release's chapter or
// onto the picture's cut, using the tail keyframes the credits pass already
// measured.
func (a *Analyzer) snapCreditsStart(candidate Candidate, segment Segment, frames []mediasample.FrameStats) Segment {
	if segment.Start <= 0 {
		return segment
	}
	start := segment.Start
	if len(candidate.Chapters) > 0 {
		start = snapToChapter(start, candidate.Chapters, episodeCreditsChapterTitle)
	}
	if cut, ok := singleCut(frameDeltas(frames), start, snapFrameRadiusSeconds); ok {
		start = cut
	}
	if candidate.DurationSeconds > 0 && start >= candidate.DurationSeconds {
		return segment
	}
	segment.Start = start
	return segment
}

// SampleFrames measures the picture at each time: the keyframe at or before
// it, cropped and scaled the way the tail pass crops, with the statistics a
// cut is measured from. It is one ffmpeg run per call, decoding keyframes
// only.
func (e *ChromaprintExtractor) SampleFrames(ctx context.Context, candidate Candidate, times []float64) ([]mediasample.FrameStats, error) {
	if !candidate.hasVideo() || len(times) == 0 {
		return nil, nil
	}
	req := mediasample.Request{
		Input:   candidate.FilePath,
		Samples: &mediasample.Samples{Seconds: times},
		Stats: &mediasample.StatsOutput{
			CropWidth:  tailCropWidth,
			CropHeight: tailCropHeight,
			Width:      snapFrameWidth,
		},
		Threads:       1,
		Background:    backgroundAnalysis(ctx),
		VideoBitDepth: mediasample.VideoBitDepthHint(candidate.VideoBitDepth),
	}
	result, err := runAnalysis(ctx, e.config, e.tailRunner(ctx, &req), req)
	if err != nil {
		return nil, fmt.Errorf("sampling the picture of file %d: %w", candidate.FileID, err)
	}
	return result.Frames, nil
}

// snapSampleTimes lists the times to sample around an intro's two edges: one
// step either side of each, so a cut inside the radius is seen.
func snapSampleTimes(start, end float64) []float64 {
	seen := map[float64]struct{}{}
	var times []float64
	add := func(centre float64) {
		if centre <= 0 {
			return
		}
		first := math.Max(0, centre-snapFrameRadiusSeconds)
		for at := first; at <= centre+snapFrameRadiusSeconds; at += snapFrameStepSeconds {
			rounded := math.Round(at*100) / 100
			if _, ok := seen[rounded]; ok {
				continue
			}
			seen[rounded] = struct{}{}
			times = append(times, rounded)
		}
	}
	add(start)
	add(end)
	sort.Float64s(times)
	return times
}

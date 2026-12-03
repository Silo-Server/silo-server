package intromarkers

import (
	"context"
	"math"
	"testing"

	"github.com/Silo-Server/silo-server/internal/mediasample"
	"log/slog"
)

// cutAt returns frames whose only change is a cut at seconds, so a boundary
// within the snap radius of it lands on it.
func cutAt(seconds, from, change float64) []mediasample.FrameStats {
	return []mediasample.FrameStats{
		{Seconds: seconds - 0.6, YAvg: float32(from)},
		{Seconds: seconds, YAvg: float32(from + change)},
	}
}

// seasonWithSharedIntro is two episodes that share the same audio at different
// offsets, which is what places an intro by comparison.
func seasonWithSharedIntro(t *testing.T) ([]Candidate, map[int]*Fingerprint) {
	t.Helper()
	cfg := DefaultConfig("ffmpeg")
	shared := randomPoints(400, 5600, 1)
	sharedAt := map[int]int{1: 100, 2: 107}
	var season []Candidate
	fingerprints := map[int]*Fingerprint{}
	for id := 1; id <= 2; id++ {
		candidate := Candidate{FileID: id, EpisodeID: "ep" + string(rune('0'+id)), EpisodeNumber: id, SeasonID: "season1", MediaFolderID: 7,
			FileHash: "hash" + string(rune('0'+id)), FileSize: int64(id), DurationSeconds: 1422, CodecVideo: "h264"}
		season = append(season, candidate)
		fingerprints[id] = cachedFingerprint(candidate, cfg, pointsSharing(900, uint64(id), shared, sharedAt[id]))
	}
	return season, fingerprints
}

func runSeason(t *testing.T, season []Candidate, fingerprints map[int]*Fingerprint, frames frameSampler) []MarkerPatch {
	t.Helper()
	repo := &fakeIntroRepository{enabledLibraries: 1, eligibleCandidates: season, fingerprints: fingerprints}
	analyzer := &Analyzer{repo: repo, extractor: &fakeFingerprintExtractor{}, frameSampler: frames, config: DefaultConfig("ffmpeg"), logger: slog.New(slog.DiscardHandler)}
	if _, err := analyzer.RunEpisodes(context.Background(), EpisodeMarkerKinds{Intro: true}, func(float64, string) {}); err != nil {
		t.Fatalf("RunEpisodes: %v", err)
	}
	return repo.patches
}

// A placed intro edge lands a few frames from the picture's cut, and snapping
// moves it onto the cut when that cut is the only one in reach.
func TestIntroEdgeSnapsOntoTheOnlyCutInReach(t *testing.T) {
	season, fingerprints := seasonWithSharedIntro(t)
	placed := runSeason(t, season, fingerprints, nil)
	if len(placed) == 0 {
		t.Fatal("the season placed no intro without snapping")
	}

	cuts := &edgeCutSampler{offset: -0.4}
	snapped := runSeason(t, season, fingerprints, cuts)
	if len(snapped) != len(placed) {
		t.Fatalf("patches %d, want %d", len(snapped), len(placed))
	}
	moved := 0
	for i, patch := range snapped {
		if math.Abs(patch.Start-(placed[i].Start+cuts.offset)) < 0.06 {
			moved++
		}
		if patch.End != placed[i].End {
			t.Fatalf("end moved from %v to %v; only the start had a cut near it", placed[i].End, patch.End)
		}
	}
	if moved != len(placed) {
		t.Fatalf("%d of %d intros snapped onto the cut, want all", moved, len(placed))
	}
}

// Two cuts within the radius do not say which one the edge is on, so the edge
// keeps the time the comparison placed.
func TestIntroEdgeStaysWhenTwoCutsAreInReach(t *testing.T) {
	season, fingerprints := seasonWithSharedIntro(t)
	placed := runSeason(t, season, fingerprints, nil)
	if len(placed) == 0 {
		t.Fatal("the season placed no intro without snapping")
	}
	ambiguous := runSeason(t, season, fingerprints, &edgeCutSampler{offset: -0.4, second: 1.2})
	for i, patch := range ambiguous {
		if patch.Start != placed[i].Start || patch.End != placed[i].End {
			t.Fatalf("patch %+v moved from %+v with two cuts in reach", patch, placed[i])
		}
	}
}

// edgeCutSampler reports a cut a fixed distance from the first asked time, and
// optionally a second one so that the window is ambiguous.
type edgeCutSampler struct {
	offset float64
	second float64
}

func (s *edgeCutSampler) SampleFrames(_ context.Context, _ Candidate, times []float64) ([]mediasample.FrameStats, error) {
	if len(times) == 0 {
		return nil, nil
	}
	first := times[0]
	frames := cutAt(first+3+s.offset, 20, 60)
	if s.second != 0 {
		frames = append(frames, cutAt(first+3+s.offset+s.second, 20, 60)...)
	}
	return frames, nil
}

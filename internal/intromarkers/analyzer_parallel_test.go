package intromarkers

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/mediasample"
)

// failingExtractor fails the listed files and finds no audio in the rest.
type failingExtractor struct{ errFor map[int]error }

func (failingExtractor) Preflight(context.Context) error { return nil }

func (e failingExtractor) Extract(_ context.Context, candidate Candidate) (Fingerprint, bool, error) {
	return Fingerprint{}, false, e.errFor[candidate.FileID]
}

func (e failingExtractor) ExtractCredits(ctx context.Context, candidate Candidate) (Fingerprint, bool, error) {
	return e.Extract(ctx, candidate)
}

func TestSetWorkersResizesTheFFmpegLimit(t *testing.T) {
	analyzer := &Analyzer{config: DefaultConfig("ffmpeg"), ffmpegSlots: mediasample.NewLimiter(2), workers: 2}

	// An extraction started under the old limit releases that limit.
	release, err := analyzer.acquireFFmpeg(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	analyzer.SetWorkers(3)
	release()
	if got := analyzer.workerCount(); got != 3 {
		t.Fatalf("workerCount() = %d, want 3", got)
	}
	var releases []func()
	for range 3 {
		r, err := analyzer.acquireFFmpeg(context.Background())
		if err != nil {
			t.Fatalf("acquire under the new limit: %v", err)
		}
		releases = append(releases, r)
	}
	busy, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := analyzer.acquireFFmpeg(busy); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("fourth acquire = %v, want it to wait at the 3-slot limit", err)
	}
	for _, r := range releases {
		r()
	}

	analyzer.SetWorkers(0)
	if got := analyzer.workerCount(); got != DefaultDetectionWorkers {
		t.Fatalf("workerCount() after SetWorkers(0) = %d, want the default %d", got, DefaultDetectionWorkers)
	}
}

type syntheticSeasonExtractor struct {
	mu           sync.Mutex
	pointsByFile map[int][]uint32
	extractCalls int
}

func (*syntheticSeasonExtractor) Preflight(context.Context) error { return nil }

func (e *syntheticSeasonExtractor) Extract(_ context.Context, candidate Candidate) (Fingerprint, bool, error) {
	e.mu.Lock()
	e.extractCalls++
	points := e.pointsByFile[candidate.FileID]
	e.mu.Unlock()
	return Fingerprint{
		MediaFileID:           candidate.FileID,
		FileHash:              candidate.FileHash,
		FileSize:              candidate.FileSize,
		DurationSeconds:       candidate.DurationSeconds,
		WindowEndSeconds:      300,
		AlgorithmVersion:      AlgorithmVersion,
		ConfigHash:            DefaultConfig("ffmpeg").ConfigHash(),
		FingerprintFormat:     ChromaprintFormat,
		SampleDurationSeconds: DefaultPointHopSeconds,
		Points:                points,
	}, true, nil
}

func (e *syntheticSeasonExtractor) ExtractCredits(ctx context.Context, candidate Candidate) (Fingerprint, bool, error) {
	return e.Extract(ctx, candidate)
}

// Playback-triggered analysis still uses the reserved interactive limiter slot
// (completing while the sole shared slot is held) and matches sibling episodes
// in the season to produce intro markers.
func TestPlaybackPriorityKeepsReservedSlotAndSiblingMatching(t *testing.T) {
	left := make([]uint32, 700)
	right := make([]uint32, 700)
	for i := range left {
		left[i] = 0xAAAAAAAA ^ uint32(i)
		right[i] = 0x55555555 ^ uint32(i*3)
	}
	for i := 40; i < 320; i++ {
		point := uint32((i * 17) + 12345)
		left[i] = point
		right[i+160] = point
	}

	ep1 := Candidate{
		FileID: 1, EpisodeID: "ep1", EpisodeNumber: 1, SeasonID: "season1", MediaFolderID: 7,
		FilePath: "/media/show/S01E01.mkv", FileHash: "h1", FileSize: 100, DurationSeconds: 1200, CodecAudio: "aac",
	}
	ep2 := Candidate{
		FileID: 2, EpisodeID: "ep2", EpisodeNumber: 2, SeasonID: "season1", MediaFolderID: 7,
		FilePath: "/media/show/S01E02.mkv", FileHash: "h2", FileSize: 200, DurationSeconds: 1200, CodecAudio: "aac",
	}
	repo := &fakeIntroRepository{
		episodeCandidates: map[string][]Candidate{"ep1": {ep1}},
		groupCandidates: map[string][]Candidate{
			groupKey(7, "season1", ep1.AnalysisGroupKey()): {ep1, ep2},
		},
	}
	extractor := &syntheticSeasonExtractor{pointsByFile: map[int][]uint32{1: left, 2: right}}
	analyzer := &Analyzer{
		repo:        repo,
		extractor:   extractor,
		config:      DefaultConfig("ffmpeg"),
		logger:      slog.New(slog.DiscardHandler),
		workers:     1,
		ffmpegSlots: mediasample.NewLimiter(1),
	}

	// Hold the sole shared slot so AnalyzeEpisodeForPlayback can only complete
	// by taking the reserved interactive slot.
	releaseShared, err := analyzer.acquireFFmpeg(context.Background())
	if err != nil {
		t.Fatalf("acquire shared slot: %v", err)
	}
	defer releaseShared()

	ctx, cancel := context.WithTimeout(WithPlaybackPriority(t.Context()), 2*time.Second)
	defer cancel()
	summary, err := analyzer.AnalyzeEpisodeForPlayback(ctx, "ep1", EpisodeMarkerKinds{Intro: true})
	if err != nil {
		t.Fatalf("AnalyzeEpisodeForPlayback: %v", err)
	}
	if summary.FingerprintsComputed != 2 || extractor.extractCalls != 2 {
		t.Fatalf("fingerprints computed=%d extractCalls=%d, want 2/2", summary.FingerprintsComputed, extractor.extractCalls)
	}
	if summary.ChromaprintMarkersWritten < 1 || len(repo.patches) < 1 {
		t.Fatalf("ChromaprintMarkersWritten=%d saved patches=%d, want >= 1 (matched against sibling episode)", summary.ChromaprintMarkersWritten, len(repo.patches))
	}
	var matchedPlayed bool
	for _, patch := range repo.patches {
		if patch.Algorithm != ChromaprintAlgorithm || patch.End-patch.Start < 30 {
			t.Fatalf("unexpected intro marker patch: %+v", patch)
		}
		if patch.FileID == ep1.FileID {
			matchedPlayed = true
		}
	}
	if !matchedPlayed {
		t.Fatalf("no Chromaprint intro marker saved for played file %d; patches=%+v", ep1.FileID, repo.patches)
	}
}

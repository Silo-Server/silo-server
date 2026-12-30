package intromarkers

import (
	"context"
	"log/slog"
	"sync"
	"testing"

	"github.com/Silo-Server/silo-server/internal/mediaartifact"
	"github.com/Silo-Server/silo-server/internal/mediasample"
	"github.com/Silo-Server/silo-server/internal/models"
)

// fakeMovieSampler answers movie tail passes with text on black over the
// last ten minutes of each movie, sampled every three seconds.
type fakeMovieSampler struct {
	mu        sync.Mutex
	preflight error
	errs      map[int]error
	// noFrames answers every tail pass cleanly without a frame.
	noFrames bool
	silences []mediasample.Interval
	// silenceErr fails every silence read.
	silenceErr error
	tails      []int
	windows    []fingerprintWindow
	// onSample runs on every tail pass.
	onSample func()
	// onSilences runs on every silence read.
	onSilences func()
}

func (f *fakeMovieSampler) PreflightMovieTail(context.Context) error { return f.preflight }

func (f *fakeMovieSampler) SampleMovieTail(_ context.Context, candidate Candidate) (creditsTail, error) {
	f.mu.Lock()
	f.tails = append(f.tails, candidate.FileID)
	onSample := f.onSample
	err := f.errs[candidate.FileID]
	f.mu.Unlock()
	if onSample != nil {
		onSample()
	}
	if err != nil || f.noFrames {
		return creditsTail{}, err
	}
	var frames []mediasample.FrameStats
	for _, at := range movieTailSamples(movieTailWindow(candidate)) {
		frame := stats(5, 20, 40, [5]float32{16, 40, 80, 120, 230}, [4]float32{2, 20, 40, 80})
		if at >= candidate.DurationSeconds-600 {
			frame = stats(99, 99, 99, [5]float32{16, 16, 18, 16, 200}, [4]float32{})
		}
		frame.Seconds = at
		frames = append(frames, frame)
	}
	return creditsTail{Frames: frames}, nil
}

func (f *fakeMovieSampler) SampleMovieSilences(_ context.Context, _ Candidate, window fingerprintWindow) ([]mediasample.Interval, error) {
	f.mu.Lock()
	f.windows = append(f.windows, window)
	onSilences, silences, err := f.onSilences, f.silences, f.silenceErr
	f.mu.Unlock()
	if onSilences != nil {
		onSilences()
	}
	return silences, err
}

func (f *fakeMovieSampler) tailCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.tails)
}

func movieCandidate(fileID int, duration float64) Candidate {
	return Candidate{
		FileID: fileID, ContentID: "movie", MediaFolderID: 2, FilePath: "/media/movie.mkv", FileHash: "hash",
		FileSize: int64(fileID), DurationSeconds: duration, CodecVideo: "hevc", CodecAudio: "truehd",
	}
}

func movieAnalyzer(repo *fakeIntroRepository, sampler *fakeMovieSampler) *Analyzer {
	return &Analyzer{
		repo: repo, extractor: &fakeFingerprintExtractor{}, movieSampler: sampler, config: DefaultConfig("ffmpeg"),
		node: "node-a", logger: slog.New(slog.DiscardHandler),
	}
}

func creditsPatches(repo *fakeIntroRepository) []MarkerPatch {
	repo.mu.Lock()
	defer repo.mu.Unlock()
	var credits []MarkerPatch
	for _, patch := range repo.patches {
		if patch.Kind == kindCredits {
			credits = append(credits, patch)
		}
	}
	return credits
}

func TestRunPlacesMovieCreditsFromVideo(t *testing.T) {
	movie := movieCandidate(10, 7200)
	repo := &fakeIntroRepository{enabledLibraries: 1, movieCandidates: []Candidate{movie}}
	sampler := &fakeMovieSampler{silences: []mediasample.Interval{{Start: 6597.5, End: 6598.5}}}
	analyzer := movieAnalyzer(repo, sampler)

	summary, err := analyzer.Run(context.Background(), allMarkerKinds, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if summary.MoviesConsidered != 1 || summary.MovieCreditsMarkersWritten != 1 || summary.CreditsTailScansComputed != 1 || summary.MovieBudgetExhausted {
		t.Fatalf("summary %+v, want one movie placed by video", summary)
	}
	credits := creditsPatches(repo)
	// Text from 6600 s, and a silence ending at 6598.5 s between the last
	// story keyframe (6597 s) and it.
	if len(credits) != 1 || credits[0].Start != 6598.5 || credits[0].End != 7200 ||
		credits[0].Algorithm != CreditsVideoAlgorithm || credits[0].Source != models.MarkerSourceScanner {
		t.Fatalf("credits patches %+v", credits)
	}
	if len(sampler.windows) != 1 || sampler.windows[0] != (fingerprintWindow{Start: 6590, End: 6602}) {
		t.Fatalf("silence windows %+v, want one around the video start", sampler.windows)
	}
	artifact := repo.artifact(10, ArtifactKindCreditsTail)
	if artifact.Status != mediaartifact.StatusComplete || artifact.Key != movieCreditsTailKey() || artifact.ItemCount != 300 ||
		artifact.WindowStartSeconds != 6300 || artifact.WindowEndSeconds != 7200 {
		t.Fatalf("movie tail artifact %+v", artifact)
	}

	// Playback analysis of the same file reuses the stored tail.
	summary, err = analyzer.AnalyzeMovieFile(WithPlaybackPriority(context.Background()), 10)
	if err != nil {
		t.Fatalf("AnalyzeMovieFile: %v", err)
	}
	if sampler.tailCount() != 1 || summary.CreditsTailCacheHits != 1 || summary.MovieCreditsMarkersWritten != 1 {
		t.Fatalf("%d tail passes, summary %+v; want the cached tail", sampler.tailCount(), summary)
	}
}

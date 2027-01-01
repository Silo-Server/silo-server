package intromarkers

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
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

type recordingExtractor struct {
	mu          sync.Mutex
	fileIDs     []int
	interactive []bool
}

func (*recordingExtractor) Preflight(context.Context) error { return nil }

func (e *recordingExtractor) Extract(ctx context.Context, candidate Candidate) (Fingerprint, bool, error) {
	e.mu.Lock()
	e.fileIDs = append(e.fileIDs, candidate.FileID)
	e.interactive = append(e.interactive, mediasample.Interactive(ctx))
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
		Points:                []uint32{1, 2, 3, 4},
	}, true, nil
}

func (e *recordingExtractor) ExtractCredits(ctx context.Context, candidate Candidate) (Fingerprint, bool, error) {
	return e.Extract(ctx, candidate)
}

// Lazy on-playback marker analysis retains the reserved interactive limiter
// slot and full sibling-episode season matching while background runs wait on
// shared slots.
func TestPlaybackPriorityKeepsReservedSlotAndSiblingMatching(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ep1 := Candidate{
			FileID: 1, EpisodeID: "ep1", EpisodeNumber: 1, SeasonID: "season1", MediaFolderID: 7,
			FilePath: "/media/show/S01E01.mkv", FileHash: "h1", FileSize: 100, DurationSeconds: 1500, CodecAudio: "aac",
		}
		ep2 := Candidate{
			FileID: 2, EpisodeID: "ep2", EpisodeNumber: 2, SeasonID: "season1", MediaFolderID: 7,
			FilePath: "/media/show/S01E02.mkv", FileHash: "h2", FileSize: 200, DurationSeconds: 1500, CodecAudio: "aac",
		}
		repo := &fakeIntroRepository{
			episodeCandidates: map[string][]Candidate{"ep1": {ep1}},
			groupCandidates: map[string][]Candidate{
				groupKey(7, "season1", ep1.AnalysisGroupKey()): {ep1, ep2},
			},
		}
		extractor := &recordingExtractor{}
		analyzer := &Analyzer{
			repo:        repo,
			extractor:   extractor,
			config:      DefaultConfig("ffmpeg"),
			logger:      slog.New(slog.DiscardHandler),
			workers:     1,
			ffmpegSlots: mediasample.NewLimiter(1),
		}

		// A background scan holds the sole shared slot.
		releaseShared, err := analyzer.acquireFFmpeg(context.Background())
		if err != nil {
			t.Fatalf("acquire shared slot: %v", err)
		}

		// Another background run must wait on the shared slot.
		bgCtx, cancelBG := context.WithCancel(context.Background())
		defer cancelBG()
		bgGranted := make(chan func(), 1)
		go func() {
			release, err := analyzer.acquireFFmpeg(bgCtx)
			if err != nil {
				close(bgGranted)
				return
			}
			bgGranted <- release
		}()
		synctest.Wait()
		select {
		case r := <-bgGranted:
			if r != nil {
				r()
			}
			t.Fatal("background acquire was granted while shared slot was held")
		default:
		}

		// Playback-triggered analysis bypasses the blocked shared slot via the
		// reserved interactive slot and still fingerprints sibling episodes.
		summary, err := analyzer.AnalyzeEpisodeForPlayback(WithPlaybackPriority(context.Background()), "ep1", EpisodeMarkerKinds{Intro: true})
		if err != nil {
			t.Fatalf("AnalyzeEpisodeForPlayback: %v", err)
		}
		if summary.FingerprintsComputed != 2 {
			t.Fatalf("FingerprintsComputed = %d, want 2 (played episode and sibling)", summary.FingerprintsComputed)
		}
		slices.Sort(extractor.fileIDs)
		if !slices.Equal(extractor.fileIDs, []int{1, 2}) {
			t.Fatalf("extracted file IDs = %v, want [1 2]", extractor.fileIDs)
		}
		for i, interactive := range extractor.interactive {
			if !interactive {
				t.Fatalf("extraction %d lost interactive limiter priority", i)
			}
		}

		// Background caller is still waiting until the shared slot frees up.
		synctest.Wait()
		select {
		case r := <-bgGranted:
			if r != nil {
				r()
			}
			t.Fatal("background acquire took the reserved slot")
		default:
		}

		releaseShared()
		synctest.Wait()
		select {
		case r, ok := <-bgGranted:
			if !ok {
				t.Fatal("waiting background acquire failed after shared slot release")
			}
			r()
		default:
			t.Fatal("waiting background acquire was not granted after shared slot release")
		}
	})
}

func TestAnalysisRequestsAlwaysUseBackgroundPriority(t *testing.T) {
	if !mediasample.Interactive(WithPlaybackPriority(context.Background())) {
		t.Fatal("WithPlaybackPriority must mark interactive limiter priority")
	}
	if mediasample.Interactive(context.Background()) {
		t.Fatal("plain context must not mark interactive limiter priority")
	}

	cfg := DefaultConfig("ffmpeg")
	candidate := Candidate{
		FileID: 1, FilePath: "/media/show/S01E01.mkv", DurationSeconds: 1500, CodecVideo: "h264", CodecAudio: "aac",
	}
	window := fingerprintWindow{Start: 0, End: 300}
	for _, tc := range []struct {
		name string
		req  mediasample.Request
	}{
		{"fingerprint", fingerprintRequest(candidate, window)},
		{"credits tail without fingerprint", creditsTailRequest(candidate, window, false)},
		{"credits tail with fingerprint", creditsTailRequest(candidate, window, true)},
		{"movie tail", movieTailRequest(candidate, fingerprintWindow{Start: 1200, End: 1500})},
		{"movie silence", movieSilenceRequest(candidate, fingerprintWindow{Start: 1200, End: 1212})},
		{"chapter silence refinement", silenceRefinementRequest(candidate, 57, 150, cfg)},
	} {
		if !tc.req.Background {
			t.Errorf("%s request has Background=false, want true", tc.name)
		}
	}
}

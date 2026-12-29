package intromarkers

import (
	"context"
	"errors"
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

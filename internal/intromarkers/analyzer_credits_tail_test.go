package intromarkers

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/mediaartifact"
	"github.com/Silo-Server/silo-server/internal/mediasample"
)

func TestAnalysisFailureBackoffSurvivesRecreation(t *testing.T) {
	t.Setenv("SILO_NODE_NAME", "")
	t.Setenv("NODE_NAME", "")
	t.Setenv("SILO_PLUGIN_CACHE_DIR", t.TempDir())
	repo := &fakeIntroRepository{}
	start := func() *Analyzer {
		a := NewAnalyzer(nil, DefaultConfig(""), nil)
		a.repo = repo
		return a
	}
	episode := Candidate{FileID: 1, FileHash: "same", FileSize: 10, DurationSeconds: 600}
	spec := episodeTailSpec(episode)
	fail := func(a *Analyzer) {
		t.Helper()
		err := errors.New("decoder unavailable")
		if err := a.recordCreditsTailFailure(t.Context(), episode, spec, err); err != nil {
			t.Fatal(err)
		}
		a.recordSilenceAttempt(t.Context(), episode, Segment{}, err, &RunSummary{})
	}
	// Concurrent starts must agree on the first ID before either writes a failure.
	started := make(chan *Analyzer, 2)
	for range 2 {
		go func() { started <- start() }()
	}
	first, second := <-started, <-started
	fail(first)
	tail := repo.artifact(episode.FileID, spec.key.Kind)
	if hostname, err := os.Hostname(); err == nil && tail.RecordedBy == hostname {
		t.Error("the retry deadline is still tied to the container hostname")
	}
	if _, state := second.creditsTailArtifact(&tail, episode, spec); state != mediaartifact.Skipped {
		t.Fatal("concurrent starts disagreed on the recording server")
	}
	recreated := start()
	if _, state := recreated.creditsTailArtifact(&tail, episode, spec); state != mediaartifact.Skipped {
		t.Fatal("recreated server retried before the deadline")
	}
	// The next scheduled attempt runs after both deadlines.
	*tail.RetryAfter = time.Time{}
	*repo.silenceAttempts[episode.FileID].RetryAfter = time.Time{}
	fail(recreated)
	tail = repo.artifact(episode.FileID, spec.key.Kind)
	if tail.FailureCount != 2 || repo.silenceAttempts[episode.FileID].FailureCount != 2 {
		t.Fatal("recreated server lost its failure history")
	}

	// A different server can have the same hostname but its own local state.
	t.Setenv("SILO_PLUGIN_CACHE_DIR", t.TempDir())
	other := start()
	if _, state := other.creditsTailArtifact(&tail, episode, spec); state != mediaartifact.Missing {
		t.Error("another server inherited the retry delay")
	}
	fail(other)
	if repo.artifact(episode.FileID, spec.key.Kind).FailureCount != 1 || repo.silenceAttempts[episode.FileID].FailureCount != 1 {
		t.Error("another server inherited the failure count")
	}

	// Replicas with a shared cache can name themselves separately.
	t.Setenv("NODE_NAME", "first")
	fail(start())
	tail = repo.artifact(episode.FileID, spec.key.Kind)
	if tail.RecordedBy != "first" {
		t.Error("the configured NODE_NAME did not identify the server")
	}
	t.Setenv("SILO_NODE_NAME", "second")
	if _, state := start().creditsTailArtifact(&tail, episode, spec); state != mediaartifact.Missing {
		t.Fatal("explicitly named replicas shared a retry delay")
	}
}

// fakeTailSampler answers tail passes from canned results.
type fakeTailSampler struct {
	mu sync.Mutex
	// frames builds a candidate's keyframes; nil gives none.
	frames func(Candidate) []mediasample.FrameStats
	// points is each candidate's tail fingerprint.
	points map[int][]uint32
	errs   map[int]error
	// tailErrs fail a candidate's tail alone, keeping its fingerprint.
	tailErrs map[int]error
	calls    []tailSampleCall
}

type tailSampleCall struct {
	fileID      int
	fingerprint bool
}

func (f *fakeTailSampler) PreflightCreditsTail(context.Context) error { return nil }

func (f *fakeTailSampler) SampleCreditsTail(_ context.Context, candidate Candidate, fingerprint bool) (creditsTailSample, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, tailSampleCall{fileID: candidate.FileID, fingerprint: fingerprint})
	if err := f.errs[candidate.FileID]; err != nil {
		return creditsTailSample{}, err
	}
	sample := creditsTailSample{TailErr: f.tailErrs[candidate.FileID]}
	if f.frames != nil {
		sample.Tail.Frames = f.frames(candidate)
	}
	if fingerprint {
		window := tailWindow(candidate)
		key := creditsFingerprintKey()
		sample.Fingerprint = &Fingerprint{
			MediaFileID: candidate.FileID, FileHash: candidate.FileHash, FileSize: candidate.FileSize,
			DurationSeconds: candidate.DurationSeconds, WindowStartSeconds: window.Start, WindowEndSeconds: window.End,
			AlgorithmVersion: key.AlgorithmVersion, ConfigHash: key.ConfigHash, FingerprintFormat: ChromaprintFormat,
			Points: f.points[candidate.FileID],
		}
	}
	return sample, nil
}

func (f *fakeTailSampler) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// Issue #5260: a tail pass that runs cleanly but decodes no keyframe (the
// video stops before the tail window, or the window has no IDR frame) has
// too few keyframes to classify. It is stored as sparse, like any other tail
// with too few, and not decoded again until the file changes.
func TestTailPassWithoutKeyframesSettlesAsSparse(t *testing.T) {
	repo := &fakeIntroRepository{}
	sampler := &fakeTailSampler{}
	analyzer := &Analyzer{
		repo: repo, extractor: &fakeFingerprintExtractor{}, tailSampler: sampler, config: DefaultConfig("ffmpeg"),
		node: "node-a", logger: slog.New(slog.DiscardHandler),
	}
	episode := Candidate{FileID: 3, FileHash: "h", FileSize: 3, DurationSeconds: 600, CodecVideo: "h264", CodecAudio: "aac"}
	opts := creditsInputOptions{tails: true, tailFileIDs: map[int]struct{}{3: {}}}

	inputs, err := analyzer.ensureCreditsInputs(context.Background(), []Candidate{episode}, opts)
	if err != nil {
		t.Fatalf("ensureCreditsInputs: %v", err)
	}
	if inputs.tailCounts.unusable != 1 || inputs.tailCounts.failed != 0 || len(repo.artifactFailures) != 0 {
		t.Fatalf("tail counts %+v with %d failures, want the tail unusable and no failure", inputs.tailCounts, len(repo.artifactFailures))
	}
	artifact := repo.artifact(3, ArtifactKindCreditsTail)
	if artifact.Status != mediaartifact.StatusUnusable || artifact.Detail != tailDetailSparse {
		t.Fatalf("tail artifact %q (%q), want unusable as sparse", artifact.Status, artifact.Detail)
	}

	if inputs, err = analyzer.ensureCreditsInputs(context.Background(), []Candidate{episode}, opts); err != nil {
		t.Fatalf("ensureCreditsInputs: %v", err)
	}
	if sampler.callCount() != 1 || inputs.tailCounts.unusable != 1 {
		t.Fatalf("%d tail passes, counts %+v; want the settled tail left alone", sampler.callCount(), inputs.tailCounts)
	}
}

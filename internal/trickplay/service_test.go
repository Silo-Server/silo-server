package trickplay

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/mediasample"
	"github.com/Silo-Server/silo-server/internal/models"
)

type fakeSettings map[string]string

func (f fakeSettings) Get(_ context.Context, key string) (string, error) {
	return f[key], nil
}

type finishCall struct {
	outcome Outcome
	delay   time.Duration
}

// fakeQueue is an in-memory queue of jobs.
type fakeQueue struct {
	mu          sync.Mutex
	jobs        []*Job
	heartbeatOK bool
	publishOK   bool
	beginOK     bool
	claims      int
	published   map[int]Published
	finished    map[int]finishCall
	revisions   int64
}

func newFakeQueue(jobs ...*Job) *fakeQueue {
	return &fakeQueue{jobs: jobs, heartbeatOK: true, publishOK: true, beginOK: true, published: map[int]Published{}, finished: map[int]finishCall{}}
}

func (q *fakeQueue) Claim(context.Context, string, time.Duration) (*Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.jobs) == 0 {
		return nil, nil
	}
	q.claims++
	job := q.jobs[0]
	q.jobs = q.jobs[1:]
	return job, nil
}

func (q *fakeQueue) Heartbeat(context.Context, int, string, time.Duration) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.heartbeatOK, nil
}

func (q *fakeQueue) BeginUpload(context.Context, int, string) (int64, bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.revisions++
	return 7000 + q.revisions, q.beginOK, nil
}

func (q *fakeQueue) Publish(_ context.Context, fileID int, _ string, _ int64, p Published) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.publishOK {
		q.published[fileID] = p
	}
	return q.publishOK, nil
}

func (q *fakeQueue) Finish(_ context.Context, fileID int, _ string, outcome Outcome, _ string, delay time.Duration) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.finished[fileID] = finishCall{outcome, delay}
	return true, nil
}

func (q *fakeQueue) Reconcile(context.Context, Recipe, string, int) (ReconcileStats, error) {
	return ReconcileStats{}, nil
}

func (q *fakeQueue) RecordSidecarCheck(context.Context, int, string, SidecarCheck) (bool, error) {
	return true, nil
}

func (q *fakeQueue) AbandonUpload(context.Context, int, string) (bool, error) { return true, nil }

func (q *fakeQueue) Park(context.Context, int, string, string, SidecarCheck) (bool, error) {
	return true, nil
}

type fakeStore struct {
	mu   sync.Mutex
	keys []string
	err  error
}

func (s *fakeStore) Put(_ context.Context, key string, _ []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.keys = append(s.keys, key)
	return nil
}

func (s *fakeStore) Identity() string { return "local|/test" }

// fakeExtractor returns one sheet per full or partial grid of samples, and
// records the requests.
type fakeExtractor struct {
	mu       sync.Mutex
	requests []mediasample.Request
	err      error
	block    chan struct{}
}

func (e *fakeExtractor) Extract(ctx context.Context, _ *Job, req mediasample.Request) (mediasample.Result, error) {
	e.mu.Lock()
	e.requests = append(e.requests, req)
	e.mu.Unlock()
	if e.block != nil {
		select {
		case <-e.block:
		case <-ctx.Done():
			return mediasample.Result{}, &mediasample.Error{Reason: mediasample.ReasonCanceled, Attempts: []mediasample.AttemptError{{Reason: mediasample.ReasonCanceled, Err: ctx.Err()}}}
		}
	}
	if e.err != nil {
		return mediasample.Result{}, e.err
	}
	perSheet := req.Sheets.Columns * req.Sheets.Rows
	var result mediasample.Result
	for i := 0; i*perSheet < len(req.Samples.Seconds); i++ {
		result.Sheets = append(result.Sheets, mediasample.Sheet{Index: i, Thumbnails: min(perSheet, len(req.Samples.Seconds)-i*perSheet), JPEG: make([]byte, 1000+i)})
	}
	result.SheetFrames.Decoded = len(req.Samples.Seconds)
	result.Decoder = "software"
	return result, nil
}

func testService(q *fakeQueue, store *fakeStore, extractor Extractor, settings fakeSettings) *Service {
	s := newService(q, store, settings, extractor, "node-a")
	s.logger = slog.New(slog.DiscardHandler)
	return s
}

func testJob(fileID, seconds int) *Job {
	return &Job{FileID: fileID, FilePath: "/media/a.mkv", DurationSeconds: seconds,
		VideoTracks: []models.VideoTrack{{Width: 1920, Height: 800, AspectRatio: "12:5", BitDepth: 10}}}
}

func TestGenerateChunksUploadsAndPublishes(t *testing.T) {
	q := newFakeQueue()
	store := &fakeStore{}
	extractor := &fakeExtractor{}
	s := testService(q, store, extractor, fakeSettings{IntervalSetting: "10"})
	// 5 h at 10 s: one geometry sheet, then batches of 11 sheets, the most
	// that fit maxChunkPixels.
	job := testJob(42, 18000)
	job.HDR = true
	s.process(t.Context(), job)

	if len(extractor.requests) != 3 || len(extractor.requests[0].Samples.Seconds) != 80 || len(extractor.requests[1].Samples.Seconds) != 880 || len(extractor.requests[2].Samples.Seconds) != 840 {
		t.Fatalf("requests of %d and %d samples", len(extractor.requests[0].Samples.Seconds), len(extractor.requests[len(extractor.requests)-1].Samples.Seconds))
	}
	first := extractor.requests[0]
	if first.Sheets.TileWidth != 300 || first.Sheets.TileHeight != 126 || first.Sheets.Columns != 10 || first.Sheets.ToneMap == nil ||
		!first.Background || first.VideoBitDepth != 10 || first.Samples.Seconds[0] != 5 || extractor.requests[1].Samples.Seconds[0] != 805 {
		t.Fatalf("request %+v %+v", first.Sheets, first.Samples.Seconds[:2])
	}
	if len(store.keys) != 23 || store.keys[0] != "trickplay/42/7001/0.7001.jpg" || store.keys[22] != "trickplay/42/7001/22.7001.jpg" {
		t.Fatalf("keys %v", store.keys)
	}
	published, ok := q.published[42]
	if !ok || published.Count != 1800 || len(published.SheetBytes) != 23 || published.Height != 126 || published.StoreIdentity != "local|/test" ||
		published.Recipe != (Recipe{Width: 300, IntervalMS: 10000}) {
		t.Fatalf("published %+v", published)
	}
	if q.revisions != 1 || len(q.finished) != 0 {
		t.Fatalf("revisions %d, finished %v", q.revisions, q.finished)
	}
}

// TestHeartbeatLossCancelsWork refuses the lease renewal while a run is in
// progress: the run must stop, and the service must not record an outcome
// on a row another server now holds.
func TestHeartbeatLossCancelsWork(t *testing.T) {
	q, extractor := newFakeQueue(), &fakeExtractor{block: make(chan struct{})}
	q.heartbeatOK = false
	s := testService(q, &fakeStore{}, extractor, fakeSettings{})
	s.heartbeatEvery = 5 * time.Millisecond
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.process(t.Context(), testJob(5, 600))
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the run kept going after its lease was lost")
	}
	if _, finished := q.finished[5]; finished || len(q.published) != 0 {
		t.Fatalf("recorded an outcome after losing the lease: %+v", q.finished)
	}
}

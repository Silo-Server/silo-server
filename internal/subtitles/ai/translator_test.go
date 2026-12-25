package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/ai/jobrunner"
	"github.com/Silo-Server/silo-server/internal/ai/llm"
)

// The model drops line 57 until it is asked for that line alone, twice. The job
// must still finish, with every cue in place and each batch published once.
func TestLLMTranslatorRecoversOmittedCue(t *testing.T) {
	var askedAlone atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Messages []llm.Message }
		var batch map[string]string
		_ = json.NewDecoder(r.Body).Decode(&req)
		user := req.Messages[1].Content
		_ = json.Unmarshal([]byte(user[strings.LastIndexByte(user, '\n')+1:]), &batch)
		for key, source := range batch {
			if source == "Line 57" && (len(batch) > 1 || askedAlone.Add(1) == 1) {
				delete(batch, key)
				continue
			}
			batch[key] = strings.Replace(source, "Line", "Ligne", 1)
		}
		content, _ := json.Marshal(batch)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": llm.Message{Role: "assistant", Content: string(content)}}},
		})
	}))
	defer server.Close()

	cues := make([]SubtitleCue, 100)
	want := make([]SubtitleCue, len(cues))
	for i := range cues {
		start := time.Duration(i) * time.Second
		cues[i] = SubtitleCue{Start: start, End: start + time.Second, Lines: []string{fmt.Sprintf("Line %d", i+1)}}
		want[i] = SubtitleCue{Start: start, End: start + time.Second, Lines: []string{fmt.Sprintf("Ligne %d", i+1)}}
	}
	var published []SubtitleCue
	var progress []int
	translator := NewLLMTranslator(llm.NewClient(llm.Config{BaseURL: server.URL, ChatModel: "test-model"}), 40, 2)
	got, err := translator.Translate(t.Context(), TranslateRequest{Cues: cues, SourceLanguage: "en", TargetLanguage: "fr"},
		func(batch []SubtitleCue, done, _ int) {
			published = append(published, batch...)
			progress = append(progress, done)
		})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(published, want) {
		t.Error("cues changed text, order or timing")
	}
	if !reflect.DeepEqual(progress, []int{40, 80, 100}) {
		t.Errorf("progress = %v", progress)
	}
}

// yieldEvents records, in order, what a dispatched job and the job queued
// behind it did.
type yieldEvents struct {
	mu  sync.Mutex
	log []string
}

func (e *yieldEvents) add(s string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.log = append(e.log, s)
}

func (e *yieldEvents) snapshot() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.log)
}

// gate holds a job's first provider call in flight until the test releases it.
type gate struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
	first   sync.Once
}

func newGate() *gate {
	return &gate{started: make(chan struct{}), release: make(chan struct{})}
}

// enter marks the first call as in flight and holds it until Release.
func (g *gate) enter(ctx context.Context) {
	held := false
	g.first.Do(func() {
		held = true
		close(g.started)
	})
	if held {
		select {
		case <-g.release:
		case <-ctx.Done():
		}
	}
}

// Release lets the held call go; every later call passes at once.
func (g *gate) Release() { g.once.Do(func() { close(g.release) }) }

type nopJobStore struct{}

func (nopJobStore) Heartbeat(context.Context, int64) error { return nil }
func (nopJobStore) ResetStaleJobs(context.Context, time.Time, string) (int64, error) {
	return 0, nil
}

// waitUntilDispatchQueued returns once a dispatched job's goroutine is parked
// in Dispatch's wait for the shared AI slot (a select on the semaphore send).
// jobrunner exposes no signal for that, so it reads the goroutine dump: the
// parked goroutine's header says "select" and its top frame is Dispatch's
// goroutine function, which a job that is running its work never shows.
func waitUntilDispatchQueued(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	buf := make([]byte, 1<<20)
	for time.Now().Before(deadline) {
		dump := string(buf[:runtime.Stack(buf, true)])
		for goroutine := range strings.SplitSeq(dump, "\n\n") {
			header, rest, _ := strings.Cut(goroutine, "\n")
			topFrame, _, _ := strings.Cut(rest, "\n")
			if strings.Contains(header, "[select") && strings.Contains(topFrame, "jobrunner.(*Runner).Dispatch.func1(") {
				return
			}
		}
		runtime.Gosched()
	}
	t.Fatal("the second job never queued for the AI slot")
}

// assertQueuedJobRunsBetweenCalls runs job as a dispatched job holding the
// only AI slot, queues a second job while job's first provider call is in
// flight, releases the call, and wants the second job to run after that call
// and before job's next one. job and the provider record "<call>" events in
// events; the second job records "queued".
func assertQueuedJobRunsBetweenCalls(t *testing.T, g *gate, events *yieldEvents, job func(ctx context.Context) error, want []string) {
	t.Helper()
	runner := jobrunner.New(t.Context(), jobrunner.NewSemaphore(1), nopJobStore{}, "subtitle ai",
		slog.New(slog.DiscardHandler))
	done := make(chan error, 1)
	runner.Dispatch(1, func(ctx context.Context) { done <- job(ctx) }, nil)
	<-g.started

	queued := make(chan struct{})
	runner.Dispatch(2, func(context.Context) {
		events.add("queued")
		close(queued)
	}, nil)
	waitUntilDispatchQueued(t)
	g.Release()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("job: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the job did not finish")
	}
	<-queued
	if got := events.snapshot(); !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
}

// A subtitle translation hands its AI slot to a job queued behind it between
// two batches, so a long translation cannot hold the shared bound.
func TestSubtitleTranslationYieldsItsSlotBetweenBatches(t *testing.T) {
	g, events := newGate(), &yieldEvents{}
	var calls int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		events.add(fmt.Sprintf("batch %d", n))
		g.enter(r.Context())
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"{\"1\":\"bonjour\"}"}}]}`)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(g.Release)

	translator := NewLLMTranslator(llm.NewClient(llm.Config{BaseURL: srv.URL, ChatModel: "test-model"}), 1, 0)
	cues := []SubtitleCue{
		{Start: 0, End: time.Second, Lines: []string{"hello"}},
		{Start: time.Second, End: 2 * time.Second, Lines: []string{"world"}},
	}
	assertQueuedJobRunsBetweenCalls(t, g, events, func(ctx context.Context) error {
		_, err := translator.Translate(ctx, TranslateRequest{Cues: cues, TargetLanguage: "fr"}, nil)
		return err
	}, []string{"batch 1", "queued", "batch 2"})
}

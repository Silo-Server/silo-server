package apibench

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAfterEachSkipsAResponseThatCapturedNothingNew(t *testing.T) {
	var mu sync.Mutex
	n := 0
	rec, srv := serve(t, func(_ *recorder, got recorded, w http.ResponseWriter) {
		if got.method == http.MethodDelete {
			return
		}
		mu.Lock()
		n++
		id := n
		mu.Unlock()
		if id == 1 {
			_, _ = io.WriteString(w, `{"outcome":"playable","session_id":"s-1"}`)
			return
		}
		// ok, but not playable: the capture's when skips it, so s-1 stays
		// for later requests, yet this response opened nothing to stop.
		_, _ = io.WriteString(w, `{"outcome":"refused","session_id":"s-x"}`)
	})
	plan := Plan{NativeBaseURL: srv.URL, Concurrency: 1, Paths: []Path{{
		Name: "start", Method: http.MethodPost, URL: "/start", MaxRequests: 3, Warmup: intp(0),
		Capture: []Capture{{Name: "sid", JSON: "session_id",
			When: &JSONCheck{JSON: "outcome", Equals: json.RawMessage(`"playable"`)}}},
		AfterEach: &Step{Method: http.MethodDelete, URL: "/stop/${sid}"},
	}}}
	run(t, context.Background(), plan)
	if stops := rec.matching(http.MethodDelete, "/stop/"); len(stops) != 1 {
		t.Fatalf("stops = %+v, want one, for s-1 only", stops)
	}
}

func TestFailedAfterEachStopsTheWorker(t *testing.T) {
	rec, srv := serve(t, func(_ *recorder, got recorded, w http.ResponseWriter) {
		if got.method == http.MethodDelete {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, `{"session_id":"s-1"}`)
	})
	plan := Plan{NativeBaseURL: srv.URL, Concurrency: 1, Paths: []Path{{
		Name: "start", Method: http.MethodPost, URL: "/start", MaxRequests: 5, Warmup: intp(0),
		Capture:   []Capture{{Name: "sid", JSON: "session_id"}},
		AfterEach: &Step{Name: "stop", Method: http.MethodDelete, URL: "/stop/${sid}"},
	}}}
	run(t, context.Background(), plan)
	if starts := rec.matching(http.MethodPost, "/start"); len(starts) != 1 {
		t.Fatalf("starts = %d, want 1: no new session after a failed stop", len(starts))
	}
}

func TestWarmupTransportErrorExcludesTheWorker(t *testing.T) {
	var mu sync.Mutex
	n := 0
	_, srv := serve(t, func(_ *recorder, _ recorded, w http.ResponseWriter) {
		mu.Lock()
		n++
		first := n == 1
		mu.Unlock()
		if first {
			hj, _ := w.(http.Hijacker)
			conn, _, _ := hj.Hijack()
			_ = conn.Close() // the warm-up gets no answer
			return
		}
		_, _ = io.WriteString(w, `{}`)
	})
	plan := Plan{NativeBaseURL: srv.URL, Concurrency: 1, Paths: []Path{{
		Name: "p", Method: http.MethodPost, URL: "/p", MaxRequests: 2, Warmup: intp(1),
	}}}
	report := run(t, context.Background(), plan)
	if res := result(t, report, "p", PhaseMeasure, ""); res.Requests != 0 || !strings.Contains(res.SkipReason, "warm-up") {
		t.Fatalf("result = %+v, want the worker excluded after its warm-up failed", res)
	}
}

func TestJSONExpectationsNeedOneExactJSONValue(t *testing.T) {
	for _, tc := range []struct {
		body, check string
		ok          bool
	}{
		{`not json`, `null`, false},
		{`null`, `null`, true},
		{`{"outcome":"applied"} {}`, `"applied"`, false},
		{`{"outcome":"applied"}  ` + "\n", `"applied"`, true},
		{`{"outcome":9007199254740993}`, `9007199254740992`, false},
		{`{"outcome":1.0}`, `1`, true},
	} {
		doc := func() (any, error) { return decodeJSON([]byte(tc.body)) }
		path := "outcome"
		if tc.check == `null` {
			path = ""
		}
		e := &Expect{JSON: []JSONCheck{{Path: path, Equals: json.RawMessage(tc.check)}}}
		if ok, why := e.check(200, doc); ok != tc.ok {
			t.Errorf("body %q want %s: ok=%v (%s)", tc.body, tc.check, ok, why)
		}
	}
}

func TestReportShowsTheURLAsWritten(t *testing.T) {
	t.Setenv("SILO_BENCH_TEST_QUERY_TOKEN", "secret-value")
	_, srv := serve(t, func(_ *recorder, _ recorded, w http.ResponseWriter) { _, _ = io.WriteString(w, `{}`) })
	plan := Plan{NativeBaseURL: srv.URL, Concurrency: 1, Paths: []Path{{
		Name: "p", Method: http.MethodGet, URL: "/p?token=${SILO_BENCH_TEST_QUERY_TOKEN}", MaxRequests: 1, Warmup: intp(0),
	}}}
	report := run(t, context.Background(), plan)
	if got := result(t, report, "p", PhaseMeasure, "").URL; strings.Contains(got, "secret-value") {
		t.Fatalf("report URL %q carries the expanded value", got)
	}
}

func TestRunVariableInACredentialIsNotTheRunID(t *testing.T) {
	t.Setenv("run", "") // the CLI environment may name anything
	if err := os.Unsetenv("run"); err != nil {
		t.Fatal(err)
	}
	rec, srv := serve(t, func(_ *recorder, _ recorded, w http.ResponseWriter) { _, _ = io.WriteString(w, `{}`) })
	plan := Plan{NativeBaseURL: srv.URL, Concurrency: 1, Bearer: "${run}",
		Paths: []Path{{Name: "p", Method: http.MethodGet, URL: "/p", MaxRequests: 1, Warmup: intp(0)}}}
	run(t, context.Background(), plan)
	if got := rec.matching(http.MethodGet, "/p"); len(got) != 0 {
		t.Fatalf("sent %d requests with the run ID as the token", len(got))
	}
}

func TestSessionIDFromAnIdentityIsNotSkipped(t *testing.T) {
	rec, srv := serve(t, func(_ *recorder, _ recorded, w http.ResponseWriter) { _, _ = io.WriteString(w, `{}`) })
	plan := Plan{NativeBaseURL: srv.URL, Concurrency: 1,
		Identities: []Identity{{Name: "a", Vars: map[string]string{"session_id": "s-9"}}},
		Paths:      []Path{{Name: "progress", Method: http.MethodPost, URL: "/playback/${session_id}/progress", MaxRequests: 1, Warmup: intp(0)}}}
	run(t, context.Background(), plan)
	if got := rec.matching(http.MethodPost, "/playback/s-9/progress"); len(got) != 1 {
		t.Fatalf("progress requests = %d, want 1", len(got))
	}
}

func TestUnconfiguredJellyfinPathSkipsBeforeReadingItsBody(t *testing.T) {
	_, srv := serve(t, func(_ *recorder, _ recorded, w http.ResponseWriter) { _, _ = io.WriteString(w, `{}`) })
	plan := Plan{NativeBaseURL: srv.URL, Concurrency: 1, Duration: Duration(time.Second), Paths: []Path{{
		Name: "jf", Surface: SurfaceJellycompat, Method: http.MethodPost, URL: "/x", BodyFile: "no-such-file.json",
	}}}
	report, err := (&Runner{Plan: plan}).Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res := result(t, report, "jf", PhaseMeasure, ""); res.SkipReason == "" {
		t.Fatalf("result = %+v, want skipped", res)
	}
}

type fixedSampler struct {
	mu sync.Mutex
	n  float64
}

func (f *fixedSampler) Name() string { return "fixed" }

func (f *fixedSampler) Sample(context.Context) (map[string]float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n += 100
	return map[string]float64{"go_memstats_mallocs_total": f.n, "go_memstats_alloc_bytes_total": f.n}, nil
}

func TestAfterEachDeltasAreMarked(t *testing.T) {
	_, srv := serve(t, func(_ *recorder, _ recorded, w http.ResponseWriter) { _, _ = io.WriteString(w, `{"session_id":"s"}`) })
	plan := Plan{NativeBaseURL: srv.URL, Concurrency: 1, Paths: []Path{
		{Name: "start", Method: http.MethodPost, URL: "/start", MaxRequests: 1, Warmup: intp(0),
			Capture: []Capture{{Name: "sid", JSON: "session_id"}}, AfterEach: &Step{Method: http.MethodDelete, URL: "/stop/${sid}"}},
		{Name: "plain", Method: http.MethodGet, URL: "/plain", MaxRequests: 1, Warmup: intp(0)},
	}}
	r := &Runner{Plan: plan, Metrics: &fixedSampler{}}
	report, err := r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if a := result(t, report, "start", PhaseMeasure, "").Allocations; a == nil || !a.IncludesAfterEach {
		t.Fatalf("start allocations = %+v, want marked as including after_each", a)
	}
	if a := result(t, report, "plain", PhaseMeasure, "").Allocations; a == nil || a.IncludesAfterEach {
		t.Fatalf("plain allocations = %+v, want unmarked", a)
	}
}

func TestUnrelatedMissingCaptureDoesNotSuppressCleanup(t *testing.T) {
	rec, srv := serve(t, func(_ *recorder, got recorded, w http.ResponseWriter) {
		if got.method == http.MethodDelete {
			return
		}
		_, _ = io.WriteString(w, `{"session_id":"s-1"}`) // no plan_id
	})
	plan := Plan{NativeBaseURL: srv.URL, Concurrency: 1, Paths: []Path{{
		Name: "start", Method: http.MethodPost, URL: "/start", MaxRequests: 3, Warmup: intp(0),
		Capture:   []Capture{{Name: "sid", JSON: "session_id"}, {Name: "plan_id", JSON: "playback_plan.plan_id"}},
		AfterEach: &Step{Method: http.MethodDelete, URL: "/stop/${sid}"},
	}}}
	run(t, context.Background(), plan)
	if stops := rec.matching(http.MethodDelete, "/stop/"); len(stops) != 3 {
		t.Fatalf("stops = %d, want one per start", len(stops))
	}
}

func TestJellyfinStepInANativePathKeepsItsBody(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/body.json", []byte(`{"x":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	rec, srv := serve(t, func(_ *recorder, _ recorded, w http.ResponseWriter) { _, _ = io.WriteString(w, `{}`) })
	plan := Plan{NativeBaseURL: srv.URL, BaseDir: dir, Concurrency: 1, Duration: Duration(time.Second), Paths: []Path{{
		Name: "p", Method: http.MethodGet, URL: "/p", MaxRequests: 1, Warmup: intp(0),
		Setup: []Step{{Surface: SurfaceJellycompat, Method: http.MethodPost, URL: "/jf", BodyFile: "body.json"}},
	}}}
	report := run(t, context.Background(), plan)
	if got := rec.matching(http.MethodPost, "/jf"); len(got) != 0 {
		t.Fatalf("the Jellyfin step ran without a Jellyfin base URL: %+v", got)
	}
	if res := result(t, report, "p", PhaseMeasure, ""); res.SkipReason == "" {
		t.Fatalf("result = %+v, want skipped after its setup step failed", res)
	}
}

func TestTeardownRunsAfterAFailedWarmupStop(t *testing.T) {
	rec, srv := serve(t, func(_ *recorder, got recorded, w http.ResponseWriter) {
		switch {
		case got.method == http.MethodDelete && strings.HasPrefix(got.path, "/stop/"):
			w.WriteHeader(http.StatusInternalServerError)
		case got.method == http.MethodDelete:
			return
		default:
			_, _ = io.WriteString(w, `{"session_id":"s-1"}`)
		}
	})
	plan := Plan{NativeBaseURL: srv.URL, Concurrency: 1, Paths: []Path{{
		Name: "start", Method: http.MethodPost, URL: "/start", MaxRequests: 1, Warmup: intp(1),
		Capture:   []Capture{{Name: "sid", JSON: "session_id"}},
		AfterEach: &Step{Method: http.MethodDelete, URL: "/stop/${sid}"},
		Teardown:  []Step{{Method: http.MethodDelete, URL: "/teardown/${sid}"}},
	}}}
	run(t, context.Background(), plan)
	if got := rec.matching(http.MethodDelete, "/teardown/"); len(got) != 1 || got[0].path != "/teardown/s-1" {
		t.Fatalf("teardown = %+v, want one for the session the warm-up left open", got)
	}
}

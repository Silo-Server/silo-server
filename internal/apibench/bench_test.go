package apibench

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// recorder is a test server that remembers every request.
type recorder struct {
	mu   sync.Mutex
	reqs []recorded
}

type recorded struct {
	method, path, query string
	header              http.Header
	body                string
}

func (rec *recorder) add(r *http.Request) recorded {
	raw, _ := io.ReadAll(r.Body)
	got := recorded{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, header: r.Header.Clone(), body: string(raw)}
	rec.mu.Lock()
	rec.reqs = append(rec.reqs, got)
	rec.mu.Unlock()
	return got
}

func (rec *recorder) matching(method, prefix string) []recorded {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	var out []recorded
	for _, r := range rec.reqs {
		if r.method == method && strings.HasPrefix(r.path, prefix) {
			out = append(out, r)
		}
	}
	return out
}

func serve(t *testing.T, h func(rec *recorder, got recorded, w http.ResponseWriter)) (*recorder, *httptest.Server) {
	t.Helper()
	rec := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h(rec, rec.add(r), w)
	}))
	t.Cleanup(srv.Close)
	return rec, srv
}

func run(t *testing.T, ctx context.Context, plan Plan) *Report {
	t.Helper()
	if plan.Duration == 0 {
		plan.Duration = Duration(5 * time.Second)
	}
	r := &Runner{Plan: plan}
	report, err := r.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func result(t *testing.T, report *Report, name, phase, identity string) PathResult {
	t.Helper()
	for _, p := range report.Paths {
		if p.Name == name && p.Phase == phase && p.Identity == identity {
			return p
		}
	}
	t.Fatalf("no result %s/%s/%q in %+v", name, phase, identity, report.Paths)
	return PathResult{}
}

func intp(v int) *int { return &v }

func TestPerRequestVariables(t *testing.T) {
	rec, srv := serve(t, func(_ *recorder, _ recorded, w http.ResponseWriter) { w.WriteHeader(http.StatusNoContent) })
	plan := Plan{
		NativeBaseURL: srv.URL, Concurrency: 2, Warmup: 3,
		Paths: []Path{{
			Name: "vars", Method: http.MethodPost, URL: "/v?worker=${worker}", MaxRequests: 4,
			Body: json.RawMessage(`{"seq": ${seq}, "uuid": "${uuid}", "run": "${run}"}`),
		}},
	}
	report := run(t, context.Background(), plan)
	if got := result(t, report, "vars", PhaseMeasure, "").Requests; got != 8 {
		t.Fatalf("measured requests = %d, want 8", got)
	}
	seqs := map[string][]int{}
	uuids := map[string]bool{}
	for _, r := range rec.matching(http.MethodPost, "/v") {
		var b struct {
			Seq  int
			UUID string
			Run  string
		}
		if err := json.Unmarshal([]byte(r.body), &b); err != nil {
			t.Fatalf("body %q: %v", r.body, err)
		}
		if uuids[b.UUID] {
			t.Fatalf("uuid %s repeated", b.UUID)
		}
		uuids[b.UUID] = true
		if b.Run != report.RunID {
			t.Fatalf("run = %q, want %q", b.Run, report.RunID)
		}
		seqs[r.query] = append(seqs[r.query], b.Seq)
	}
	if len(seqs) != 2 {
		t.Fatalf("workers = %v, want 2", seqs)
	}
	for worker, s := range seqs {
		// 3 warm-up then 4 measured requests, numbered 1..7 in send order.
		want := []int{1, 2, 3, 4, 5, 6, 7}
		if fmt.Sprint(s) != fmt.Sprint(want) {
			t.Fatalf("%s seqs = %v, want %v", worker, s, want)
		}
	}
}

func TestCaptureAppendTeardownEach(t *testing.T) {
	var mu sync.Mutex
	n := 0
	rec, srv := serve(t, func(_ *recorder, got recorded, w http.ResponseWriter) {
		if got.method == http.MethodDelete {
			_, _ = io.WriteString(w, `{"outcome":"stopped"}`)
			return
		}
		mu.Lock()
		n++
		id := n
		mu.Unlock()
		outcome := "playable"
		if id%2 == 0 {
			outcome = "adaptation_unavailable"
		}
		_, _ = fmt.Fprintf(w, `{"outcome":%q,"session_id":"s-%d","MediaSources":[{"Id":"src-%d"}]}`, outcome, id, id)
	})
	plan := Plan{
		NativeBaseURL: srv.URL, Concurrency: 1,
		Paths: []Path{{
			Name: "start", Method: http.MethodPost, URL: "/start", MaxRequests: 4, Warmup: intp(0),
			Capture: []Capture{
				{Name: "sessions", JSON: "session_id", Append: true, When: &JSONCheck{JSON: "outcome", Equals: json.RawMessage(`"playable"`)}},
				{Name: "source", JSON: "MediaSources.0.Id"},
			},
			TeardownEach: &TeardownEach{Over: "sessions", As: "sid", Step: Step{
				Name: "stop", Method: http.MethodDelete, URL: "/stop/${sid}?source=${source}",
				Expect: &Expect{JSON: []JSONCheck{{Path: "outcome", Equals: json.RawMessage(`"stopped"`)}}},
			}},
		}},
	}
	report := run(t, context.Background(), plan)
	var stopped []string
	for _, r := range rec.matching(http.MethodDelete, "/stop/") {
		stopped = append(stopped, r.path+"?"+r.query)
	}
	// Only the playable starts (odd ids) are captured; source is the last
	// response's MediaSources[0].Id.
	want := []string{"/stop/s-1?source=src-4", "/stop/s-3?source=src-4"}
	if fmt.Sprint(stopped) != fmt.Sprint(want) {
		t.Fatalf("stops = %v, want %v", stopped, want)
	}
	stop := result(t, report, "stop", PhaseTeardown, "")
	if stop.Requests != 2 || stop.OK != 2 || stop.StartedAt.IsZero() {
		t.Fatalf("stop result = %+v", stop)
	}
}

func TestAfterEachStopsEverySessionItStarted(t *testing.T) {
	var mu sync.Mutex
	n := 0
	live := map[string]bool{}
	maxLive := 0
	rec, srv := serve(t, func(_ *recorder, got recorded, w http.ResponseWriter) {
		mu.Lock()
		defer mu.Unlock()
		if got.method == http.MethodDelete {
			delete(live, strings.TrimPrefix(got.path, "/stop/"))
			_, _ = io.WriteString(w, `{"outcome":"stopped"}`)
			return
		}
		n++
		id := fmt.Sprintf("s-%d", n)
		live[id] = true
		maxLive = max(maxLive, len(live))
		_, _ = fmt.Fprintf(w, `{"outcome":"playable","session_id":%q}`, id)
	})
	plan := Plan{
		NativeBaseURL: srv.URL, Concurrency: 1,
		Paths: []Path{{
			Name: "start", Method: http.MethodPost, URL: "/start", MaxRequests: 3, Warmup: intp(2),
			Capture:   []Capture{{Name: "sid", JSON: "session_id"}},
			AfterEach: &Step{Name: "stop", Method: http.MethodDelete, URL: "/stop/${sid}"},
		}},
	}
	report := run(t, context.Background(), plan)
	// Two warm-up starts and three measured ones, each stopped before the next.
	starts, stops := rec.matching(http.MethodPost, "/start"), rec.matching(http.MethodDelete, "/stop/")
	if len(starts) != 5 || len(stops) != 5 || maxLive != 1 || len(live) != 0 {
		t.Fatalf("starts=%d stops=%d maxLive=%d live=%v", len(starts), len(stops), maxLive, live)
	}
	if stop := result(t, report, "stop", PhaseAfter, ""); stop.Requests != 3 || stop.OK != 3 {
		t.Fatalf("after-each result = %+v", stop)
	}
}

func TestUUIDIsOnePerRequest(t *testing.T) {
	rec, srv := serve(t, func(_ *recorder, _ recorded, w http.ResponseWriter) { _, _ = io.WriteString(w, `{}`) })
	plan := Plan{NativeBaseURL: srv.URL, Concurrency: 1, Paths: []Path{{
		Name: "p", Method: http.MethodPost, URL: "/x/${uuid}", Body: json.RawMessage(`{"id":"${uuid}"}`), MaxRequests: 3, Warmup: intp(0),
	}}}
	run(t, context.Background(), plan)
	seen := map[string]bool{}
	for _, r := range rec.matching(http.MethodPost, "/x/") {
		id := strings.TrimPrefix(r.path, "/x/")
		if r.body != `{"id":"`+id+`"}` {
			t.Fatalf("one request saw two uuids: path %s, body %s", r.path, r.body)
		}
		if seen[id] {
			t.Fatalf("uuid %s reused across requests", id)
		}
		seen[id] = true
	}
}

func TestMissingCaptureClearsTheOldValue(t *testing.T) {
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
			_, _ = io.WriteString(w, `{"session_id":"s-1"}`)
			return
		}
		_, _ = io.WriteString(w, `{}`) // no session: the stop must not reuse s-1
	})
	plan := Plan{NativeBaseURL: srv.URL, Concurrency: 1, Paths: []Path{{
		Name: "start", Method: http.MethodPost, URL: "/start", MaxRequests: 2, Warmup: intp(0),
		Capture:   []Capture{{Name: "sid", JSON: "session_id"}},
		AfterEach: &Step{Name: "stop", Method: http.MethodDelete, URL: "/stop/${sid}"},
	}}}
	run(t, context.Background(), plan)
	if stops := rec.matching(http.MethodDelete, "/stop/"); len(stops) != 1 || stops[0].path != "/stop/s-1" {
		t.Fatalf("stops = %+v, want only /stop/s-1", stops)
	}
}

func TestIdentitiesAreFreshEachRunAndNamedOncePerPath(t *testing.T) {
	_, srv := serve(t, func(_ *recorder, _ recorded, w http.ResponseWriter) { _, _ = io.WriteString(w, `{}`) })
	// A generous window with a request cap: a slow scheduler can't push a
	// worker past the deadline before it sends anything.
	plan := Plan{NativeBaseURL: srv.URL, Concurrency: 1, Duration: Duration(5 * time.Second),
		Identities: []Identity{{Name: "a"}, {Name: "b"}},
		Paths:      []Path{{Name: "p", Method: http.MethodGet, URL: "/p", MaxRequests: 1}}}
	r := &Runner{Plan: plan}
	for i := 0; i < 2; i++ {
		report, err := r.Run(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if got := result(t, report, "p", PhaseMeasure, AllIdentities); got.Requests != 2 {
			t.Fatalf("run %d: %d requests, want one per identity", i+1, got.Requests)
		}
	}
	plan.Paths[0].Identities = []string{"a", "a"}
	if _, err := (&Runner{Plan: plan}).Run(context.Background()); err == nil || !strings.Contains(err.Error(), "listed twice") {
		t.Fatalf("duplicate path identity: err = %v", err)
	}
}

func TestTeardownClosesWhatAPartialSetupOpened(t *testing.T) {
	rec, srv := serve(t, func(_ *recorder, got recorded, w http.ResponseWriter) {
		switch got.path {
		case "/start":
			_, _ = io.WriteString(w, `{"session_id":"s-1"}`)
		case "/configure":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			_, _ = io.WriteString(w, `{}`)
		}
	})
	plan := Plan{NativeBaseURL: srv.URL, Concurrency: 1, Paths: []Path{{
		Name: "p", Method: http.MethodGet, URL: "/p",
		Setup: []Step{
			{Method: http.MethodPost, URL: "/start", Capture: []Capture{{Name: "sid", JSON: "session_id"}}},
			{Method: http.MethodPost, URL: "/configure"},
		},
		Teardown: []Step{{Method: http.MethodDelete, URL: "/stop/${sid}"}},
	}}}
	run(t, context.Background(), plan)
	if stops := rec.matching(http.MethodDelete, "/stop/"); len(stops) != 1 || stops[0].path != "/stop/s-1" {
		t.Fatalf("stops = %+v, want the session the first setup step opened", stops)
	}
}

func TestUnsetCredentialIsNotSentAsAToken(t *testing.T) {
	const name = "SILO_BENCH_TEST_UNSET_TOKEN"
	t.Setenv(name, "") // registers the restore; then make sure it is unset
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
	rec, srv := serve(t, func(_ *recorder, _ recorded, w http.ResponseWriter) { _, _ = io.WriteString(w, `{}`) })
	plan := Plan{NativeBaseURL: srv.URL, Concurrency: 1, Bearer: "${" + name + "}",
		Paths: []Path{{Name: "p", Method: http.MethodGet, URL: "/p", MaxRequests: 1, Warmup: intp(0)}}}
	report := run(t, context.Background(), plan)
	if got := rec.matching(http.MethodGet, "/p"); len(got) != 0 {
		t.Fatalf("sent %d requests with an unresolved credential", len(got))
	}
	if res := result(t, report, "p", PhaseMeasure, ""); res.Failed != 1 {
		t.Fatalf("result = %+v, want one failed (unsent) request", res)
	}
}

func TestExpectFailsA2xx(t *testing.T) {
	_, srv := serve(t, func(_ *recorder, _ recorded, w http.ResponseWriter) {
		_, _ = io.WriteString(w, `{"outcome":"stale_sample"}`)
	})
	plan := Plan{
		NativeBaseURL: srv.URL, Concurrency: 1,
		Paths: []Path{{
			Name: "progress", Method: http.MethodPost, URL: "/p", MaxRequests: 7,
			Expect: &Expect{Status: []int{200}, JSON: []JSONCheck{{Path: "outcome", Equals: json.RawMessage(`"applied"`)}}},
		}},
	}
	res := result(t, run(t, context.Background(), plan), "progress", PhaseMeasure, "")
	if res.Requests != 7 || res.OK != 0 || res.Failed != 7 || res.Errors != 0 || res.StatusCounts[200] != 7 {
		t.Fatalf("result = %+v", res)
	}
	if len(res.FailureSamples) != maxFailureSamples || res.FailureSamples[0].Status != 200 ||
		res.FailureSamples[0].Body != `{"outcome":"stale_sample"}` || res.Latency.MaxMs != 0 {
		t.Fatalf("failure samples or latency = %+v %+v", res.FailureSamples, res.Latency)
	}
}

func TestWarmupAndMaxRequests(t *testing.T) {
	rec, srv := serve(t, func(_ *recorder, _ recorded, w http.ResponseWriter) {})
	plan := Plan{
		NativeBaseURL: srv.URL, Concurrency: 2, Warmup: 5,
		Paths: []Path{
			{Name: "nowarm", Method: http.MethodGet, URL: "/a", Warmup: intp(0), MaxRequests: 3},
			{Name: "warm", Method: http.MethodGet, URL: "/b", Warmup: intp(2), MaxRequests: 3},
			{Name: "once", Method: http.MethodGet, URL: "/c", Once: true},
		},
	}
	report := run(t, context.Background(), plan)
	for _, c := range []struct {
		name, path      string
		measured, total int
	}{{"nowarm", "/a", 6, 6}, {"warm", "/b", 6, 10}, {"once", "/c", 2, 2}} {
		if got := result(t, report, c.name, PhaseMeasure, "").Requests; got != int64(c.measured) {
			t.Errorf("%s measured = %d, want %d", c.name, got, c.measured)
		}
		if got := len(rec.matching(http.MethodGet, c.path)); got != c.total {
			t.Errorf("%s sent = %d, want %d", c.name, got, c.total)
		}
	}
}

func TestSetupFailureSkipsPath(t *testing.T) {
	rec, srv := serve(t, func(_ *recorder, got recorded, w http.ResponseWriter) {
		if got.path == "/setup" {
			w.WriteHeader(http.StatusConflict)
		}
	})
	plan := Plan{
		NativeBaseURL: srv.URL, Concurrency: 2,
		Paths: []Path{{
			Name: "measured", Method: http.MethodGet, URL: "/m",
			Setup:    []Step{{Method: http.MethodPost, URL: "/setup"}},
			Teardown: []Step{{Method: http.MethodPost, URL: "/teardown"}},
		}},
	}
	res := result(t, run(t, context.Background(), plan), "measured", PhaseMeasure, "")
	if !strings.Contains(res.Skipped, "setup failed for every worker") || res.SkipReason != res.Skipped ||
		!strings.Contains(res.Skipped, "status 409") || len(res.SetupFailures) != 2 || res.Requests != 0 {
		t.Fatalf("result = %+v", res)
	}
	if n := len(rec.matching(http.MethodGet, "/m")) + len(rec.matching(http.MethodPost, "/teardown")); n != 0 {
		t.Fatalf("measured or torn down after a failed setup: %d requests", n)
	}
}

func TestTeardownRunsWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rec, srv := serve(t, func(_ *recorder, got recorded, w http.ResponseWriter) {
		switch got.path {
		case "/start":
			_, _ = io.WriteString(w, `{"session_id":"s-1"}`)
		case "/progress":
			cancel()
		}
	})
	plan := Plan{
		NativeBaseURL: srv.URL, Concurrency: 1, Duration: Duration(time.Hour),
		Paths: []Path{
			{
				Name: "progress", Method: http.MethodPost, URL: "/progress",
				Setup:    []Step{{Method: http.MethodPost, URL: "/start", Capture: []Capture{{Name: "session_id", JSON: "session_id"}}}},
				Teardown: []Step{{Name: "stop", Method: http.MethodDelete, URL: "/stop/${session_id}"}},
			},
			{Name: "never", Method: http.MethodGet, URL: "/never"},
		},
	}
	report := run(t, ctx, plan)
	if !report.Interrupted {
		t.Fatal("report not marked interrupted")
	}
	if got := rec.matching(http.MethodDelete, "/stop/s-1"); len(got) != 1 {
		t.Fatalf("teardown requests = %d, want 1", len(got))
	}
	if stop := result(t, report, "stop", PhaseTeardown, ""); stop.OK != 1 {
		t.Fatalf("stop = %+v", stop)
	}
	if len(rec.matching(http.MethodGet, "/never")) != 0 {
		t.Fatal("a path after the interruption ran")
	}
}

func TestIdentitiesArePinnedAndShareTheWindow(t *testing.T) {
	_, srv := serve(t, func(_ *recorder, got recorded, w http.ResponseWriter) {
		w.Header().Set("X-Request-ID", "req-"+got.header.Get("X-Worker"))
	})
	var log bytes.Buffer
	r := &Runner{
		RequestLog: &log,
		Plan: Plan{
			NativeBaseURL: srv.URL, Concurrency: 2, Duration: Duration(5 * time.Second),
			Bearer: "plan-token",
			Identities: []Identity{
				{Name: "heavy", Bearer: "tok-heavy", ProfileID: "p-heavy", Headers: map[string]string{"User-Agent": "heavy-agent"}, Vars: map[string]string{"item": "i-heavy"}},
				{Name: "light", Bearer: "tok-light", ProfileID: "p-light", Vars: map[string]string{"item": "i-light"}},
			},
			Paths: []Path{
				{Name: "browse", Method: http.MethodGet, URL: "/items/${item}?who=${identity}", MaxRequests: 5, Headers: map[string]string{"X-Worker": "${worker}"}},
				{Name: "admin_only", Method: http.MethodGet, URL: "/admin", Identities: []string{"light"}, MaxRequests: 1, Headers: map[string]string{"X-Worker": "${worker}"}},
			},
		},
	}
	report, err := r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	heavy := result(t, report, "browse", PhaseMeasure, "heavy")
	light := result(t, report, "browse", PhaseMeasure, "light")
	all := result(t, report, "browse", PhaseMeasure, AllIdentities)
	if heavy.Requests == 0 || light.Requests == 0 || all.Requests != heavy.Requests+light.Requests {
		t.Fatalf("requests heavy=%d light=%d all=%d", heavy.Requests, light.Requests, all.Requests)
	}
	if !heavy.StartedAt.Equal(light.StartedAt) || !heavy.FinishedAt.Equal(all.FinishedAt) {
		t.Fatalf("windows differ: %v-%v %v-%v %v-%v", heavy.StartedAt, heavy.FinishedAt, light.StartedAt, light.FinishedAt, all.StartedAt, all.FinishedAt)
	}
	if admin := result(t, report, "admin_only", PhaseMeasure, AllIdentities); admin.Requests != 2 {
		t.Fatalf("admin_only requests = %d, want 2 (light only)", admin.Requests)
	}

	// Every request-log line names one identity per worker, and the server
	// saw only that identity's token, profile, vars and headers.
	tokens := map[string]map[string]bool{}
	sc := bufio.NewScanner(&log)
	lines := 0
	for sc.Scan() {
		var l requestLogLine
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			t.Fatalf("log line %q: %v", sc.Text(), err)
		}
		lines++
		if l.RequestID != fmt.Sprintf("req-%d", l.Worker) || l.Phase != PhaseMeasure || !l.OK || l.Seq < 1 || l.StartedAt.IsZero() {
			t.Fatalf("log line = %+v", l)
		}
		key := fmt.Sprintf("%s/%d", l.Path, l.Worker)
		if tokens[key] == nil {
			tokens[key] = map[string]bool{}
		}
		tokens[key][l.Identity] = true
	}
	if want := int(all.Requests) + 2; lines != want {
		t.Fatalf("log lines = %d, want %d", lines, want)
	}
	for key, ids := range tokens {
		if len(ids) != 1 {
			t.Fatalf("%s ran as %v", key, ids)
		}
	}
}

func TestIdentityRequestsCarryOnlyTheirCredentials(t *testing.T) {
	rec, srv := serve(t, func(_ *recorder, _ recorded, w http.ResponseWriter) {})
	plan := Plan{
		NativeBaseURL: srv.URL, Concurrency: 3, Bearer: "plan-token",
		Identities: []Identity{
			{Name: "heavy", Bearer: "tok-heavy", ProfileID: "p-heavy", Headers: map[string]string{"User-Agent": "heavy-agent"}, Vars: map[string]string{"item": "i-heavy"}},
			{Name: "light", Bearer: "tok-light", ProfileID: "p-light", Vars: map[string]string{"item": "i-light"}},
		},
		Paths: []Path{{Name: "browse", Method: http.MethodGet, URL: "/items/${item}", MaxRequests: 4, Warmup: intp(1), Headers: map[string]string{"X-Worker": "${worker}", "User-Agent": "path-agent"}}},
	}
	run(t, context.Background(), plan)
	byWorker := map[string]string{}
	for _, r := range rec.matching(http.MethodGet, "/items/") {
		who := strings.TrimPrefix(r.header.Get("Authorization"), "Bearer tok-")
		got := fmt.Sprintf("%s %s %s %s", who, r.header.Get("X-Profile-Id"), r.path, r.header.Get("User-Agent"))
		want := map[string]string{
			"heavy": "heavy p-heavy /items/i-heavy heavy-agent",
			"light": "light p-light /items/i-light path-agent",
		}[who]
		if got != want {
			t.Fatalf("request %q, want %q", got, want)
		}
		w := r.header.Get("X-Worker")
		if prev, ok := byWorker[w]; ok && prev != who {
			t.Fatalf("worker %s sent as %s and %s", w, prev, who)
		}
		byWorker[w] = who
	}
	if len(byWorker) != 6 {
		t.Fatalf("workers = %v, want 6", byWorker)
	}
}

func TestEnvExpansionKeepsRequestVariables(t *testing.T) {
	t.Setenv("seq", "from-env")
	t.Setenv("session_id", "from-env")
	t.Setenv("captured", "from-env")
	t.Setenv("BENCH_TERM", "needle")
	rec, srv := serve(t, func(_ *recorder, got recorded, w http.ResponseWriter) {
		if got.path == "/start" {
			_, _ = io.WriteString(w, `{"session_id":"s-9","x":{"y":"captured-value"}}`)
		}
	})
	plan := Plan{
		NativeBaseURL: srv.URL, Concurrency: 1,
		Paths: []Path{
			{Name: "start", Method: http.MethodPost, URL: "/start", Once: true, CaptureSessionID: true, Capture: []Capture{{Name: "captured", JSON: "x.y"}}},
			{Name: "use", Method: http.MethodPost, URL: "/use/${session_id}?q=${BENCH_TERM}", MaxRequests: 1, Body: json.RawMessage(`{"seq":${seq},"c":"${captured}"}`)},
			{Name: "unresolved", Method: http.MethodGet, URL: "/never/${not_defined}", MaxRequests: 3},
		},
	}
	report := run(t, context.Background(), plan)
	uses := rec.matching(http.MethodPost, "/use/")
	if len(uses) != 1 || uses[0].path != "/use/s-9" || uses[0].query != "q=needle" || uses[0].body != `{"seq":1,"c":"captured-value"}` {
		t.Fatalf("use requests = %+v", uses)
	}
	if len(rec.matching(http.MethodGet, "/never")) != 0 {
		t.Fatal("a request with an unresolved variable was sent")
	}
	res := result(t, report, "unresolved", PhaseMeasure, "")
	if res.Requests != 1 || res.Failed != 1 || res.Errors != 1 || !strings.Contains(res.FailureSamples[0].Error, "${not_defined}") {
		t.Fatalf("unresolved result = %+v", res)
	}
}

func TestSessionIDPathSkippedWithoutCapture(t *testing.T) {
	_, srv := serve(t, func(_ *recorder, _ recorded, w http.ResponseWriter) {})
	plan := Plan{NativeBaseURL: srv.URL, Paths: []Path{{Name: "replan", Method: http.MethodPost, URL: "/p/${session_id}/replan", Once: true}}}
	res := result(t, run(t, context.Background(), plan), "replan", PhaseMeasure, "")
	if res.Skipped != "no session_id captured by an earlier path" {
		t.Fatalf("skipped = %q", res.Skipped)
	}
}

func TestLatencyCoversSuccessesOnly(t *testing.T) {
	c := newCollector()
	at := time.Now()
	for i, s := range []sample{
		{status: 200, ok: true, latency: 2 * time.Millisecond},
		{status: 200, ok: true, latency: 4 * time.Millisecond},
		{status: 500, latency: time.Second},
		{err: io.ErrUnexpectedEOF, latency: time.Second},
	} {
		s.startedAt = at.Add(time.Duration(i) * time.Millisecond)
		c.add(s)
	}
	res := c.result(PathResult{}, at, at.Add(time.Second))
	if res.Latency.MaxMs != 4 || res.Latency.MeanMs != 3 || res.Requests != 4 || res.OK != 2 || res.Failed != 2 || res.Errors != 2 ||
		res.StatusCounts[500] != 1 || res.FailureSamples[1].Error != io.ErrUnexpectedEOF.Error() {
		t.Fatalf("result = %+v", res)
	}
}

func TestWorkersReuseTheirConnections(t *testing.T) {
	var opened atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			opened.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)

	report := run(t, context.Background(), Plan{
		NativeBaseURL: srv.URL, Concurrency: 4,
		Identities: []Identity{{Name: "a"}, {Name: "b"}},
		Paths:      []Path{{Name: "list", Method: http.MethodGet, URL: "/items", MaxRequests: 50}},
	})
	if all := result(t, report, "list", PhaseMeasure, AllIdentities); all.OK != 400 {
		t.Fatalf("ok = %d, want 400", all.OK)
	}
	// Each of the eight workers holds one connection at a time; a dial that
	// races a returning connection can add at most one more per worker. With
	// two idle connections kept per host, most of the 400 requests would
	// open their own.
	if n := opened.Load(); n > 16 {
		t.Fatalf("opened %d connections for 8 workers", n)
	}
}

func TestLookupJSON(t *testing.T) {
	doc, err := decodeJSON([]byte(`{"MediaSources":[{"Id":"a"},{"Id":7}],"n":null}`))
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{"MediaSources.0.Id": "a", "MediaSources.1.Id": "7"} {
		if v, ok := lookupJSON(doc, path); !ok || jsonString(v) != want {
			t.Errorf("%s = %v %v, want %s", path, v, ok, want)
		}
	}
	for _, path := range []string{"MediaSources.2.Id", "MediaSources.x", "missing"} {
		if _, ok := lookupJSON(doc, path); ok {
			t.Errorf("%s found", path)
		}
	}
}

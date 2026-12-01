// Package apibench is the hot-path performance harness skeleton for the API
// v2 program: it drives the named hot paths (catalog list/search, home
// sections, playback start/replan/progress/stop, progress writes, jellycompat
// browse) against a running server at configurable concurrency and records
// latency percentiles, throughput, response bytes, allocations, and
// database-query counts in a JSON report.
//
// It records; it does not judge. Budgets and material-regression thresholds
// are maintainer execution input and are applied by whoever compares two
// reports, never by this package.
//
// Allocations and query counts cannot be observed from the client side of an
// HTTP connection, so they come from two optional sources sampled before and
// after each path: the server's Prometheus endpoint (go_memstats_mallocs_total
// and go_memstats_alloc_bytes_total on the root listener's /metrics) and a
// Postgres DSN (pg_stat_database and, when installed, pg_stat_statements).
// Each source is reported as absent when not configured rather than as zero.
package apibench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// SchemaVersion is the report format version. Version 2 added phases,
// identities, ok/failed counts, failure samples, the measured window's
// timestamps, and latency over successful samples only.
const SchemaVersion = 2

// Surfaces a path can target.
const (
	SurfaceNative      = "native"
	SurfaceJellycompat = "jellycompat"
)

// Phases a timed request belongs to.
const (
	PhaseSetup    = "setup"
	PhaseMeasure  = "measure"
	PhaseTeardown = "teardown"
	PhaseAfter    = "after"
)

// AllIdentities is the identity of the aggregate result of a path run by
// several identities.
const AllIdentities = "*"

// teardownGrace bounds teardown once the run is interrupted.
const teardownGrace = 30 * time.Second

// maxFailureSamples caps PathResult.FailureSamples.
const maxFailureSamples = 5

// Path is one hot-path operation to drive.
type Path struct {
	// Name is the stable identifier the report is keyed by.
	Name string `json:"name"`
	// Surface is "native" (API listener) or "jellycompat".
	Surface string `json:"surface"`
	Method  string `json:"method"`
	// URL is relative to the surface's base URL. ${name} references are
	// per-request variables (see the README); ${session_id} is the session
	// captured by a "capture_session_id" path.
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers,omitempty"`
	// Body is an inline JSON body; BodyFile names a file to read instead,
	// resolved relative to Plan.BaseDir (the plan file's directory).
	Body     json.RawMessage `json:"body,omitempty"`
	BodyFile string          `json:"body_file,omitempty"`
	// CaptureSessionID is shorthand for a capture of response.session_id
	// as ${session_id}.
	CaptureSessionID bool `json:"capture_session_id,omitempty"`
	// Once is shorthand for max_requests 1 and no warm-up (mutations that
	// must not be replayed thousands of times).
	Once bool `json:"once,omitempty"`

	// Capture reads values from successful responses into worker variables.
	Capture []Capture `json:"capture,omitempty"`
	// Expect decides which responses count as ok; default any 2xx.
	Expect *Expect `json:"expect,omitempty"`
	// Setup runs once per worker before its warm-up; Teardown and
	// TeardownEach once per worker after the measured window.
	Setup        []Step        `json:"setup,omitempty"`
	Teardown     []Step        `json:"teardown,omitempty"`
	TeardownEach *TeardownEach `json:"teardown_each,omitempty"`
	// AfterEach runs after every successful warm-up and measured request of
	// the worker, with that response's captures in scope: the stop after a
	// measured playback start, so a worker holds one live session at a time
	// rather than accumulating them until teardown. A named AfterEach is
	// timed and reported with phase "after".
	AfterEach *Step `json:"after_each,omitempty"`
	// Warmup overrides Plan.Warmup for this path; 0 disables it.
	Warmup *int `json:"warmup,omitempty"`
	// MaxRequests stops a worker after that many measured requests, or at
	// the end of the duration, whichever comes first. 0 means no limit.
	MaxRequests int `json:"max_requests,omitempty"`
	// Identities restricts the path to the named plan identities.
	Identities []string `json:"identities,omitempty"`
}

// Step is one setup or teardown request. It targets the path's surface
// unless it sets its own. A named step is timed and reported as its own
// PathResult under that name.
type Step struct {
	Name     string            `json:"name,omitempty"`
	Surface  string            `json:"surface,omitempty"`
	Method   string            `json:"method"`
	URL      string            `json:"url"`
	Headers  map[string]string `json:"headers,omitempty"`
	Body     json.RawMessage   `json:"body,omitempty"`
	BodyFile string            `json:"body_file,omitempty"`
	Capture  []Capture         `json:"capture,omitempty"`
	Expect   *Expect           `json:"expect,omitempty"`
}

// TeardownEach runs Step once for every element of the captured list Over,
// with the element bound to ${As}.
type TeardownEach struct {
	Over string `json:"over"`
	As   string `json:"as"`
	Step Step   `json:"step"`
}

// Capture stores the value at JSON (a dotted path; integer segments index
// arrays) of a successful response as ${Name}, or appends it to the list
// Name when Append is set. When gates the capture on the same response.
type Capture struct {
	Name   string     `json:"name"`
	JSON   string     `json:"json"`
	Append bool       `json:"append,omitempty"`
	When   *JSONCheck `json:"when,omitempty"`
}

// Expect lists the statuses that count as ok (default any 2xx) and checks
// on the JSON response body.
type Expect struct {
	Status []int       `json:"status,omitempty"`
	JSON   []JSONCheck `json:"json,omitempty"`
}

// JSONCheck tests the value at a dotted path: Equals compares it with a JSON
// literal, MinLen requires an array, object, or string of at least that
// length, and with neither the value only has to exist. The path is read
// from "path" or, as in a capture's "when", from "json".
type JSONCheck struct {
	Path   string          `json:"path,omitempty"`
	JSON   string          `json:"json,omitempty"`
	Equals json.RawMessage `json:"equals,omitempty"`
	MinLen *int            `json:"min_len,omitempty"`
}

// Identity is one user the plan drives. Bearer and ProfileID authenticate
// native requests, EmbyToken jellycompat ones; Headers apply after them and
// Vars are exposed as ${name}.
type Identity struct {
	Name      string            `json:"name"`
	Bearer    string            `json:"bearer,omitempty"`
	ProfileID string            `json:"profile_id,omitempty"`
	EmbyToken string            `json:"emby_token,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	Vars      map[string]string `json:"vars,omitempty"`
}

// Plan is the harness input: the target, its credentials, and the paths.
type Plan struct {
	// NativeBaseURL is the API listener origin, e.g. http://127.0.0.1:8080.
	NativeBaseURL string `json:"native_base_url"`
	// JellycompatBaseURL is the Jellyfin-protocol listener origin.
	JellycompatBaseURL string `json:"jellycompat_base_url,omitempty"`
	// MetricsURL is the Prometheus endpoint used for allocation deltas.
	MetricsURL string `json:"metrics_url,omitempty"`
	// Bearer and ProfileID authenticate native requests; EmbyToken
	// authenticates jellycompat ones. Values may be ${ENV_VAR} references so
	// a committed plan never holds a credential. They are the one implicit
	// identity when Identities is empty.
	Bearer    string `json:"bearer"`
	ProfileID string `json:"profile_id"`
	EmbyToken string `json:"emby_token,omitempty"`
	// Identities run side by side: each path runs Concurrency workers per
	// participating identity over one shared measured window.
	Identities []Identity `json:"identities,omitempty"`
	// BaseDir resolves relative BodyFile paths. It is not part of the JSON
	// plan; the loader sets it to the plan file's directory.
	BaseDir string `json:"-"`
	// Concurrency is the number of parallel workers per path and identity.
	Concurrency int `json:"concurrency"`
	// Duration bounds each path's measured window.
	Duration Duration `json:"duration"`
	// Warmup requests are sent by each worker (and discarded) before
	// measurement.
	Warmup int `json:"warmup"`
	// CacheState is recorded verbatim ("cold" / "warm") so two reports can
	// be compared like for like.
	CacheState string `json:"cache_state"`
	// Label tags the report (e.g. "v1-baseline", "v2-candidate").
	Label string `json:"label"`
	Paths []Path `json:"paths"`
}

// Duration is a time.Duration that (un)marshals as a Go duration string.
type Duration time.Duration

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

func (d *Duration) UnmarshalJSON(raw []byte) error {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// Report is the JSON output.
type Report struct {
	SchemaVersion int `json:"schema_version"`
	// RunID is the value of ${run} for this run.
	RunID       string       `json:"run_id"`
	Label       string       `json:"label"`
	StartedAt   time.Time    `json:"started_at"`
	FinishedAt  time.Time    `json:"finished_at"`
	CacheState  string       `json:"cache_state"`
	Concurrency int          `json:"concurrency"`
	Duration    Duration     `json:"duration"`
	Target      Target       `json:"target"`
	Paths       []PathResult `json:"paths"`
	// Interrupted is set when the run was canceled; Paths then holds what
	// finished, including the interrupted path's partial window.
	Interrupted bool `json:"interrupted,omitempty"`
	// Notes carries harness-level caveats (a source that was unavailable,
	// a path that was skipped).
	Notes []string `json:"notes,omitempty"`
}

// Target describes what was measured, without credentials.
type Target struct {
	NativeBaseURL      string   `json:"native_base_url"`
	JellycompatBaseURL string   `json:"jellycompat_base_url,omitempty"`
	MetricsSampled     bool     `json:"metrics_sampled"`
	DatabaseSampled    bool     `json:"database_sampled"`
	PgStatStatements   bool     `json:"pg_stat_statements"`
	Identities         []string `json:"identities,omitempty"`
}

// PathResult is one path's measurements, for one phase and one identity.
type PathResult struct {
	Name    string `json:"name"`
	Phase   string `json:"phase"`
	Surface string `json:"surface"`
	Method  string `json:"method"`
	URL     string `json:"url"`
	// Identity is the identity the result covers, "*" for the aggregate of
	// all of them; empty when the plan lists no identities.
	Identity string `json:"identity,omitempty"`
	// StartedAt and FinishedAt bound the measured window (after warm-up);
	// for a setup or teardown step, its first and last sample.
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	// Requests counts every attempt, including those that failed before
	// they were sent (an unresolved variable). Errors counts transport
	// failures, unsent requests, and statuses >= 400. OK and Failed split
	// Requests by the path's expect rules (default any 2xx).
	Requests     int64       `json:"requests"`
	Errors       int64       `json:"errors"`
	OK           int64       `json:"ok"`
	Failed       int64       `json:"failed"`
	StatusCounts map[int]int `json:"status_counts"`
	Elapsed      Duration    `json:"elapsed"`
	// ThroughputRPS is Requests over Elapsed.
	ThroughputRPS float64 `json:"throughput_rps"`
	// Latency covers ok samples only.
	Latency       Latency `json:"latency"`
	ResponseBytes Bytes   `json:"response_bytes"`
	// Allocations and Queries are per-request averages derived from
	// server-side deltas over the measured window. Nil when the source was
	// not configured, and on per-identity results (the server cannot split
	// them by identity).
	Allocations    *AllocDelta     `json:"allocations,omitempty"`
	Queries        *QueryDelta     `json:"database_queries,omitempty"`
	FailureSamples []FailureSample `json:"failure_samples,omitempty"`
	// SetupFailures names each worker whose setup failed, with the reason.
	SetupFailures []string `json:"setup_failures,omitempty"`
	// Skipped is the reason the path did not run (empty when it ran);
	// SkipReason repeats it for readers of schema 2.
	Skipped    string `json:"skipped,omitempty"`
	SkipReason string `json:"skip_reason,omitempty"`
}

// FailureSample is one failed request: its status and the start of its body,
// or the transport error.
type FailureSample struct {
	Status int    `json:"status,omitempty"`
	Body   string `json:"body,omitempty"`
	Error  string `json:"error,omitempty"`
}

// Latency holds percentiles in milliseconds.
type Latency struct {
	P50Ms  float64 `json:"p50_ms"`
	P95Ms  float64 `json:"p95_ms"`
	P99Ms  float64 `json:"p99_ms"`
	MaxMs  float64 `json:"max_ms"`
	MeanMs float64 `json:"mean_ms"`
}

// Bytes summarizes response sizes.
type Bytes struct {
	Total int64   `json:"total"`
	Mean  float64 `json:"mean"`
	Max   int64   `json:"max"`
}

// AllocDelta is the server-side allocation delta over the window.
type AllocDelta struct {
	MallocsTotal     float64 `json:"mallocs_total"`
	AllocBytesTotal  float64 `json:"alloc_bytes_total"`
	MallocsPerReq    float64 `json:"mallocs_per_request"`
	AllocBytesPerReq float64 `json:"alloc_bytes_per_request"`
}

// QueryDelta is the database activity delta over the window.
type QueryDelta struct {
	// From pg_stat_database: transactions committed and rows returned.
	XactCommit  int64 `json:"xact_commit"`
	TupReturned int64 `json:"tup_returned"`
	TupFetched  int64 `json:"tup_fetched"`
	// From pg_stat_statements when installed: total statement calls.
	StatementCalls *int64  `json:"statement_calls,omitempty"`
	CallsPerReq    float64 `json:"statement_calls_per_request,omitempty"`
	XactPerReq     float64 `json:"xact_commit_per_request"`
}

// Sampler observes server-side counters before and after a window.
type Sampler interface {
	Sample(ctx context.Context) (map[string]float64, error)
	Name() string
}

// Runner executes a Plan.
type Runner struct {
	Plan     Plan
	Client   *http.Client
	Metrics  Sampler // optional
	Database Sampler // optional
	Log      io.Writer
	// RequestLog, when set, receives one NDJSON line per timed request.
	RequestLog io.Writer

	runID      string
	keep       map[string]bool
	identities []*Identity
	// state holds each worker slot's captures across paths, keyed by
	// identity name and the worker's index within the identity.
	state map[slotKey]*slotState
	logMu sync.Mutex
}

type slotKey struct {
	identity string
	index    int
}

type slotState struct {
	vars  map[string]string
	lists map[string][]string
}

// Run drives every path and returns the report. When ctx is canceled the
// current path's workers stop, its teardown still runs, and the partial
// report is returned with Interrupted set.
func (r *Runner) Run(ctx context.Context) (*Report, error) {
	if r.Client == nil {
		r.Client = &http.Client{Timeout: 60 * time.Second}
	}
	if r.Log == nil {
		r.Log = io.Discard
	}
	if r.Plan.Concurrency <= 0 {
		r.Plan.Concurrency = 1
	}
	if time.Duration(r.Plan.Duration) <= 0 {
		r.Plan.Duration = Duration(10 * time.Second)
	}
	if r.Plan.NativeBaseURL == "" {
		return nil, errors.New("apibench: native_base_url is required")
	}
	if err := r.prepare(); err != nil {
		return nil, fmt.Errorf("apibench: %w", err)
	}

	report := &Report{
		SchemaVersion: SchemaVersion,
		RunID:         r.runID,
		Label:         r.Plan.Label,
		StartedAt:     time.Now().UTC(),
		CacheState:    r.Plan.CacheState,
		Concurrency:   r.Plan.Concurrency,
		Duration:      r.Plan.Duration,
		Target: Target{
			NativeBaseURL:      r.Plan.NativeBaseURL,
			JellycompatBaseURL: r.Plan.JellycompatBaseURL,
			MetricsSampled:     r.Metrics != nil,
			DatabaseSampled:    r.Database != nil,
		},
	}
	for _, id := range r.Plan.Identities {
		report.Target.Identities = append(report.Target.Identities, id.Name)
	}
	if db, ok := r.Database.(interface{ HasStatements() bool }); ok {
		report.Target.PgStatStatements = db.HasStatements()
	}

	for i := range r.Plan.Paths {
		if ctx.Err() != nil {
			break
		}
		p := &r.Plan.Paths[i]
		results, err := r.runPath(ctx, p)
		if err != nil {
			return nil, fmt.Errorf("apibench: path %s: %w", p.Name, err)
		}
		report.Paths = append(report.Paths, results...)
		for _, res := range results {
			r.logf("%-24s %-8s %-10s %6d req %6.1f rps p50=%.1fms p95=%.1fms p99=%.1fms failed=%d%s\n",
				res.Name, res.Phase, res.Identity, res.Requests, res.ThroughputRPS,
				res.Latency.P50Ms, res.Latency.P95Ms, res.Latency.P99Ms, res.Failed, skipSuffix(res))
		}
	}
	if err := ctx.Err(); err != nil {
		report.Interrupted = true
		report.Notes = append(report.Notes, fmt.Sprintf("run interrupted (%v); later paths did not run", err))
	}
	report.FinishedAt = time.Now().UTC()
	return report, nil
}

func skipSuffix(res PathResult) string {
	if res.Skipped == "" {
		return ""
	}
	return " skipped: " + res.Skipped
}

// prepare resolves identities, expands ${ENV} references at load time, and
// checks the plan's references.
func (r *Runner) prepare() error {
	r.runID = uuid.NewString()
	r.state = map[slotKey]*slotState{}
	r.keep = map[string]bool{sessionIDVar: true}
	for _, n := range reservedVars {
		r.keep[n] = true
	}
	for _, id := range r.Plan.Identities {
		for k := range id.Vars {
			r.keep[k] = true
		}
	}
	addCaptures := func(cs []Capture) {
		for _, c := range cs {
			r.keep[c.Name] = true
		}
	}
	for _, p := range r.Plan.Paths {
		addCaptures(p.Capture)
		for _, s := range append(append([]Step(nil), p.Setup...), p.Teardown...) {
			addCaptures(s.Capture)
		}
		if p.TeardownEach != nil {
			r.keep[p.TeardownEach.As] = true
			r.keep[p.TeardownEach.Over] = true
			addCaptures(p.TeardownEach.Step.Capture)
		}
		if p.AfterEach != nil {
			addCaptures(p.AfterEach.Capture)
		}
	}

	expand := func(s string) string { return expandEnv(s, r.keep) }
	r.Plan.Bearer = expand(r.Plan.Bearer)
	r.Plan.EmbyToken = expand(r.Plan.EmbyToken)
	r.Plan.ProfileID = expand(r.Plan.ProfileID)
	if len(r.Plan.Identities) == 0 {
		r.identities = []*Identity{{Bearer: r.Plan.Bearer, ProfileID: r.Plan.ProfileID, EmbyToken: r.Plan.EmbyToken}}
	} else {
		seen := map[string]bool{}
		for i := range r.Plan.Identities {
			id := r.Plan.Identities[i]
			if id.Name == "" || id.Name == AllIdentities || seen[id.Name] {
				return fmt.Errorf("identity %d: name %q must be unique, non-empty, and not %q", i, id.Name, AllIdentities)
			}
			seen[id.Name] = true
			id.Bearer, id.ProfileID, id.EmbyToken = expand(id.Bearer), expand(id.ProfileID), expand(id.EmbyToken)
			id.Headers = expandMap(id.Headers, expand)
			id.Vars = expandMap(id.Vars, expand)
			r.identities = append(r.identities, &id)
		}
	}
	for _, p := range r.Plan.Paths {
		for _, name := range p.Identities {
			if r.identity(name) == nil {
				return fmt.Errorf("path %s: unknown identity %q", p.Name, name)
			}
		}
		if p.TeardownEach != nil && (p.TeardownEach.Over == "" || p.TeardownEach.As == "") {
			return fmt.Errorf("path %s: teardown_each needs over and as", p.Name)
		}
	}
	return nil
}

func expandMap(m map[string]string, expand func(string) string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = expand(v)
	}
	return out
}

func (r *Runner) identity(name string) *Identity {
	if len(r.Plan.Identities) == 0 {
		return nil
	}
	for _, id := range r.identities {
		if id.Name == name {
			return id
		}
	}
	return nil
}

// request is a Step with its body loaded and ${ENV} references expanded.
type request struct {
	name    string
	phase   string
	surface string
	method  string
	url     string
	headers map[string]string
	body    *string
	capture []Capture
	expect  *Expect
}

func (r *Runner) compile(s Step, phase, defaultSurface string) (*request, error) {
	expand := func(v string) string { return expandEnv(v, r.keep) }
	q := &request{
		name:    s.Name,
		phase:   phase,
		surface: s.Surface,
		method:  s.Method,
		url:     expand(s.URL),
		headers: expandMap(s.Headers, expand),
		capture: s.Capture,
		expect:  s.Expect,
	}
	if q.surface == "" {
		q.surface = defaultSurface
	}
	switch {
	case s.BodyFile != "":
		name := s.BodyFile
		if !filepath.IsAbs(name) && r.Plan.BaseDir != "" {
			name = filepath.Join(r.Plan.BaseDir, name)
		}
		raw, err := os.ReadFile(filepath.Clean(name))
		if err != nil {
			return nil, err
		}
		b := expand(string(raw))
		q.body = &b
	case len(s.Body) > 0:
		b := expand(string(s.Body))
		q.body = &b
	}
	return q, nil
}

// worker is one goroutine's view of a path: its identity, its slot's
// captures, and its request sequence.
type worker struct {
	index    int // across all identities of the path
	identity *Identity
	slot     *slotState
	seq      int64
	setupErr error
}

// pathRun is one path's compiled requests, workers, and samples.
type pathRun struct {
	path        *Path
	main        *request
	setup       []*request
	teardown    []*request
	each        *request
	after       *request
	warmup      int
	maxRequests int

	idents    []*Identity
	multi     bool
	workers   []*worker
	measure   *resultSet
	steps     map[string]*resultSet // named setup/teardown steps, by phase and name
	stepOrder []string
	mu        sync.Mutex
}

func (r *Runner) runPath(ctx context.Context, p *Path) ([]PathResult, error) {
	run, err := r.newPathRun(p)
	if err != nil {
		return nil, err
	}
	if reason := r.skipReason(run); reason != "" {
		res := run.measure.results(time.Time{}, time.Time{})
		for i := range res {
			res[i].Skipped, res[i].SkipReason = reason, reason
		}
		return res, nil
	}

	ready, setupFailures := r.setupAndWarm(ctx, run)

	// The measured window, shared by every identity.
	before, beforeDB := r.sampleAll(ctx)
	start := time.Now()
	r.measureWindow(ctx, run, ready, start.Add(time.Duration(r.Plan.Duration)))
	end := time.Now()
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	after, afterDB := r.sampleAll(sctx)
	cancel()

	r.tearDown(ctx, run)

	results := run.measure.results(start, end)
	agg := &results[len(results)-1]
	agg.SetupFailures = setupFailures
	if len(ready) == 0 && len(setupFailures) > 0 {
		reason := "setup failed for every worker: " + setupFailures[0]
		for i := range results {
			results[i].Skipped, results[i].SkipReason = reason, reason
		}
	}
	agg.Allocations = allocDelta(before, after, agg.Requests)
	agg.Queries = queryDelta(beforeDB, afterDB, agg.Requests)
	out := append(append(run.stepResults(PhaseSetup), results...), run.stepResults(PhaseAfter)...)
	return append(out, run.stepResults(PhaseTeardown)...), nil
}

// newPathRun compiles a path's requests and assigns its workers to their
// identities' slots.
func (r *Runner) newPathRun(p *Path) (*pathRun, error) {
	mainStep := Step{
		Method: p.Method, URL: p.URL, Headers: p.Headers, Body: p.Body, BodyFile: p.BodyFile,
		Capture: p.Capture, Expect: p.Expect,
	}
	if p.CaptureSessionID {
		mainStep.Capture = append(append([]Capture(nil), mainStep.Capture...), Capture{Name: sessionIDVar, JSON: sessionIDVar})
	}
	run := &pathRun{path: p, multi: len(r.Plan.Identities) > 0, steps: map[string]*resultSet{}, warmup: r.Plan.Warmup, maxRequests: p.MaxRequests}
	var err error
	if run.main, err = r.compile(mainStep, PhaseMeasure, p.Surface); err != nil {
		return nil, err
	}
	run.main.name = p.Name
	if run.setup, err = r.compileAll(p.Setup, PhaseSetup, p.Surface); err != nil {
		return nil, err
	}
	if run.teardown, err = r.compileAll(p.Teardown, PhaseTeardown, p.Surface); err != nil {
		return nil, err
	}
	if p.TeardownEach != nil {
		if run.each, err = r.compile(p.TeardownEach.Step, PhaseTeardown, p.Surface); err != nil {
			return nil, err
		}
	}
	if p.AfterEach != nil {
		if run.after, err = r.compile(*p.AfterEach, PhaseAfter, p.Surface); err != nil {
			return nil, err
		}
	}
	if p.Warmup != nil {
		run.warmup = *p.Warmup
	}
	if p.Once {
		run.warmup, run.maxRequests = 0, 1
	}

	run.idents = r.identities
	if len(p.Identities) > 0 {
		run.idents = nil
		for _, name := range p.Identities {
			run.idents = append(run.idents, r.identity(name))
		}
	}
	for _, id := range run.idents {
		for j := 0; j < r.Plan.Concurrency; j++ {
			key := slotKey{identity: id.Name, index: j}
			slot := r.state[key]
			if slot == nil {
				slot = &slotState{vars: map[string]string{}, lists: map[string][]string{}}
				r.state[key] = slot
			}
			run.workers = append(run.workers, &worker{index: len(run.workers), identity: id, slot: slot})
		}
	}
	run.measure = run.newResultSet(run.main)
	return run, nil
}

func (r *Runner) compileAll(steps []Step, phase, surface string) ([]*request, error) {
	out := make([]*request, 0, len(steps))
	for _, s := range steps {
		q, err := r.compile(s, phase, surface)
		if err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, nil
}

// skipReason is why a path cannot run at all, or "".
func (r *Runner) skipReason(run *pathRun) string {
	if run.path.Surface == SurfaceJellycompat && r.Plan.JellycompatBaseURL == "" {
		return "jellycompat_base_url not configured"
	}
	// A path that reads ${session_id} without setting it up itself needs
	// an earlier path to have captured one.
	if len(run.setup) > 0 || !run.main.references(sessionIDVar) || run.main.captures(sessionIDVar) {
		return ""
	}
	for _, w := range run.workers {
		if _, ok := w.slot.vars[sessionIDVar]; ok {
			return ""
		}
	}
	return "no session_id captured by an earlier path"
}

// setupAndWarm runs each worker's setup, then its warm-up, and returns the
// workers ready to measure plus a line per worker whose setup failed.
func (r *Runner) setupAndWarm(ctx context.Context, run *pathRun) (ready []*worker, failures []string) {
	eachWorker(run.workers, func(w *worker) {
		for _, q := range run.setup {
			s := r.exec(ctx, w, q, nil)
			run.record(r, q, s)
			if !s.ok {
				w.setupErr = fmt.Errorf("setup %s %s: %s", q.method, q.url, s.reason())
				return
			}
		}
		for i := 0; i < run.warmup && ctx.Err() == nil; i++ {
			if s := r.exec(ctx, w, run.main, nil); s.ok && run.after != nil {
				r.exec(ctx, w, run.after, nil)
			}
		}
	})
	for _, w := range run.workers {
		if w.setupErr != nil {
			failures = append(failures, fmt.Sprintf("worker %d%s: %v", w.index, identitySuffix(w.identity), w.setupErr))
			continue
		}
		ready = append(ready, w)
	}
	return ready, failures
}

func (r *Runner) measureWindow(ctx context.Context, run *pathRun, ready []*worker, deadline time.Time) {
	eachWorker(ready, func(w *worker) {
		for n := 0; run.maxRequests == 0 || n < run.maxRequests; n++ {
			if ctx.Err() != nil || time.Now().After(deadline) {
				return
			}
			s := r.exec(ctx, w, run.main, nil)
			if s.err != nil && ctx.Err() != nil {
				return // aborted by the interruption, not answered by the server
			}
			run.record(r, run.main, s)
			if s.unsent {
				return // an unresolved variable stays unresolved
			}
			if s.ok && run.after != nil {
				run.record(r, run.after, r.exec(ctx, w, run.after, nil))
			}
		}
	})
}

// tearDown runs teardown_each over every worker's captured list, then the
// teardown steps of every worker whose setup succeeded. Once ctx is
// canceled it allows teardownGrace more.
func (r *Runner) tearDown(ctx context.Context, run *pathRun) {
	tctx, stop := teardownContext(ctx)
	defer stop()
	eachWorker(run.workers, func(w *worker) {
		if run.each != nil {
			te := run.path.TeardownEach
			list := w.slot.lists[te.Over]
			delete(w.slot.lists, te.Over)
			for _, v := range list {
				run.record(r, run.each, r.exec(tctx, w, run.each, map[string]string{te.As: v}))
			}
		}
		if w.setupErr != nil {
			return
		}
		for _, q := range run.teardown {
			run.record(r, q, r.exec(tctx, w, q, nil))
		}
	})
}

func (run *pathRun) stepResults(phase string) []PathResult {
	var out []PathResult
	for _, key := range run.stepOrder {
		if strings.HasPrefix(key, phase+"/") {
			out = append(out, run.steps[key].results(time.Time{}, time.Time{})...)
		}
	}
	return out
}

func identitySuffix(id *Identity) string {
	if id.Name == "" {
		return ""
	}
	return " (" + id.Name + ")"
}

// teardownContext follows ctx until it is canceled, then allows
// teardownGrace more for teardown to finish.
func teardownContext(ctx context.Context) (context.Context, context.CancelFunc) {
	tctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(teardownGrace, cancel) })
	return tctx, func() { stop(); cancel() }
}

func eachWorker(ws []*worker, fn func(*worker)) {
	var wg sync.WaitGroup
	for _, w := range ws {
		wg.Go(func() { fn(w) })
	}
	wg.Wait()
}

func (q *request) references(name string) bool {
	ref := "${" + name + "}"
	if strings.Contains(q.url, ref) || (q.body != nil && strings.Contains(*q.body, ref)) {
		return true
	}
	for _, v := range q.headers {
		if strings.Contains(v, ref) {
			return true
		}
	}
	return false
}

func (q *request) captures(name string) bool {
	for _, c := range q.capture {
		if c.Name == name {
			return true
		}
	}
	return false
}

// sample is one executed request.
type sample struct {
	worker    int
	identity  string
	seq       int64
	startedAt time.Time
	latency   time.Duration
	status    int
	raw       []byte
	requestID string
	err       error
	unsent    bool
	ok        bool
	failure   string // why a response counted as failed
}

func (s sample) reason() string {
	switch {
	case s.err != nil:
		return s.err.Error()
	case s.failure != "":
		return fmt.Sprintf("status %d: %s", s.status, s.failure)
	}
	return fmt.Sprintf("status %d", s.status)
}

// exec sends one request as worker w. extra binds teardown_each's variable.
func (r *Runner) exec(ctx context.Context, w *worker, q *request, extra map[string]string) sample {
	w.seq++
	s := sample{worker: w.index, identity: w.identity.Name, seq: w.seq, startedAt: time.Now().UTC()}
	lookup := func(name string) (string, bool) {
		if v, ok := extra[name]; ok {
			return v, true
		}
		switch name {
		case varSeq:
			return strconv.FormatInt(s.seq, 10), true
		case varUUID:
			return uuid.NewString(), true
		case varWorker:
			return strconv.Itoa(w.index), true
		case varRun:
			return r.runID, true
		case varIdentity:
			return w.identity.Name, true
		}
		if v, ok := w.slot.vars[name]; ok {
			return v, true
		}
		v, ok := w.identity.Vars[name]
		return v, ok
	}
	req, err := r.build(ctx, w.identity, q, lookup)
	if err != nil {
		s.err, s.unsent = err, true
		return s
	}
	start := time.Now()
	resp, err := r.Client.Do(req)
	if err != nil {
		s.latency, s.err = time.Since(start), err
		return s
	}
	s.raw, err = io.ReadAll(resp.Body)
	s.latency = time.Since(start)
	if closeErr := resp.Body.Close(); err == nil {
		err = closeErr
	}
	s.status, s.err = resp.StatusCode, err
	s.requestID = resp.Header.Get("X-Request-ID")
	if s.err != nil {
		return s
	}
	var doc any
	parsed := false
	docFor := func() any {
		if !parsed {
			parsed = true
			doc, _ = decodeJSON(s.raw)
		}
		return doc
	}
	s.ok, s.failure = q.expect.check(s.status, docFor)
	if !s.ok {
		return s
	}
	for _, c := range q.capture {
		if c.When != nil {
			if ok, _ := c.When.check(docFor()); !ok {
				continue
			}
		}
		v, found := lookupJSON(docFor(), c.JSON)
		if !found || v == nil {
			continue
		}
		if c.Append {
			w.slot.lists[c.Name] = append(w.slot.lists[c.Name], jsonString(v))
		} else {
			w.slot.vars[c.Name] = jsonString(v)
		}
	}
	return s
}

func (r *Runner) build(ctx context.Context, id *Identity, q *request, lookup func(string) (string, bool)) (*http.Request, error) {
	base := r.Plan.NativeBaseURL
	if q.surface == SurfaceJellycompat {
		if r.Plan.JellycompatBaseURL == "" {
			return nil, errors.New("jellycompat_base_url not configured")
		}
		base = r.Plan.JellycompatBaseURL
	}
	u, err := expandVars(q.url, lookup)
	if err != nil {
		return nil, err
	}
	var rd io.Reader
	if q.body != nil {
		b, err := expandVars(*q.body, lookup)
		if err != nil {
			return nil, err
		}
		rd = strings.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, q.method, base+u, rd)
	if err != nil {
		return nil, err
	}
	if q.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range id.authHeaders(q.surface) {
		req.Header.Set(k, v)
	}
	for _, hs := range []map[string]string{q.headers, id.Headers} {
		for k, v := range hs {
			v, err := expandVars(v, lookup)
			if err != nil {
				return nil, err
			}
			req.Header.Set(k, v)
		}
	}
	return req, nil
}

// authHeaders are the identity's credentials for a surface.
func (id *Identity) authHeaders(surface string) map[string]string {
	h := map[string]string{}
	if surface == SurfaceJellycompat {
		if id.EmbyToken != "" {
			h["X-Emby-Token"] = id.EmbyToken
		}
		return h
	}
	if id.Bearer != "" {
		h["Authorization"] = "Bearer " + id.Bearer
	}
	if id.ProfileID != "" {
		h["X-Profile-Id"] = id.ProfileID
	}
	return h
}

// check reports whether a response is ok: its status is listed (any 2xx by
// default) and every JSON check passes.
func (e *Expect) check(status int, doc func() any) (bool, string) {
	if e == nil || len(e.Status) == 0 {
		if status < 200 || status > 299 {
			return false, "status not 2xx"
		}
	} else {
		listed := false
		for _, st := range e.Status {
			listed = listed || st == status
		}
		if !listed {
			return false, fmt.Sprintf("status not in %v", e.Status)
		}
	}
	if e == nil {
		return true, ""
	}
	for _, c := range e.JSON {
		if ok, why := c.check(doc()); !ok {
			return false, why
		}
	}
	return true, ""
}

func (c *JSONCheck) path() string {
	if c.Path != "" {
		return c.Path
	}
	return c.JSON
}

func (c *JSONCheck) check(doc any) (bool, string) {
	v, found := lookupJSON(doc, c.path())
	switch {
	case !found:
		return false, fmt.Sprintf("json %q missing", c.path())
	case len(c.Equals) > 0 && !jsonEqual(v, c.Equals):
		return false, fmt.Sprintf("json %q is %s, want %s", c.path(), jsonString(v), string(c.Equals))
	case c.MinLen != nil && jsonLen(v) < *c.MinLen:
		return false, fmt.Sprintf("json %q has length %d, want at least %d", c.path(), jsonLen(v), *c.MinLen)
	}
	return true, ""
}

// record adds a timed sample: every measured request, and setup or teardown
// requests of named steps. It also writes the request-log line.
func (run *pathRun) record(r *Runner, q *request, s sample) {
	set := run.measure
	if q.phase != PhaseMeasure {
		if q.name == "" {
			return
		}
		set = run.stepSet(q)
	}
	set.add(s)
	r.writeRequestLog(q, s)
}

// stepSet is the result set of a named setup or teardown step, created on
// its first sample.
func (run *pathRun) stepSet(q *request) *resultSet {
	key := q.phase + "/" + q.name
	run.mu.Lock()
	defer run.mu.Unlock()
	set := run.steps[key]
	if set == nil {
		set = run.newResultSet(q)
		run.steps[key] = set
		run.stepOrder = append(run.stepOrder, key)
	}
	return set
}

type requestLogLine struct {
	Path      string    `json:"path"`
	Phase     string    `json:"phase"`
	Identity  string    `json:"identity"`
	Worker    int       `json:"worker"`
	Seq       int64     `json:"seq"`
	RequestID string    `json:"request_id"`
	Status    int       `json:"status"`
	Ms        float64   `json:"ms"`
	OK        bool      `json:"ok"`
	StartedAt time.Time `json:"started_at"`
}

func (r *Runner) writeRequestLog(q *request, s sample) {
	if r.RequestLog == nil {
		return
	}
	line, err := json.Marshal(requestLogLine{
		Path: q.name, Phase: q.phase, Identity: s.identity, Worker: s.worker, Seq: s.seq,
		RequestID: s.requestID, Status: s.status, Ms: ms(s.latency), OK: s.ok, StartedAt: s.startedAt,
	})
	if err != nil {
		return
	}
	r.logMu.Lock()
	defer r.logMu.Unlock()
	if _, err := r.RequestLog.Write(append(line, '\n')); err != nil {
		r.logf("request log write failed: %v\n", err)
	}
}

// resultSet is one reported name and phase: a collector per identity plus
// the aggregate.
type resultSet struct {
	q          *request
	multi      bool
	order      []string
	byIdentity map[string]*collector
	all        *collector
}

func (run *pathRun) newResultSet(q *request) *resultSet {
	set := &resultSet{q: q, multi: run.multi, byIdentity: map[string]*collector{}, all: newCollector()}
	if run.multi {
		for _, id := range run.idents {
			set.order = append(set.order, id.Name)
			set.byIdentity[id.Name] = newCollector()
		}
	}
	return set
}

func (set *resultSet) add(s sample) {
	set.all.add(s)
	if c := set.byIdentity[s.identity]; c != nil {
		c.add(s)
	}
}

// results renders one PathResult per identity and the aggregate last. A
// zero window uses each collector's first and last sample.
func (set *resultSet) results(start, end time.Time) []PathResult {
	base := PathResult{Name: set.q.name, Phase: set.q.phase, Surface: set.q.surface, Method: set.q.method, URL: set.q.url}
	var out []PathResult
	for _, name := range set.order {
		res := set.byIdentity[name].result(base, start, end)
		res.Identity = name
		out = append(out, res)
	}
	agg := set.all.result(base, start, end)
	if set.multi {
		agg.Identity = AllIdentities
	}
	return append(out, agg)
}

type collector struct {
	mu        sync.Mutex
	requests  int64
	errors    int64
	ok        int64
	status    map[int]int
	latencies []time.Duration
	bytesSum  int64
	bytesMax  int64
	failures  []FailureSample
	first     time.Time
	last      time.Time
}

func newCollector() *collector { return &collector{status: map[int]int{}} }

func (c *collector) add(s sample) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests++
	if s.err != nil || s.status >= 400 {
		c.errors++
	}
	if s.err == nil {
		c.status[s.status]++
		n := int64(len(s.raw))
		c.bytesSum += n
		c.bytesMax = max(c.bytesMax, n)
	}
	if s.ok {
		c.ok++
		c.latencies = append(c.latencies, s.latency)
	} else if len(c.failures) < maxFailureSamples {
		c.failures = append(c.failures, s.failureSample())
	}
	if c.first.IsZero() || s.startedAt.Before(c.first) {
		c.first = s.startedAt
	}
	if end := s.startedAt.Add(s.latency); end.After(c.last) {
		c.last = end
	}
}

func (s sample) failureSample() FailureSample {
	f := FailureSample{Status: s.status, Body: string(s.raw[:min(len(s.raw), 200)])}
	switch {
	case s.err != nil:
		f.Error = s.err.Error()
	case s.failure != "":
		f.Error = s.failure
	}
	return f
}

func (c *collector) result(res PathResult, start, end time.Time) PathResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	if start.IsZero() {
		start, end = c.first, c.last
	}
	res.StartedAt, res.FinishedAt = start.UTC(), end.UTC()
	res.Requests, res.Errors, res.OK, res.Failed = c.requests, c.errors, c.ok, c.requests-c.ok
	res.StatusCounts = make(map[int]int, len(c.status))
	for k, v := range c.status {
		res.StatusCounts[k] = v
	}
	elapsed := end.Sub(start)
	res.Elapsed = Duration(elapsed)
	if elapsed > 0 {
		res.ThroughputRPS = float64(c.requests) / elapsed.Seconds()
	}
	res.Latency = percentiles(c.latencies)
	res.ResponseBytes = Bytes{Total: c.bytesSum, Max: c.bytesMax}
	if c.requests > 0 {
		res.ResponseBytes.Mean = float64(c.bytesSum) / float64(c.requests)
	}
	res.FailureSamples = append([]FailureSample(nil), c.failures...)
	return res
}

func allocDelta(before, after map[string]float64, requests int64) *AllocDelta {
	if before == nil || after == nil {
		return nil
	}
	d := &AllocDelta{
		MallocsTotal:    after["go_memstats_mallocs_total"] - before["go_memstats_mallocs_total"],
		AllocBytesTotal: after["go_memstats_alloc_bytes_total"] - before["go_memstats_alloc_bytes_total"],
	}
	if requests > 0 {
		d.MallocsPerReq = d.MallocsTotal / float64(requests)
		d.AllocBytesPerReq = d.AllocBytesTotal / float64(requests)
	}
	return d
}

func queryDelta(before, after map[string]float64, requests int64) *QueryDelta {
	if before == nil || after == nil {
		return nil
	}
	q := &QueryDelta{
		XactCommit:  int64(after["xact_commit"] - before["xact_commit"]),
		TupReturned: int64(after["tup_returned"] - before["tup_returned"]),
		TupFetched:  int64(after["tup_fetched"] - before["tup_fetched"]),
	}
	if calls, ok := after["statement_calls"]; ok {
		delta := int64(calls - before["statement_calls"])
		q.StatementCalls = &delta
		if requests > 0 {
			q.CallsPerReq = float64(delta) / float64(requests)
		}
	}
	if requests > 0 {
		q.XactPerReq = float64(q.XactCommit) / float64(requests)
	}
	return q
}

func (r *Runner) sampleAll(ctx context.Context) (metrics, db map[string]float64) {
	if r.Metrics != nil {
		m, err := r.Metrics.Sample(ctx)
		if err != nil {
			r.logf("metrics sample failed: %v\n", err)
		} else {
			metrics = m
		}
	}
	if r.Database != nil {
		d, err := r.Database.Sample(ctx)
		if err != nil {
			r.logf("database sample failed: %v\n", err)
		} else {
			db = d
		}
	}
	return metrics, db
}

// logf writes progress to the configured log; a failed write to a progress
// log is not a measurement failure.
func (r *Runner) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(r.Log, format, args...)
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func percentiles(d []time.Duration) Latency {
	if len(d) == 0 {
		return Latency{}
	}
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	at := func(p float64) float64 {
		idx := int(math.Ceil(p*float64(len(d)))) - 1
		if idx < 0 {
			idx = 0
		}
		if idx >= len(d) {
			idx = len(d) - 1
		}
		return ms(d[idx])
	}
	var sum time.Duration
	for _, v := range d {
		sum += v
	}
	return Latency{
		P50Ms:  at(0.50),
		P95Ms:  at(0.95),
		P99Ms:  at(0.99),
		MaxMs:  ms(d[len(d)-1]),
		MeanMs: float64(sum) / float64(len(d)) / float64(time.Millisecond),
	}
}

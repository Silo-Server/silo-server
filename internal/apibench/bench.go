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
	"net/http"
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
	// IncludesAfterEach: the window also held the path's after_each requests,
	// so per-request figures cost one measured request plus its cleanup.
	IncludesAfterEach bool `json:"includes_after_each,omitempty"`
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
	// IncludesAfterEach: the window also held the path's after_each requests,
	// so per-request figures cost one measured request plus its cleanup.
	IncludesAfterEach bool `json:"includes_after_each,omitempty"`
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
	if r.Plan.Concurrency <= 0 {
		r.Plan.Concurrency = 1
	}
	if r.Client == nil {
		r.Client = newClient(r.Plan.Concurrency * max(1, len(r.Plan.Identities)))
	}
	if r.Log == nil {
		r.Log = io.Discard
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

// newClient keeps one idle connection per worker, so each worker reuses its
// connection. Go's default transport keeps two per host and closes the rest
// after every request; at a few dozen workers the closed connections' TIME_WAIT
// sockets use up the client's ephemeral ports within a minute, and later
// requests fail to connect.
func newClient(workers int) *http.Client {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		base = &http.Transport{}
	}
	t := base.Clone()
	t.MaxIdleConns = 0 // no limit across hosts
	t.MaxIdleConnsPerHost = workers
	return &http.Client{Timeout: 60 * time.Second, Transport: t}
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
	r.identities = nil
	// Credentials come from the environment alone: ${run} or ${seq} in a
	// token must not become the run ID. Left unexpanded, they fail the request.
	cred := func(s string) string { return expandEnv(s, nil) }
	r.Plan.Bearer = cred(r.Plan.Bearer)
	r.Plan.EmbyToken = cred(r.Plan.EmbyToken)
	r.Plan.ProfileID = cred(r.Plan.ProfileID)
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
			id.Bearer, id.ProfileID, id.EmbyToken = cred(id.Bearer), cred(id.ProfileID), cred(id.EmbyToken)
			id.Headers = expandMap(id.Headers, expand)
			id.Vars = expandMap(id.Vars, expand)
			r.identities = append(r.identities, &id)
		}
	}
	for _, p := range r.Plan.Paths {
		named := map[string]bool{}
		for _, name := range p.Identities {
			if r.identity(name) == nil {
				return fmt.Errorf("path %s: unknown identity %q", p.Name, name)
			}
			if named[name] {
				return fmt.Errorf("path %s: identity %q listed twice", p.Name, name)
			}
			named[name] = true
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

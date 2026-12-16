package apibench

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// request is a Step with its body loaded and ${ENV} references expanded.
type request struct {
	name    string
	phase   string
	surface string
	method  string
	url     string
	urlTmpl string // as written in the plan: what the report shows
	headers map[string]string
	body    *string
	capture []Capture
	expect  *Expect
}

// compile resolves a step for running. loadBody is false only for a path
// that is skipped before it runs, whose body file need not exist.
func (r *Runner) compile(s Step, phase, defaultSurface string, loadBody bool) (*request, error) {
	expand := func(v string) string { return expandEnv(v, r.keep) }
	q := &request{
		name:    s.Name,
		phase:   phase,
		surface: s.Surface,
		method:  s.Method,
		url:     expand(s.URL),
		urlTmpl: s.URL,
		headers: expandMap(s.Headers, expand),
		capture: s.Capture,
		expect:  s.Expect,
	}
	if q.surface == "" {
		q.surface = defaultSurface
	}
	if !loadBody {
		return q, nil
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
	// setupDone counts the setup steps that succeeded, so teardown still
	// closes what the earlier steps opened when a later one fails.
	setupDone int
}

// pathRun is one path's compiled requests, workers, and samples.
type pathRun struct {
	path        *Path
	main        *request
	setup       []*request
	teardown    []*request
	each        *request
	after       *request
	afterNeeds  []string // main-request captures after_each references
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
	if run.after != nil {
		if agg.Allocations != nil {
			agg.Allocations.IncludesAfterEach = true
		}
		if agg.Queries != nil {
			agg.Queries.IncludesAfterEach = true
		}
	}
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
	// A Jellyfin path with no Jellyfin base URL is skipped whole, before any
	// of its requests run, so none of its body files are read.
	load := p.Surface != SurfaceJellycompat || r.Plan.JellycompatBaseURL != ""
	if run.main, err = r.compile(mainStep, PhaseMeasure, p.Surface, load); err != nil {
		return nil, err
	}
	run.main.name = p.Name
	if run.setup, err = r.compileAll(p.Setup, PhaseSetup, p.Surface, load); err != nil {
		return nil, err
	}
	if run.teardown, err = r.compileAll(p.Teardown, PhaseTeardown, p.Surface, load); err != nil {
		return nil, err
	}
	if p.TeardownEach != nil {
		if run.each, err = r.compile(p.TeardownEach.Step, PhaseTeardown, p.Surface, load); err != nil {
			return nil, err
		}
	}
	if p.AfterEach != nil {
		if run.after, err = r.compile(*p.AfterEach, PhaseAfter, p.Surface, load); err != nil {
			return nil, err
		}
		// The main request's own captures after_each uses: it runs only
		// after a response that took a value for each of them.
		for _, c := range run.main.capture {
			if !c.Append && run.after.references(c.Name) {
				run.afterNeeds = append(run.afterNeeds, c.Name)
			}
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

// afterApplies reports whether after_each follows sample s: an ok main
// request that took a value for every capture after_each uses.
func (run *pathRun) afterApplies(s sample) bool {
	if run.after == nil || !s.ok {
		return false
	}
	for _, name := range run.afterNeeds {
		if slices.Contains(s.missed, name) {
			return false
		}
	}
	return true
}

func (r *Runner) compileAll(steps []Step, phase, surface string, loadBody bool) ([]*request, error) {
	out := make([]*request, 0, len(steps))
	for _, s := range steps {
		q, err := r.compile(s, phase, surface, loadBody)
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
		if _, ok := w.identity.Vars[sessionIDVar]; ok {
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
			w.setupDone++
		}
		actx, stop := teardownContext(ctx)
		defer stop()
		for i := 0; i < run.warmup && ctx.Err() == nil; i++ {
			s := r.exec(ctx, w, run.main, nil)
			if s.err != nil && !s.unsent && ctx.Err() == nil {
				w.setupErr = fmt.Errorf("warm-up %s %s: %s", run.main.method, run.main.url, s.reason())
				return
			}
			if run.afterApplies(s) {
				if as := r.exec(actx, w, run.after, nil); !as.ok {
					w.setupErr = fmt.Errorf("warm-up after_each %s %s: %s", run.after.method, run.after.url, as.reason())
					return
				}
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
	// after_each cleans up what a request just opened, so like teardown it
	// outlives an interruption by teardownGrace.
	actx, stop := teardownContext(ctx)
	defer stop()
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
			if run.afterApplies(s) {
				as := r.exec(actx, w, run.after, nil)
				run.record(r, run.after, as)
				if !as.ok {
					return // its cleanup failed: don't open another one on top
				}
			}
		}
	})
}

// tearDown runs teardown_each over every worker's captured list, then the
// teardown steps of every worker whose setup got at least one step in (a
// worker with no setup counts). Once ctx is canceled it allows
// teardownGrace more.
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
		// Nothing to close only when the first setup step itself failed; a
		// failed warm-up stop still leaves a session for teardown.
		if w.setupErr != nil && w.setupDone == 0 && len(run.setup) > 0 {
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

package apibench

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"sync"
	"time"
)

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
	base := PathResult{Name: set.q.name, Phase: set.q.phase, Surface: set.q.surface, Method: set.q.method, URL: set.q.urlTmpl}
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

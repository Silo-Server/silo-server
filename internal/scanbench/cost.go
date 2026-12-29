package scanbench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
)

// PassCost is what one pass used, for everything it started. All counts cover
// the time until Silo was quiet again, not only until the scan returned.
type PassCost struct {
	SettleMS      float64 `json:"settle_ms"` // from the scan's return until the last query
	GoCPUMS       float64 `json:"go_cpu_ms"`
	ProbeCPUMS    float64 `json:"subprocess_cpu_ms"`
	PluginCPUMS   float64 `json:"plugin_cpu_ms"`
	PostgresCPUMS float64 `json:"postgres_cpu_ms,omitempty"`
	// PostgresPeakBytes is the most memory PostgreSQL's processes held at once:
	// their own, and what they share counted once.
	PostgresPeakBytes int64 `json:"postgres_peak_bytes,omitempty"`
	StartRSSBytes     int64 `json:"start_rss_bytes,omitempty"`
	PeakRSSBytes      int64 `json:"peak_rss_bytes,omitempty"` // with a second server, the larger of both
	WALBytes          int64 `json:"wal_bytes"`
	Commits           int64 `json:"commits"`
	RowsRead          int64 `json:"rows_read"`
	Buffers           int64 `json:"buffers"`
	// StatementPages is Buffers without autovacuum, checkpoints and the harness:
	// only what Silo's statements read. Zero without pg_stat_statements.
	StatementPages int64 `json:"statement_pages,omitempty"`
	// StatementMS is how long the server worked on all of Silo's statements, or
	// waited for a lock or the disk. ServerQueries can leave out the smallest.
	StatementMS     float64          `json:"statement_ms,omitempty"`
	StatementPlanMS float64          `json:"statement_plan_ms,omitempty"` // planning them, see ServerQuery.PlanMS
	BatchMS         float64          `json:"batch_ms"`
	PluginRPCs      map[string]int64 `json:"plugin_rpcs,omitempty"`
	Upstream        map[string]int64 `json:"upstream_requests,omitempty"`
	Storage         map[string]int64 `json:"storage,omitempty"`
	Pool            *PoolCost        `json:"pool,omitempty"`
	LockWaitMS      float64          `json:"lock_wait_ms,omitempty"` // sessions that waited for a lock, added up; only with a second server
	Deadlocks       int64            `json:"deadlocks,omitempty"`
	SecondMatched   int              `json:"second_matched,omitempty"` // files the second server's match task handled
	LoadBefore      float64          `json:"load_before,omitempty"`
	LoadAfter       float64          `json:"load_after,omitempty"`
	ServerQueries   []ServerQuery    `json:"server_queries,omitempty"`
}

// UpstreamTotal is how many requests the plugins sent to their services.
func (c *PassCost) UpstreamTotal() int64 { return sumCounts(c.Upstream) }

func sumCounts(counts map[string]int64) (total int64) {
	for _, n := range counts {
		total += n
	}
	return total
}

// ServerQuery is one statement as pg_stat_statements timed it.
type ServerQuery struct {
	SQL     string  `json:"sql"`
	Calls   int64   `json:"calls"`
	TotalMS float64 `json:"total_ms"`
	Rows    int64   `json:"rows"`
	Buffers int64   `json:"buffers"`
	WAL     int64   `json:"wal_bytes"`
	// These two stay 0 unless the server runs with pg_stat_statements.track_planning.
	Plans   int64   `json:"plans,omitempty"`
	PlanMS  float64 `json:"plan_ms,omitempty"`
	Workers int64   `json:"parallel_workers,omitempty"`
}

func cpuMS(who int) float64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(who, &ru); err != nil {
		return 0
	}
	return float64(ru.Utime.Nano()+ru.Stime.Nano()) / 1e6
}

// procStatus reads a value of this process, such as its memory in bytes.
func procStatus(key string) int64 { return procBytes("/proc/self/status", key) }

// unwritten is how many bytes the whole machine still has to write to disks.
func unwritten() int64 { return procBytes("/proc/meminfo", "Dirty") }

// procBytes reads a kB value from a file in /proc, or 0 where there is none.
func procBytes(path, key string) int64 {
	data, err := os.ReadFile(path) //nolint:gosec // One of two fixed paths.
	if err != nil {
		return 0
	}
	for line := range strings.Lines(string(data)) {
		if value, ok := strings.CutPrefix(line, key+":"); ok {
			if fields := strings.Fields(value); len(fields) > 0 {
				kb, _ := strconv.ParseInt(fields[0], 10, 64)
				return kb * 1024
			}
		}
	}
	return 0
}

func loadAverage() float64 {
	data, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return 0
	}
	one, _, _ := strings.Cut(string(data), " ")
	load, _ := strconv.ParseFloat(one, 64)
	return load
}

// machineCores counts the machine's cores, also those a pinned process may not use.
func machineCores() int {
	data, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return runtime.NumCPU()
	}
	return max(runtime.NumCPU(), bytes.Count(data, []byte("\nprocessor\t"))+1)
}

// cgroupCPUMS reads the cpu.stat file of the control group PostgreSQL runs in.
func cgroupCPUMS(path string) (float64, error) {
	if path == "" {
		return 0, nil
	}
	data, err := os.ReadFile(path) //nolint:gosec // Path given by the operator.
	if err != nil {
		return 0, err
	}
	for line := range strings.Lines(string(data)) {
		if value, ok := strings.CutPrefix(line, "usage_usec "); ok {
			us, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			return us / 1000, err
		}
	}
	return 0, fmt.Errorf("%s has no usage_usec", path)
}

// cgroupMemory adds up the memory of the control group whose cpu.stat file path
// names, without the files the kernel caches for it. It returns 0 where the
// group's memory isn't counted.
func cgroupMemory(path string) int64 {
	data, err := os.ReadFile(filepath.Join(filepath.Dir(path), "memory.stat"))
	if err != nil {
		return 0
	}
	var held int64
	for line := range strings.Lines(string(data)) {
		name, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		if name == "anon" || name == "shmem" {
			n, _ := strconv.ParseInt(value, 10, 64)
			held += n
		}
	}
	return held
}

// storageSettle lets the program behind -storage-counters write a line that
// includes everything done so far. storage.bt writes one every 100 ms.
const storageSettle = 250 * time.Millisecond

// storageCounters returns the last complete line of path: a JSON object of
// counters that only grow.
func storageCounters(path string) (map[string]int64, error) {
	if path == "" {
		return nil, nil
	}
	time.Sleep(storageSettle)
	f, err := os.Open(path) //nolint:gosec // Path given by the operator.
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() == 0 {
		return nil, fmt.Errorf("%s holds no counters: its writer never wrote any", path)
	}
	tail := make([]byte, min(info.Size(), 8192))
	if _, err := f.ReadAt(tail, info.Size()-int64(len(tail))); err != nil {
		return nil, err
	}
	if age := time.Since(info.ModTime()); age > 5*time.Second {
		return nil, fmt.Errorf("%s was last written %s ago: its writer has stopped", path, age.Round(time.Second))
	}
	counts, err := parseCounters(string(tail))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return counts, nil
}

// parseCounters returns the newest totals in the last part of a counter file:
// JSON objects, or a line per counter as storage.bt prints them.
func parseCounters(tail string) (map[string]int64, error) {
	complete := strings.LastIndexByte(tail, '\n')
	lines := strings.Split(tail[:max(complete, 0)], "\n")
	counts := make(map[string]int64)
	for i, line := range lines {
		if text, ok := strings.CutPrefix(line, "@"); ok {
			name, value, _ := strings.Cut(text, ": ")
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("counter line %q: %w", line, err)
			}
			counts[name] = n
		} else if strings.HasPrefix(line, "{") && i == len(lines)-1 {
			if err := json.Unmarshal([]byte(line), &counts); err != nil {
				return nil, fmt.Errorf("counter line %q: %w", line, err)
			}
		}
	}
	if len(counts) == 0 {
		return nil, errors.New("no counters yet")
	}
	return counts, nil
}

func minusCounts(after, before map[string]int64) map[string]int64 {
	if after == nil {
		return nil
	}
	out := make(map[string]int64, len(after))
	for name, n := range after {
		out[name] = n - before[name]
	}
	return out
}

// processCounters reads what Silo's own metrics count for the whole process:
// FFprobe runs and calls to plugins, but for those of the harness.
func (b *bench) processCounters() (probes int64, rpcs map[string]int64, err error) {
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		return 0, nil, fmt.Errorf("read process metrics: %w", err)
	}
	rpcs = make(map[string]int64)
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			labels := make(map[string]string)
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			switch {
			case family.GetName() == "silo_subprocess_exits_total" && labels["workload"] == "probe":
				probes += int64(metric.GetCounter().GetValue())
			case family.GetName() == "silo_dependency_operations_total" && labels["dependency"] == "plugin":
				if call, ok := strings.CutPrefix(labels["operation"], "MetadataProvider."); ok {
					rpcs[call] += int64(metric.GetCounter().GetValue())
				}
			}
		}
	}
	rpcs["Search"] -= b.plugins.asked.Load()
	return probes, rpcs, nil
}

type databaseSample struct {
	tables  map[string]TupleDelta
	lsn     string
	commits int64
	rows    int64
	buffers int64
	locked  int64 // deadlocks
}

// flushStatistics makes every idle session publish its counters, which
// PostgreSQL otherwise holds back for up to ten seconds.
func flushStatistics(ctx context.Context, pool *pgxpool.Pool) error {
	conns := pool.AcquireAllIdle(ctx)
	var errs []error
	for _, conn := range conns {
		// Exec through the raw connection keeps this out of the statement count.
		_, err := conn.Conn().PgConn().Exec(ctx, "SELECT pg_stat_force_next_flush()").ReadAll()
		errs = append(errs, err)
		conn.Release()
	}
	return errors.Join(errs...)
}

func sampleDatabase(ctx context.Context, conn *pgx.Conn) (databaseSample, error) {
	var s databaseSample
	var err error
	if s.tables, err = sampleTableTuples(ctx, conn); err != nil {
		return s, err
	}
	err = conn.QueryRow(ctx, `SELECT xact_commit, tup_returned, blks_hit + blks_read, deadlocks, pg_current_wal_lsn()::text
		FROM pg_stat_database WHERE datname = current_database()`).Scan(&s.commits, &s.rows, &s.buffers, &s.locked, &s.lsn)
	return s, err
}

// ownStatement marks what the harness asks during a pass, which is no part of
// Silo's work. The pages of -browse can't be told from a scan's statements.
const ownStatement = "/* scanbench */"

func serverQueries(ctx context.Context, conn *pgx.Conn) ([]ServerQuery, error) {
	rows, err := conn.Query(ctx, `
		SELECT left(regexp_replace(query, '\s+', ' ', 'g'), 300), calls, total_exec_time, rows, shared_blks_hit + shared_blks_read, wal_bytes::bigint,
			plans, total_plan_time, parallel_workers_launched
		FROM pg_stat_statements
		WHERE dbid = (SELECT oid FROM pg_database WHERE datname = current_database())
			AND query !~ 'pg_stat_|pg_current_wal_lsn|^(CHECKPOINT|VACUUM)' AND query NOT LIKE '%`+ownStatement+`%'
		ORDER BY total_exec_time + total_plan_time DESC`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[ServerQuery])
}

// serverCost is what one server's process used itself, its FFprobe runs and
// plugins included.
type serverCost struct {
	GoCPUMS    float64          `json:"go_cpu_ms"`
	ProbeCPUMS float64          `json:"subprocess_cpu_ms"`
	Mallocs    uint64           `json:"mallocs"`
	AllocBytes uint64           `json:"alloc_bytes"`
	HeapInuse  uint64           `json:"heap_inuse"`
	StartRSS   int64            `json:"start_rss_bytes"`
	PeakRSS    int64            `json:"peak_rss_bytes"`
	Probes     int64            `json:"probes"`
	RPCs       map[string]int64 `json:"rpcs"`
	Stub       stubStats        `json:"stub"`
	Statements map[string]int64 `json:"statements"` // by phase
	Queries    []QueryStat      `json:"queries"`
	BatchMS    float64          `json:"batch_ms"`
	Pool       *PoolCost        `json:"pool,omitempty"` // of the second server
}

type serverMeter struct {
	bench  *bench
	before serverCost
}

// startServerMeter comes last before a pass, because it starts the counters
// that measuring itself would add to.
func startServerMeter(ctx context.Context, b *bench) (*serverMeter, error) {
	m := &serverMeter{bench: b}
	var err error
	if m.before.Stub, err = b.plugins.stats(ctx); err != nil {
		return nil, err
	}
	if m.before.Probes, m.before.RPCs, err = b.processCounters(); err != nil {
		return nil, err
	}
	b.tracer.reset()
	debug.FreeOSMemory()
	_ = os.WriteFile("/proc/self/clear_refs", []byte("5"), 0) // Restarts the peak on Linux.
	m.before.StartRSS = procStatus("VmRSS")
	m.before.readProcess()
	return m, nil
}

func (c *serverCost) readProcess() {
	c.GoCPUMS, c.ProbeCPUMS = cpuMS(syscall.RUSAGE_SELF), cpuMS(syscall.RUSAGE_CHILDREN)
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	c.Mallocs, c.AllocBytes, c.HeapInuse = memory.Mallocs, memory.TotalAlloc, memory.HeapInuse
}

func (m *serverMeter) stop(ctx context.Context) (*serverCost, error) {
	c := &serverCost{StartRSS: m.before.StartRSS}
	c.readProcess()
	c.PeakRSS = procStatus("VmHWM")
	c.GoCPUMS, c.ProbeCPUMS = c.GoCPUMS-m.before.GoCPUMS, c.ProbeCPUMS-m.before.ProbeCPUMS
	c.Mallocs, c.AllocBytes = c.Mallocs-m.before.Mallocs, c.AllocBytes-m.before.AllocBytes
	m.bench.tracer.report(c)
	probes, rpcs, err := m.bench.processCounters()
	if err != nil {
		return nil, err
	}
	c.Probes, c.RPCs = probes-m.before.Probes, minusCounts(rpcs, m.before.RPCs)
	stub, err := m.bench.plugins.stats(ctx)
	c.Stub = stub.minus(m.before.Stub)
	return c, err
}

// add puts one server's own cost into a pass's result.
func (c *serverCost) add(res *PipelineScenarioResult, cost *PassCost, phasePrefix string) {
	cost.GoCPUMS += c.GoCPUMS
	cost.ProbeCPUMS += c.ProbeCPUMS
	cost.PluginCPUMS += c.Stub.CPUMS
	cost.StartRSSBytes = max(cost.StartRSSBytes, c.StartRSS)
	cost.PeakRSSBytes = max(cost.PeakRSSBytes, c.PeakRSS)
	res.GoMallocs += c.Mallocs
	res.GoAllocBytes += c.AllocBytes
	res.GoHeapInuseEndBytes = max(res.GoHeapInuseEndBytes, c.HeapInuse)
	res.Probes += c.Probes
	cost.PluginRPCs = plusCounts(cost.PluginRPCs, c.RPCs, "")
	cost.Upstream = plusCounts(cost.Upstream, c.Stub.Upstream, "")
	res.DBStatementsByPhase = plusCounts(res.DBStatementsByPhase, c.Statements, phasePrefix)
	res.DBStatementsTotal = sumCounts(res.DBStatementsByPhase)
	cost.BatchMS += c.BatchMS
	if c.Pool != nil && cost.Pool != nil {
		cost.Pool.add(c.Pool)
	}
}

func plusCounts(a, b map[string]int64, prefix string) map[string]int64 {
	if a == nil {
		a = make(map[string]int64, len(b))
	}
	for name, n := range b {
		a[prefix+name] += n
	}
	return a
}

// costMeter measures one pass from start to stop.
type costMeter struct {
	bench   *bench
	conn    *pgx.Conn // outside the pool and the tracer
	db      databaseSample
	storage map[string]int64
	pgMS    float64
	server  *serverMeter
	cost    PassCost
}

func startMeter(ctx context.Context, b *bench, conn *pgx.Conn) (*costMeter, error) {
	m := &costMeter{bench: b, conn: conn}
	// Start every pass with the same write-ahead log state. Lacking the right
	// to do so only makes WAL figures less steady.
	_, _ = conn.Exec(ctx, "CHECKPOINT")
	if b.statements {
		if _, err := conn.Exec(ctx, `SELECT pg_stat_statements_reset(0, (SELECT oid FROM pg_database WHERE datname = current_database()), 0)`); err != nil {
			return nil, err
		}
	}
	err := flushStatistics(ctx, b.pool)
	if err != nil {
		return nil, err
	}
	if b.second != nil {
		b.secondMatched = 0
		if _, err := b.second.ask(ctx, secondCommand{Do: secondStart}); err != nil {
			return nil, err
		}
	}
	if m.db, err = sampleDatabase(ctx, conn); err != nil {
		return nil, err
	}
	if m.storage, err = storageCounters(b.cfg.StorageCounters); err != nil {
		return nil, err
	}
	m.cost.LoadBefore = loadAverage()
	if m.server, err = startServerMeter(ctx, b); err != nil {
		return nil, err
	}
	m.pgMS, err = cgroupCPUMS(b.cfg.PostgresCPUStat)
	return m, err
}

func (m *costMeter) stop(ctx context.Context, res *PipelineScenarioResult) error {
	pgMS, err := cgroupCPUMS(m.bench.cfg.PostgresCPUStat)
	if err != nil {
		return err
	}
	c := &m.cost
	c.PostgresCPUMS = pgMS - m.pgMS
	c.LoadAfter = loadAverage()
	own, err := m.server.stop(ctx)
	if err != nil {
		return err
	}
	own.add(res, c, "")
	queries := own.Queries
	if m.bench.second != nil {
		answer, err := m.bench.second.ask(ctx, secondCommand{Do: secondStop})
		if err != nil {
			return err
		}
		answer.Cost.add(res, c, "second server's ")
		queries = append(queries, answer.Cost.Queries...)
		c.SecondMatched, m.bench.secondWarnings = m.bench.secondMatched, answer.Warnings
	}
	res.setQueries(queries)

	storage, err := storageCounters(m.bench.cfg.StorageCounters)
	if err != nil {
		return err
	}
	c.Storage = minusCounts(storage, m.storage)
	if c.Storage != nil && res.Probes > 0 && c.Storage["opens"] == 0 {
		return fmt.Errorf("%s counted no opened file although FFprobe ran %d times: the program that writes it missed this run",
			m.bench.cfg.StorageCounters, res.Probes)
	}

	if err := flushStatistics(ctx, m.bench.pool); err != nil {
		return err
	}
	after, err := sampleDatabase(ctx, m.conn)
	if err != nil {
		return err
	}
	c.Commits, c.RowsRead, c.Buffers = after.commits-m.db.commits, after.rows-m.db.rows, after.buffers-m.db.buffers
	c.Deadlocks = after.locked - m.db.locked
	if err := m.conn.QueryRow(ctx, `SELECT pg_wal_lsn_diff($1::pg_lsn, $2::pg_lsn)::bigint`, after.lsn, m.db.lsn).Scan(&c.WALBytes); err != nil {
		return err
	}
	res.DBTableWrites = make(map[string]TupleDelta)
	for table, now := range after.tables {
		before := m.db.tables[table]
		delta := TupleDelta{Ins: now.Ins - before.Ins, Upd: now.Upd - before.Upd, Del: now.Del - before.Del}
		if delta.Total() > 0 {
			res.DBTableWrites[table] = delta
			res.DBTuplesWritten += delta.Total()
		}
	}
	if m.bench.statements {
		if c.ServerQueries, err = serverQueries(ctx, m.conn); err != nil {
			return err
		}
		const keep = 200
		for _, q := range c.ServerQueries {
			c.StatementPages += q.Buffers
			c.StatementMS += q.TotalMS
			c.StatementPlanMS += q.PlanMS
		}
		c.ServerQueries = c.ServerQueries[:min(keep, len(c.ServerQueries))]
	}
	res.Cost = c
	return nil
}

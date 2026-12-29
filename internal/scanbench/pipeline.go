package scanbench

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime/pprof"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/libraryingest"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// The passes a pipeline run can measure, in the order it runs them.
const (
	passFirst     = "first"      // the first scan of an empty library
	passNoop      = "noop"       // the first full scan after that one, or after an update, with nothing changed
	passNoopAgain = "noop_again" // the ones that follow, which can skip what that one settled
	passSubtree   = "subtree"    // one unchanged title folder
	passUpgrade   = "upgrade"    // one title folder whose file a better one has replaced
	passNewFile   = "new_file"   // one new movie, or one new episode of a known show
	passNewSeason = "new_season" // the next season of a known show
)

// PipelinePasses lists them in that order.
var PipelinePasses = []string{passFirst, passNoop, passNoopAgain, passSubtree, passUpgrade, passNewFile, passNewSeason}

// Workload is a library size with how often each pass repeats. Short passes
// repeat because a single one is too short to time.
type Workload struct {
	Library  LibraryConfig
	Profiles int            // viewers with a watch history
	Plays    int            // their plays of titles outside the generated libraries
	Repeat   map[string]int // operations per pass, 1 when absent
}

// Workloads are the named sizes of scanbench pipeline -workload.
var Workloads = map[string]Workload{
	"tiny": {Library: LibraryConfig{Movies: 60, Episodes: 120, Seed: 1, LargeTails: true}, Profiles: 3, Plays: 200,
		Repeat: map[string]int{passSubtree: 2, passUpgrade: 2, passNewFile: 2, passNewSeason: 1}},
	"small": {Library: LibraryConfig{Movies: 500, Episodes: 500, Seed: 1, LargeTails: true}, Profiles: 5, Plays: 5_000,
		Repeat: map[string]int{passNoopAgain: 4, passSubtree: 10, passUpgrade: 5, passNewFile: 5, passNewSeason: 4}},
	"medium": {Library: LibraryConfig{Movies: 24_000, Episodes: 100_000, Seed: 1}, Profiles: 30, Plays: 200_000,
		Repeat: map[string]int{passSubtree: 10, passUpgrade: 10, passNewFile: 10, passNewSeason: 5}},
	// Local artwork is most of a first scan's work on disk, so few titles of
	// the largest library have any.
	"full": {Library: LibraryConfig{Movies: 200_000, Episodes: 1_000_000, Seed: 1, LocalPercent: 1}, Profiles: 60, Plays: 1_000_000,
		Repeat: map[string]int{passSubtree: 10, passUpgrade: 10, passNewFile: 10, passNewSeason: 5}},
}

// PipelineConfig controls the in-process PostgreSQL scan+match benchmark.
type PipelineConfig struct {
	DatabaseURL string
	Workload
	Seed         uint64 // provider waits and replies
	Workers      int
	MatchWorkers int
	FFmpegPath   string
	FFprobePath  string
	Provider     ProviderTiming
	Kinds        []string // subset of movies, series (empty = both)
	Passes       []string // subset of PipelinePasses (empty = all)
	LibraryDir   string   // keeps the generated files for the next run (empty = temporary)
	// LibraryView is where Silo finds LibraryDir: a network mount of it. Empty
	// scans LibraryDir itself.
	LibraryView string
	// Idle is how long to wait before every scan. A client keeps attributes for
	// up to a minute, so a mount somebody just read answers from memory.
	Idle time.Duration
	// TurnFile asks another program for the machine before each scan. See
	// turnFile.
	TurnFile     string
	FromDatabase string // a prepared catalog to copy instead of scanning first
	KeepDB       bool
	// SecondServer is what another server on the same database does during
	// every scan: SecondMatches, SecondScans, or empty for no such server.
	SecondServer string
	// MatchTaskEvery is how long that server's match task pauses, a second when
	// it is zero.
	MatchTaskEvery time.Duration
	JoinDatabase   string // set for the second server: the database of the first
	PassProfiles   string // a folder for one CPU profile of each pass
	// Browse reads library pages during every pass, as a viewer would. They add
	// to PostgreSQL's own counters, not to Silo's statements.
	Browse bool
	// SharedMigrations is a file naming the migrations this build shares with
	// the one it is compared with. Empty for a run of its own.
	SharedMigrations string
	Settled          bool // VACUUM ANALYZE between passes
	// PostgresCPUStat is the cpu.stat file of PostgreSQL's control group.
	PostgresCPUStat string
	// StorageCounters is a file whose last line holds storage call counts as
	// JSON, kept current by storage.bt or a counting file system.
	StorageCounters string
	// DumpDir receives the catalog after each pass, for the parity check.
	DumpDir string
}

// DefaultPipelineConfig returns a fast, realistic baseline configuration.
func DefaultPipelineConfig() PipelineConfig {
	return PipelineConfig{
		Workload:     Workloads["tiny"],
		Seed:         1,
		Workers:      8,
		MatchWorkers: 8,
		FFmpegPath:   defaultFFmpeg,
		FFprobePath:  defaultFFprobe,
	}
}

// TupleDelta holds PostgreSQL tuple write counts from pg_stat_user_tables.
type TupleDelta struct {
	Ins int64 `json:"ins"`
	Upd int64 `json:"upd"`
	Del int64 `json:"del"`
}

// Total returns ins + upd + del.
func (d TupleDelta) Total() int64 { return d.Ins + d.Upd + d.Del }

// QueryStat aggregates calls and total duration for one normalized SQL pattern.
type QueryStat struct {
	SQL     string  `json:"sql"`
	Calls   int64   `json:"calls"`
	TotalMS float64 `json:"total_ms"`
}

// PipelineAccuracy records catalog match and episode link counts after a pass.
type PipelineAccuracy struct {
	ExpectedItems     int     `json:"expected_items"`
	MatchedItems      int     `json:"matched_items"`
	WrongItems        int     `json:"wrong_items,omitempty"`
	UnmatchedItems    int     `json:"unmatched_items"`
	MatchPct          float64 `json:"match_pct"`
	ExpectedEpFiles   int     `json:"expected_episode_files,omitempty"`
	LinkedEpFiles     int     `json:"linked_episode_files,omitempty"`
	WrongEpFiles      int     `json:"wrong_episode_files,omitempty"`
	UnexpectedMatches int     `json:"unexpected_matches,omitempty"` // files or titles that should not have matched
	MissingFiles      int     `json:"missing_files,omitempty"`      // files on disk the catalog lacks
	// Problems names some of the files behind the counts above.
	Problems string `json:"problems,omitempty"`
}

// PipelineScenarioResult holds full timing, DB, probe, allocation, and accuracy
// metrics for one pass. Counts cover all of the pass's operations.
type PipelineScenarioResult struct {
	Name                string                `json:"name"`
	Kind                string                `json:"kind"` // movies, series
	Mode                string                `json:"mode"` // see PipelinePasses
	Operations          int                   `json:"operations"`
	FilesTotal          int                   `json:"files_total"`
	FilesNew            int                   `json:"files_new"`
	FilesUpdated        int                   `json:"files_updated"`
	FilesUnchanged      int                   `json:"files_unchanged"`
	FilesMissing        int                   `json:"files_missing"`
	ScanErrors          int                   `json:"scan_errors"`
	WallMS              float64               `json:"wall_ms"`                  // all operations together
	OperationMS         []float64             `json:"operation_ms"`             // each operation's scan
	FirstMatchMS        float64               `json:"first_match_ms,omitempty"` // until the first title was matched
	ScanPhaseMS         float64               `json:"scan_phase_ms"`
	MatchPhaseMS        float64               `json:"match_phase_ms"`
	RetryPhaseMS        float64               `json:"retry_phase_ms"`
	FilesPerSec         float64               `json:"files_per_sec"`
	MSPerFile           float64               `json:"ms_per_file"`
	Probes              int64                 `json:"probes"`
	DBStatementsTotal   int64                 `json:"db_statements_total"`
	DBStatementsByPhase map[string]int64      `json:"db_statements_by_phase"`
	DBTopQueries        []QueryStat           `json:"db_top_queries,omitempty"` // by time
	DBMostCalled        []QueryStat           `json:"db_most_called,omitempty"`
	DBTuplesWritten     int64                 `json:"db_tuples_written"`
	DBTableWrites       map[string]TupleDelta `json:"db_table_writes,omitempty"`
	GoMallocs           uint64                `json:"go_mallocs"`
	GoAllocBytes        uint64                `json:"go_alloc_bytes"`
	GoHeapInuseEndBytes uint64                `json:"go_heap_inuse_end_bytes"`
	Cost                *PassCost             `json:"cost"`
	Accuracy            *PipelineAccuracy     `json:"accuracy,omitempty"`
}

// PipelineReport summarizes an in-process Postgres pipeline benchmark run.
type PipelineReport struct {
	Config    PipelineConfigSummary    `json:"config"`
	Scenarios []PipelineScenarioResult `json:"scenarios"`
	// Warnings counts what Silo logged as a warning or an error. A part of the
	// harness that isn't wired as on a server shows up here.
	Warnings map[string]int64 `json:"warnings,omitempty"`
}

// PipelineConfigSummary records non-secret config parameters in the report.
// Two reports can only be compared when everything but the workers agrees.
type PipelineConfigSummary struct {
	Library      LibraryConfig  `json:"library"`
	Profiles     int            `json:"profiles"`
	Plays        int            `json:"plays"`
	Seed         uint64         `json:"seed"`
	Provider     ProviderTiming `json:"provider"`
	Settled      bool           `json:"settled"`
	Prepared     bool           `json:"prepared_catalog,omitempty"`
	SecondServer string         `json:"second_server,omitempty"`
	Share        bool           `json:"share,omitempty"` // scanned through a mount
	IdleSeconds  float64        `json:"idle_seconds,omitempty"`
	Browse       bool           `json:"browse,omitempty"`
	Workers      int            `json:"workers"`
	MatchWorkers int            `json:"match_workers"`
	FFprobe      string         `json:"ffprobe"`
	Postgres     string         `json:"postgres"`
	Collation    string         `json:"collation"`
}

func (c *PipelineConfigSummary) shareNote() string {
	if !c.Share {
		return ""
	}
	return fmt.Sprintf(" Scanned through a network mount, idle %.0f s before each scan.", c.IdleSeconds)
}

func (c *PipelineConfigSummary) secondNote() string {
	switch c.SecondServer {
	case SecondMatches:
		return " A second server ran the match task during every scan."
	case SecondScans:
		return " A second server scanned the TV library while the first scanned the movies."
	default:
		return ""
	}
}

// --- Phase-aware pgx query tracer ---

type phaseKey struct{}
type queryStartKey struct{}

type queryStartInfo struct {
	sql   string
	start time.Time
}

type sqlAgg struct {
	calls   int64
	totalNS int64
}

// batchClock times the statements of one batch. PostgreSQL answers them in
// order, so the wait for each answer is that statement's share.
type batchClock struct{ last time.Time }

type benchTracer struct {
	mu         sync.Mutex
	statements map[string]int64
	bySQL      map[string]*sqlAgg // by the statement as sent; shortened in the report
	batchNS    int64
	last       time.Time
}

func newBenchTracer() *benchTracer {
	t := new(benchTracer)
	t.reset()
	return t
}

func (t *benchTracer) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.statements, t.bySQL, t.batchNS = make(map[string]int64), make(map[string]*sqlAgg), 0
}

func (t *benchTracer) lastActivity() time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.last
}

func phaseOf(ctx context.Context) string {
	if p, ok := ctx.Value(phaseKey{}).(string); ok && p != "" {
		return p
	}
	return "other"
}

func (t *benchTracer) record(ctx context.Context, sql string, dur time.Duration, batched bool) {
	phase := phaseOf(ctx)
	if phase == phaseBrowse {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.last = time.Now()
	t.statements[phase]++
	agg, ok := t.bySQL[sql]
	if !ok {
		agg = &sqlAgg{}
		t.bySQL[sql] = agg
	}
	agg.calls++
	agg.totalNS += dur.Nanoseconds()
	if batched {
		t.batchNS += dur.Nanoseconds()
	}
}

func (t *benchTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, queryStartKey{}, queryStartInfo{sql: data.SQL, start: time.Now()})
}

func (t *benchTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	info, _ := ctx.Value(queryStartKey{}).(queryStartInfo)
	t.record(ctx, info.sql, time.Since(info.start), false)
}

func (t *benchTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return context.WithValue(ctx, queryStartKey{}, &batchClock{last: time.Now()})
}

func (t *benchTracer) TraceBatchQuery(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	var took time.Duration
	if clock, ok := ctx.Value(queryStartKey{}).(*batchClock); ok {
		now := time.Now()
		took, clock.last = now.Sub(clock.last), now
	}
	t.record(ctx, data.SQL, took, true)
}

func (t *benchTracer) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

// report adds the statements by phase and by text, and the time of batches.
func (t *benchTracer) report(c *serverCost) {
	t.mu.Lock()
	defer t.mu.Unlock()
	c.Statements, c.BatchMS = maps.Clone(t.statements), float64(t.batchNS)/1e6
	for sql, agg := range t.bySQL {
		preview := strings.Join(strings.Fields(sql), " ")
		c.Queries = append(c.Queries, QueryStat{SQL: preview[:min(len(preview), 300)], Calls: agg.calls, TotalMS: float64(agg.totalNS) / 1e6})
	}
}

// setQueries lists the statements that took the most time and those called
// most. queries can name one more than once.
func (res *PipelineScenarioResult) setQueries(queries []QueryStat) {
	merged := make(map[string]QueryStat, len(queries))
	for _, q := range queries {
		stat := merged[q.SQL]
		merged[q.SQL] = QueryStat{SQL: q.SQL, Calls: stat.Calls + q.Calls, TotalMS: stat.TotalMS + q.TotalMS}
	}
	all := slices.Collect(maps.Values(merged))
	const keep = 15
	slices.SortFunc(all, func(a, b QueryStat) int { return cmp.Or(cmp.Compare(b.TotalMS, a.TotalMS), cmp.Compare(a.SQL, b.SQL)) })
	res.DBTopQueries = slices.Clone(all[:min(keep, len(all))])
	slices.SortFunc(all, func(a, b QueryStat) int { return cmp.Or(cmp.Compare(b.Calls, a.Calls), cmp.Compare(a.SQL, b.SQL)) })
	res.DBMostCalled = slices.Clone(all[:min(keep, len(all))])
}

// --- Phase-tagging wrappers for Scanner & Matcher ---

type phaseMatcher struct {
	*metadata.MatchWorker
}

func (m *phaseMatcher) ProcessBatchByFolderAndPathPrefix(ctx context.Context, folderID int, prefix string, before time.Time) (int, error) {
	return m.MatchWorker.ProcessBatchByFolderAndPathPrefix(context.WithValue(ctx, phaseKey{}, "drain"), folderID, prefix, before)
}

func (m *phaseMatcher) ProcessAllByFolderAndPathPrefix(ctx context.Context, folderID int, prefix string, before time.Time) (int, error) {
	return m.MatchWorker.ProcessAllByFolderAndPathPrefix(context.WithValue(ctx, phaseKey{}, "match"), folderID, prefix, before)
}

func (m *phaseMatcher) RetryUnmatchedItemsByFolderAndPathPrefix(ctx context.Context, folderID int, prefix string) (int, int, error) {
	return m.MatchWorker.RetryUnmatchedItemsByFolderAndPathPrefix(context.WithValue(ctx, phaseKey{}, "match"), folderID, prefix)
}

type phaseScanner struct {
	*scanner.Scanner
}

func (s *phaseScanner) ScanFolder(ctx context.Context, folder *models.MediaFolder) (*scanner.ScanResult, error) {
	return s.Scanner.ScanFolder(context.WithValue(ctx, phaseKey{}, "scan"), folder)
}

func (s *phaseScanner) ScanSubtree(ctx context.Context, folder *models.MediaFolder, subtreePath string) (*scanner.ScanResult, error) {
	return s.Scanner.ScanSubtree(context.WithValue(ctx, phaseKey{}, "scan"), folder, subtreePath)
}

func (s *phaseScanner) FinalizeVariantsByPathPrefix(ctx context.Context, folder *models.MediaFolder, prefix string) error {
	return s.Scanner.FinalizeVariantsByPathPrefix(context.WithValue(ctx, phaseKey{}, "finalize"), folder, prefix)
}

func sampleTableTuples(ctx context.Context, conn *pgx.Conn) (map[string]TupleDelta, error) {
	rows, err := conn.Query(ctx, `SELECT relname, n_tup_ins, n_tup_upd, n_tup_del FROM pg_stat_user_tables`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]TupleDelta)
	for rows.Next() {
		var name string
		var td TupleDelta
		if err := rows.Scan(&name, &td.Ins, &td.Upd, &td.Del); err != nil {
			return nil, err
		}
		out[name] = td
	}
	return out, rows.Err()
}

// --- Running the passes ---

// PreparePipeline does everything a run needs that takes time and isn't
// measured: the generated files in cfg.LibraryDir and the migrated template.
func PreparePipeline(ctx context.Context, cfg PipelineConfig) error {
	if cfg.LibraryDir == "" {
		return errors.New("preparing needs a -library-dir to keep the files in")
	}
	clips, err := loadClips(ctx, cfg.FFmpegPath, filepath.Join(cfg.LibraryDir, "clips"))
	if err != nil {
		return err
	}
	for _, kind := range []string{kindMovies, kindSeries} {
		if err := prepareLibrary(cfg.LibraryDir, kind, cfg.Library, clips); err != nil {
			return fmt.Errorf("generate %s: %w", kind, err)
		}
	}
	return PrepareTemplate(ctx, cfg.DatabaseURL, cfg.SharedMigrations)
}

// RunPipelineBenchmark generates the libraries and measures each pass against
// one database that holds them all, as a server's does.
func RunPipelineBenchmark(ctx context.Context, cfg PipelineConfig) (_ *PipelineReport, err error) {
	warnings, restoreLog := countWarnings()
	defer restoreLog()
	if cfg.Workers <= 0 {
		cfg.Workers = 8
	}
	if cfg.MatchWorkers <= 0 {
		cfg.MatchWorkers = 8
	}
	kinds, err := subsetOf(cfg.Kinds, []string{kindMovies, kindSeries})
	if err != nil {
		return nil, err
	}
	passes, err := subsetOf(cfg.Passes, PipelinePasses)
	if err != nil {
		return nil, err
	}
	if cfg.FromDatabase != "" {
		passes = slices.DeleteFunc(passes, func(pass string) bool { return pass == passFirst })
	} else if !slices.Contains(passes, passFirst) {
		return nil, errors.New("only a run on a prepared catalog (-from-db) can leave out the first scan")
	}
	if err := checkSecondServer(cfg.SecondServer, kinds, passes); err != nil {
		return nil, err
	}
	ffprobe, err := ffprobeVersion(ctx, cfg.FFprobePath)
	if err != nil {
		return nil, err
	}
	workDir, err := os.MkdirTemp("", "silo-scanbench-*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	defer func() { err = errors.Join(err, os.RemoveAll(workDir)) }()
	libraryDir := cmp.Or(cfg.LibraryDir, filepath.Join(workDir, "library"))
	clips, err := loadClips(ctx, cfg.FFmpegPath, filepath.Join(libraryDir, "clips"))
	if err != nil {
		return nil, err
	}
	reads := !slices.ContainsFunc(passes, func(pass string) bool { return pass == passUpgrade || pass == passNewFile || pass == passNewSeason })
	lock, err := lockLibrary(ctx, libraryDir, reads)
	if err != nil {
		return nil, err
	}
	defer lock.release()
	libraries := make(map[string]*Library)
	roots := make(map[string][]string)
	for _, kind := range kinds {
		if libraries[kind], err = OpenLibrary(libraryDir, cfg.LibraryView, kind, cfg.Library, clips, lock.shared); err != nil {
			return nil, fmt.Errorf("generate %s: %w", kind, err)
		}
		roots[kind] = libraries[kind].Roots()
	}
	if reads {
		if err := lock.share(); err != nil {
			return nil, err
		}
	}
	for _, library := range libraries {
		if err := library.warmPageCache(cfg.FromDatabase == ""); err != nil {
			return nil, err
		}
	}
	catalogPath := filepath.Join(workDir, "providers.jsonl")
	if err := writeCatalogs(catalogPath, libraries); err != nil {
		return nil, err
	}
	b, err := newBench(ctx, cfg, workDir, catalogPath, roots)
	if err != nil {
		return nil, err
	}
	defer b.close()

	samplerCfg := b.dbCfg.ConnConfig.Copy()
	samplerCfg.Tracer = nil
	samplerCfg.RuntimeParams["stats_fetch_consistency"] = "none"
	sampler, err := pgx.ConnectConfig(ctx, samplerCfg)
	if err != nil {
		return nil, fmt.Errorf("connect stats sampler: %w", err)
	}
	defer func() { _ = sampler.Close(context.WithoutCancel(ctx)) }()

	report := &PipelineReport{Config: PipelineConfigSummary{
		Library: cfg.Library, Profiles: cfg.Profiles, Plays: cfg.Plays, Seed: cfg.Seed, Provider: cfg.Provider, Settled: cfg.Settled,
		Prepared: cfg.FromDatabase != "", SecondServer: cfg.SecondServer, Share: cfg.LibraryView != "", IdleSeconds: cfg.Idle.Seconds(), Browse: cfg.Browse,
		Workers: cfg.Workers, MatchWorkers: cfg.MatchWorkers, FFprobe: ffprobe,
	}}
	if err := sampler.QueryRow(ctx, `SELECT current_setting('server_version'), datcollate FROM pg_database WHERE datname = current_database()`).
		Scan(&report.Config.Postgres, &report.Config.Collation); err != nil {
		return nil, err
	}
	if cfg.FromDatabase == "" {
		if err := seedUsers(ctx, sampler, cfg.Profiles, cfg.Plays); err != nil {
			return nil, err
		}
	} else {
		for _, kind := range kinds {
			if err := libraries[kind].checkPrepared(ctx, sampler, b.folders[kind].ID); err != nil {
				return nil, fmt.Errorf("catalog %s: %w", cfg.FromDatabase, err)
			}
		}
	}
	for _, pass := range passes {
		for _, together := range passLibraries(cfg.SecondServer, kinds, pass) {
			var scanned []*Library
			for _, kind := range together {
				scanned = append(scanned, libraries[kind])
			}
			res, err := b.measurePass(ctx, sampler, scanned, pass)
			if err != nil {
				return nil, fmt.Errorf("%s %s: %w", strings.Join(together, " and "), pass, err)
			}
			report.Scenarios = append(report.Scenarios, res)
			if cfg.DumpDir != "" && cfg.FromDatabase == "" {
				if err := dumpCatalogFile(ctx, sampler, filepath.Join(cfg.DumpDir, res.Name+".dump"), 1); err != nil {
					return nil, err
				}
			}
			if cfg.Settled {
				if _, err := sampler.Exec(ctx, "VACUUM (ANALYZE)"); err != nil {
					return nil, err
				}
			}
		}
		if pass == passFirst {
			if err := seedLibraryHistory(ctx, sampler, cfg.Profiles, 5, 20); err != nil {
				return nil, err
			}
		}
	}
	if cfg.DumpDir != "" && cfg.FromDatabase != "" {
		// A prepared catalog is too large to write after every pass, and the end
		// shows what all of them did.
		if err := dumpCatalogFile(ctx, sampler, filepath.Join(cfg.DumpDir, "all_passes.dump"), 4); err != nil {
			return nil, err
		}
	}
	report.Warnings = plusCounts(warnings.snapshot(), b.secondWarnings, "second server: ")
	return report, nil
}

// ffprobeVersion names the FFprobe build, which decides how often a scan needs
// to start it.
func ffprobeVersion(ctx context.Context, path string) (string, error) {
	out, err := fspath.CommandContext(ctx, path, "-version").CombinedOutput()
	if err != nil {
		// Silo would only log that each file failed, and the scan would look fast.
		return "", fmt.Errorf("%s does not run: %w: %s", path, err, lastLines(out, 2))
	}
	fields := strings.Fields(string(out))
	if len(fields) < 3 {
		return "", fmt.Errorf("%s gave no version: %s", path, lastLines(out, 2))
	}
	return "ffprobe " + fields[2], nil
}

func subsetOf(chosen, all []string) ([]string, error) {
	if len(chosen) == 0 {
		return slices.Clone(all), nil
	}
	for _, name := range chosen {
		if !slices.Contains(all, name) {
			return nil, fmt.Errorf("unknown name %q, want one of %s", name, strings.Join(all, ", "))
		}
	}
	return slices.DeleteFunc(slices.Clone(all), func(name string) bool { return !slices.Contains(chosen, name) }), nil
}

func writeCatalogs(path string, libraries map[string]*Library) error {
	f, err := os.Create(path) //nolint:gosec // Path generated by the harness.
	if err != nil {
		return err
	}
	for _, library := range libraries {
		err = errors.Join(err, library.writeCatalog(f))
	}
	return errors.Join(err, f.Close())
}

// checkPrepared refuses a catalog that holds other videos than the library
// starts with. What later passes added is gone again, and would come back as
// files Silo already knows, also when it is only marked missing.
func (l *Library) checkPrepared(ctx context.Context, conn *pgx.Conn, folderID int) error {
	want, err := l.expected()
	if err != nil {
		return err
	}
	rows, err := conn.Query(ctx, `SELECT file_path, missing_since IS NOT NULL FROM media_files WHERE media_folder_id = $1 AND extra_id IS NULL`, folderID) //nolint:rowserrcheck // pgx.ForEachRow returns it.
	if err != nil {
		return err
	}
	const remedy = "make it with -passes first -keep-db"
	var path string
	var missing bool
	if _, err := pgx.ForEachRow(rows, []any{&path, &missing}, func() error {
		if _, ok := want[path]; !ok || missing {
			return fmt.Errorf("it knows %s, which the %s library doesn't start with: %s", path, l.Kind, remedy)
		}
		delete(want, path)
		return nil
	}); err != nil {
		return err
	}
	if len(want) > 0 {
		return fmt.Errorf("it lacks %d videos of the %s library: %s", len(want), l.Kind, remedy)
	}
	return nil
}

// passScopes changes the library for a pass and returns the folder each of its
// operations scans, empty for the whole library.
func (l *Library) passScopes(pass string, operations int) ([]string, error) {
	switch pass {
	case passUpgrade:
		return l.upgradeFiles(operations)
	case passNewFile:
		return l.addNewFiles(operations)
	case passNewSeason:
		return l.addNewSeasons(operations)
	case passSubtree:
		return l.unchangedScopes(operations), nil
	default:
		return make([]string, operations), nil
	}
}

// passLibraries groups the libraries a pass scans. Those in one group are
// scanned at the same time, the first by this server and the other by the
// second one.
func passLibraries(secondServer string, kinds []string, pass string) [][]string {
	if secondServer == SecondScans {
		return [][]string{kinds}
	}
	var groups [][]string
	for _, kind := range kinds {
		if pass != passNewSeason || kind == kindSeries {
			groups = append(groups, []string{kind})
		}
	}
	return groups
}

func checkSecondServer(does string, kinds, passes []string) error {
	switch does {
	case "", SecondMatches:
		return nil
	case SecondScans:
		if len(kinds) < 2 {
			return errors.New("a second server that scans needs both libraries")
		}
		if slices.Contains(passes, passNewSeason) {
			return fmt.Errorf("a second server that scans can't take part in %s, which only the TV library has: name the other passes with -passes", passNewSeason)
		}
		return nil
	default:
		return fmt.Errorf("a second server can %s or %s, not %q", SecondMatches, SecondScans, does)
	}
}

// measurePass measures one pass over a library, or over two that both servers
// scan at the same time.
func (b *bench) measurePass(ctx context.Context, sampler *pgx.Conn, libraries []*Library, pass string) (PipelineScenarioResult, error) {
	folder := b.folders[libraries[0].Kind]
	var kinds []string
	for _, library := range libraries {
		kinds = append(kinds, library.Kind)
	}
	kind := strings.Join(kinds, "_and_")
	res := PipelineScenarioResult{Name: kind + "_" + pass, Kind: kind, Mode: pass, Operations: max(b.cfg.Repeat[pass], 1)}
	scopes := make([][]string, res.Operations) // of each operation in each library
	for _, library := range libraries {
		own, err := library.passScopes(pass, res.Operations)
		if err != nil {
			return res, err
		}
		for i, scope := range own {
			scopes[i] = append(scopes[i], scope)
		}
	}
	if b.cfg.TurnFile != "" && res.Operations > 1 {
		return res, errors.New("-turn-file needs -repeat 1: between two scans of a pass others would use the machine")
	}
	turn := turnFile(b.cfg.TurnFile)
	defer turn.drop()
	// Neither the wait nor others' turns belong to the first scan's cost.
	prepare := func() error {
		if err := sleepContext(ctx, b.cfg.Idle); err != nil {
			return err
		}
		return turn.take(ctx)
	}
	if err := prepare(); err != nil {
		return res, err
	}
	meter, err := startMeter(ctx, b, sampler)
	if err != nil {
		return res, fmt.Errorf("start measuring: %w", err)
	}
	watch, err := b.watchPool(ctx, folder.ID)
	if err != nil {
		return res, err
	}
	defer watch.cancel()
	stopProfile, err := startProfile(b.cfg.PassProfiles, res.Name)
	if err != nil {
		return res, err
	}
	defer func() { _ = stopProfile() }()
	for i := range scopes {
		if i > 0 {
			if err := watch.between(prepare); err != nil {
				return res, err
			}
		}
		if err := b.forgetReplies(ctx); err != nil {
			return res, err
		}
		start := time.Now()
		ingested, returned, err := b.scanTogether(ctx, kinds, scopes[i])
		if err != nil {
			return res, err
		}
		quiet, err := b.waitAllQuiet(ctx)
		if err != nil {
			return res, err
		}
		res.addOperation(ingested, returned.Sub(start))
		meter.cost.SettleMS += max(0, quiet.Sub(returned).Seconds()*1000)
	}
	if err := stopProfile(); err != nil {
		return res, err
	}
	if meter.cost.Pool, err = watch.stop(); err != nil {
		return res, err
	}
	meter.cost.LockWaitMS = watch.lockWait.Seconds() * 1000
	meter.cost.PostgresPeakBytes = watch.postgresPeak
	if err := meter.stop(ctx, &res); err != nil {
		return res, fmt.Errorf("stop measuring: %w", err)
	}
	if err := turn.give(ctx); err != nil {
		return res, err
	}
	if res.FilesTotal > 0 && res.WallMS > 0 {
		res.FilesPerSec = float64(res.FilesTotal) / (res.WallMS / 1000)
		res.MSPerFile = res.WallMS / float64(res.FilesTotal)
	}
	if pass == passFirst && len(libraries) == 1 {
		if err := sampler.QueryRow(ctx, `SELECT COALESCE(extract(epoch FROM min(matched_at) - min(f.created_at)) * 1000, 0)
			FROM media_files f LEFT JOIN media_items i ON i.content_id = f.content_id AND i.status = 'matched'
			WHERE f.media_folder_id = $1`, folder.ID).Scan(&res.FirstMatchMS); err != nil {
			return res, err
		}
	}
	res.Accuracy = new(PipelineAccuracy)
	for _, library := range libraries {
		one, err := measurePipelineAccuracy(ctx, sampler, b.folders[library.Kind].ID, library)
		if err != nil {
			return res, err
		}
		res.Accuracy.add(one)
	}
	return res, nil
}

// forgetReplies empties the caches of both servers' plugins. The next scan of a
// real server comes hours later.
func (b *bench) forgetReplies(ctx context.Context) error {
	if b.second != nil {
		if _, err := b.second.ask(ctx, secondCommand{Do: secondForget}); err != nil {
			return err
		}
	}
	return b.plugins.forget(ctx)
}

// startProfile writes a CPU profile of one pass into dir. The returned function
// can be called again after it has stopped the profile.
func startProfile(dir, pass string) (stop func() error, err error) {
	if dir == "" {
		return func() error { return nil }, nil
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	f, err := os.Create(filepath.Join(dir, pass+".pprof")) //nolint:gosec // Directory chosen by the operator.
	if err != nil {
		return nil, err
	}
	if err := pprof.StartCPUProfile(f); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return sync.OnceValue(func() error {
		pprof.StopCPUProfile()
		return f.Close()
	}), nil
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (res *PipelineScenarioResult) addOperation(scans []*libraryingest.Result, wall time.Duration) {
	ms := func(d time.Duration) float64 { return float64(d.Nanoseconds()) / 1e6 }
	res.WallMS += ms(wall)
	res.OperationMS = append(res.OperationMS, ms(wall))
	for _, ingested := range scans {
		res.ScanPhaseMS += ms(ingested.ScanDuration)
		res.MatchPhaseMS += ms(ingested.MatchDuration)
		res.RetryPhaseMS += ms(ingested.RetryDuration)
		if sr := ingested.ScanResult; sr != nil {
			res.FilesNew += sr.New
			res.FilesUpdated += sr.Updated
			res.FilesUnchanged += sr.Unchanged
			res.FilesMissing += sr.Missing
			res.ScanErrors += sr.Errors
			res.FilesTotal += sr.New + sr.Updated + sr.Unchanged
		}
	}
}

// measurePipelineAccuracy checks every cataloged file against what the
// generator put on disk. An unknown title must stay unmatched.
func measurePipelineAccuracy(ctx context.Context, conn *pgx.Conn, folderID int, library *Library) (*PipelineAccuracy, error) {
	want, err := library.expected()
	if err != nil {
		return nil, err
	}
	rows, err := conn.Query(ctx, `
		SELECT f.file_path, COALESCE(mi.status, ''), COALESCE(p.provider_id, ''), COALESCE(e.season_number, 0), COALESCE(e.episode_number, 0), COALESCE(f.multi_episode_end, 0),
			e.content_id IS NOT NULL AND e.series_id IS DISTINCT FROM mi.content_id
		FROM media_files f
		LEFT JOIN episodes e ON e.content_id = f.episode_id
		LEFT JOIN media_items mi ON mi.content_id = COALESCE(f.content_id, e.series_id)
		LEFT JOIN media_item_provider_ids p ON p.content_id = mi.content_id AND p.provider = $2
		WHERE f.media_folder_id = $1 AND f.missing_since IS NULL AND f.extra_id IS NULL`,
		folderID, map[string]string{kindMovies: providerTMDB, kindSeries: providerTVDB}[library.Kind])
	if err != nil {
		return nil, err
	}
	var found []pipelineFileMatch
	var one pipelineFileMatch
	if _, err := pgx.ForEachRow(rows, []any{&one.path, &one.status, &one.provider, &one.season, &one.episode, &one.last, &one.wrongSeries}, func() error {
		found = append(found, one)
		return nil
	}); err != nil {
		return nil, err
	}
	return scorePipelineMatches(want, found), nil
}

type pipelineFileMatch struct {
	path        string
	status      string
	provider    string
	season      int
	episode     int
	last        int // the last episode in a file that holds several, else 0
	wrongSeries bool
}

func scorePipelineMatches(want map[string]expectedFile, found []pipelineFileMatch) *PipelineAccuracy {
	const (
		titleMatched = iota
		titleUnmatched
		titleWrong
	)
	acc := new(PipelineAccuracy)
	var problems []string
	problem := func(what, path string) {
		const keep = 5
		if len(problems) < keep {
			problems = append(problems, what+": "+filepath.Base(path))
		}
	}
	titles := make(map[string]int)
	missing := make(map[string]bool, len(want))
	for path, file := range want {
		missing[path] = true
		if file.provider != "" {
			titles[file.title] = titleMatched
			if file.episode > 0 {
				acc.ExpectedEpFiles++
			}
		}
	}
	for _, got := range found {
		file, ok := want[got.path]
		delete(missing, got.path)
		switch {
		case !ok, file.provider == "":
			if !ok || (got.status == statusMatched && !file.anyMatch) {
				acc.UnexpectedMatches++
				problem("unexpected", got.path)
			}
			continue
		case got.status != statusMatched || (file.episode > 0 && got.episode == 0):
			titles[file.title] = max(titles[file.title], titleUnmatched)
			problem("unmatched", got.path)
		case got.provider != file.provider || got.wrongSeries || got.season != file.season || got.episode != file.episode || got.last != file.last:
			titles[file.title] = titleWrong
			problem("wrong", got.path)
			if file.episode > 0 {
				acc.WrongEpFiles++
			}
		case file.episode > 0:
			acc.LinkedEpFiles++
		}
	}
	acc.MissingFiles = len(missing)
	for _, path := range slices.Sorted(maps.Keys(missing)) {
		problem("missing", path)
		if file := want[path]; file.provider != "" {
			titles[file.title] = max(titles[file.title], titleUnmatched)
		}
	}
	slices.Sort(problems)
	acc.Problems = strings.Join(problems, "; ")
	acc.ExpectedItems = len(titles)
	for _, state := range titles {
		switch state {
		case titleMatched:
			acc.MatchedItems++
		case titleUnmatched:
			acc.UnmatchedItems++
		case titleWrong:
			acc.WrongItems++
		}
	}
	if acc.ExpectedItems > 0 {
		acc.MatchPct = 100 * float64(acc.MatchedItems) / float64(acc.ExpectedItems)
	}
	return acc
}

// add counts another library's files and titles as well.
func (acc *PipelineAccuracy) add(other *PipelineAccuracy) {
	acc.ExpectedItems += other.ExpectedItems
	acc.MatchedItems += other.MatchedItems
	acc.WrongItems += other.WrongItems
	acc.UnmatchedItems += other.UnmatchedItems
	acc.ExpectedEpFiles += other.ExpectedEpFiles
	acc.LinkedEpFiles += other.LinkedEpFiles
	acc.WrongEpFiles += other.WrongEpFiles
	acc.UnexpectedMatches += other.UnexpectedMatches
	acc.MissingFiles += other.MissingFiles
	acc.MatchPct = 100 * float64(acc.MatchedItems) / float64(max(acc.ExpectedItems, 1))
	acc.Problems = strings.Trim(acc.Problems+"; "+other.Problems, "; ")
}

func (acc *PipelineAccuracy) summary() string {
	out := fmt.Sprintf("%d/%d titles right", acc.MatchedItems, acc.ExpectedItems)
	if acc.ExpectedEpFiles > 0 {
		out += fmt.Sprintf(", %d/%d episodes", acc.LinkedEpFiles, acc.ExpectedEpFiles)
	}
	for _, problem := range []struct {
		count int
		name  string
	}{{acc.UnmatchedItems, "unmatched"}, {acc.WrongItems, "wrong"}, {acc.WrongEpFiles, "wrong episodes"},
		{acc.MissingFiles, "files missing"}, {acc.UnexpectedMatches, "unexpected"}} {
		if problem.count > 0 {
			out += fmt.Sprintf(", %d %s", problem.count, problem.name)
		}
	}
	if acc.Problems != "" {
		out += " (" + acc.Problems + ")"
	}
	return out
}

// FormatPipelineSummary renders a concise terminal table for a PipelineReport.
// Every figure is per operation.
func FormatPipelineSummary(r *PipelineReport) string {
	var b strings.Builder
	c := r.Config
	fmt.Fprintf(&b, "Pipeline: %d movies, %d episodes, %d/%d workers, provider wait %s (spread %.1f, %.0f/s), settled=%t, PostgreSQL %s %s, %s%s\n",
		c.Library.Movies, c.Library.Episodes, c.Workers, c.MatchWorkers, c.Provider.Median, c.Provider.Spread, c.Provider.Rate, c.Settled,
		c.Postgres, c.Collation, c.FFprobe, c.secondNote())
	b.WriteString(formatWarnings(r.Warnings))
	for _, s := range r.Scenarios {
		fmt.Fprintf(&b, "\n%s: %d files, %d new, %d operations; %s\n", s.Name, s.FilesTotal, s.FilesNew, s.Operations, s.Accuracy.summary())
		for _, m := range passMetrics {
			if value, ok := m.value(&s); ok {
				fmt.Fprintf(&b, "  %-26s %s\n", m.name, m.format(value))
			}
		}
		for i, q := range s.DBTopQueries[:min(3, len(s.DBTopQueries))] {
			fmt.Fprintf(&b, "  top query %d: %.0f ms in %d calls: %.110s\n", i+1, q.TotalMS, q.Calls, q.SQL)
		}
	}
	return b.String()
}

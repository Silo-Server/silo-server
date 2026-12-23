package scanbench

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/libraryingest"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/migrations"
)

// PipelineConfig controls the in-process PostgreSQL scan+match benchmark.
type PipelineConfig struct {
	DatabaseURL       string
	Movies            int
	Series            int
	EpisodesPerSeries int
	Workers           int
	MatchWorkers      int
	TiePct            int           // percentage of untagged movies that return a same-title+year TMDB tie
	RealProbe         bool          // generate real MKV clips and use the normal scanner probe
	FFmpegPath        string        // default "ffmpeg"
	FFprobePath       string        // default "ffprobe"
	ProviderDelay     time.Duration // optional artificial latency per provider RPC
	KeepDB            bool
	Scenarios         []string // subset of: movies, series (empty = both)
}

// DefaultPipelineConfig returns a fast, realistic baseline configuration.
func DefaultPipelineConfig() PipelineConfig {
	return PipelineConfig{
		Movies:            100,
		Series:            20,
		EpisodesPerSeries: 10,
		Workers:           8,
		MatchWorkers:      8,
		TiePct:            3,
		FFmpegPath:        defaultFFmpeg,
		FFprobePath:       defaultFFprobe,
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

// ProviderCallStats tracks deterministic provider calls during a scenario.
type ProviderCallStats struct {
	Search      int64 `json:"search"`
	GetMetadata int64 `json:"get_metadata"`
	GetSeasons  int64 `json:"get_seasons"`
	GetEpisodes int64 `json:"get_episodes"`
	GetImages   int64 `json:"get_images"`
}

// Total returns all provider RPCs combined.
func (p ProviderCallStats) Total() int64 {
	return p.Search + p.GetMetadata + p.GetSeasons + p.GetEpisodes + p.GetImages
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
	UnexpectedMatches int     `json:"unexpected_matches,omitempty"`
}

// PipelineScenarioResult holds full timing, DB, probe, allocation, and accuracy
// metrics for one scan/ingest pass.
type PipelineScenarioResult struct {
	Name                string                `json:"name"`
	Kind                string                `json:"kind"` // movies, series
	Mode                string                `json:"mode"` // first, noop, incremental, subtree, new_season
	FilesTotal          int                   `json:"files_total"`
	FilesNew            int                   `json:"files_new"`
	FilesUpdated        int                   `json:"files_updated"`
	FilesUnchanged      int                   `json:"files_unchanged"`
	FilesMissing        int                   `json:"files_missing"`
	ScanErrors          int                   `json:"scan_errors"`
	WallMS              float64               `json:"wall_ms"`
	ScanPhaseMS         float64               `json:"scan_phase_ms"`
	MatchPhaseMS        float64               `json:"match_phase_ms"`
	RetryPhaseMS        float64               `json:"retry_phase_ms"`
	FilesPerSec         float64               `json:"files_per_sec"`
	MSPerFile           float64               `json:"ms_per_file"`
	Probes              int64                 `json:"probes"`
	ProviderCalls       ProviderCallStats     `json:"provider_calls"`
	DBStatementsTotal   int64                 `json:"db_statements_total"`
	DBStatementsByPhase map[string]int64      `json:"db_statements_by_phase"`
	DBTopQueries        []QueryStat           `json:"db_top_queries,omitempty"`
	DBTuplesWritten     int64                 `json:"db_tuples_written"`
	DBTableWrites       map[string]TupleDelta `json:"db_table_writes,omitempty"`
	GoMallocs           uint64                `json:"go_mallocs"`
	GoAllocBytes        uint64                `json:"go_alloc_bytes"`
	GoHeapInuseEndBytes uint64                `json:"go_heap_inuse_end_bytes"`
	Accuracy            *PipelineAccuracy     `json:"accuracy,omitempty"`
}

// PipelineReport summarizes an in-process Postgres pipeline benchmark run.
type PipelineReport struct {
	Config    PipelineConfigSummary    `json:"config"`
	Scenarios []PipelineScenarioResult `json:"scenarios"`
}

// PipelineConfigSummary records non-secret config parameters in the report.
type PipelineConfigSummary struct {
	Movies            int     `json:"movies"`
	Series            int     `json:"series"`
	EpisodesPerSeries int     `json:"episodes_per_series"`
	Workers           int     `json:"workers"`
	MatchWorkers      int     `json:"match_workers"`
	TiePct            int     `json:"tie_pct"`
	RealProbe         bool    `json:"real_probe"`
	ProviderDelayMS   float64 `json:"provider_delay_ms,omitempty"`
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

type benchTracer struct {
	mu         sync.Mutex
	statements map[string]int64
	bySQL      map[string]*sqlAgg
}

func newBenchTracer() *benchTracer {
	return &benchTracer{
		statements: make(map[string]int64),
		bySQL:      make(map[string]*sqlAgg),
	}
}

func phaseOf(ctx context.Context) string {
	if p, ok := ctx.Value(phaseKey{}).(string); ok && p != "" {
		return p
	}
	return "other"
}

func normalizeSQLPreview(sql string) string {
	fields := strings.Fields(sql)
	joined := strings.Join(fields, " ")
	if len(joined) > 120 {
		return joined[:117] + "..."
	}
	return joined
}

func (t *benchTracer) record(ctx context.Context, sql string, dur time.Duration) {
	phase := phaseOf(ctx)
	norm := normalizeSQLPreview(sql)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.statements[phase]++
	agg, ok := t.bySQL[norm]
	if !ok {
		agg = &sqlAgg{}
		t.bySQL[norm] = agg
	}
	agg.calls++
	agg.totalNS += dur.Nanoseconds()
}

func (t *benchTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, queryStartKey{}, queryStartInfo{sql: data.SQL, start: time.Now()})
}

func (t *benchTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	info, _ := ctx.Value(queryStartKey{}).(queryStartInfo)
	t.record(ctx, info.sql, time.Since(info.start))
}

func (t *benchTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return context.WithValue(ctx, queryStartKey{}, queryStartInfo{start: time.Now()})
}

func (t *benchTracer) TraceBatchQuery(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	t.record(ctx, data.SQL, 0)
}

func (t *benchTracer) TraceBatchEnd(_ context.Context, _ *pgx.Conn, _ pgx.TraceBatchEndData) {}

func (t *benchTracer) topQueries(limit int) []QueryStat {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]QueryStat, 0, len(t.bySQL))
	for sql, agg := range t.bySQL {
		out = append(out, QueryStat{
			SQL:     sql,
			Calls:   agg.calls,
			TotalMS: float64(agg.totalNS) / 1e6,
		})
	}
	slices.SortFunc(out, func(a, b QueryStat) int {
		if a.Calls != b.Calls {
			if a.Calls > b.Calls {
				return -1
			}
			return 1
		}
		if a.TotalMS > b.TotalMS {
			return -1
		}
		if a.TotalMS < b.TotalMS {
			return 1
		}
		return strings.Compare(a.SQL, b.SQL)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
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

// --- Isolated Postgres database management ---

func openBenchPool(ctx context.Context, cfg *pgxpool.Config, tracer *benchTracer) (*pgxpool.Pool, error) {
	copyCfg := cfg.Copy()
	copyCfg.ConnConfig.RuntimeParams["jit"] = "off"
	copyCfg.ConnConfig.Tracer = nil
	copyCfg.AfterConnect = nil
	copyCfg.MaxConns = 24
	if tracer != nil {
		copyCfg.ConnConfig.Tracer = tracer
	}
	return pgxpool.NewWithConfig(ctx, copyCfg)
}

func createTempBenchDB(ctx context.Context, baseDSN string, keepDB bool) (*pgxpool.Config, func(), error) {
	if strings.TrimSpace(baseDSN) == "" {
		return nil, nil, errors.New("database URL is required (-db or SILO_BENCH_DATABASE_URL / SILO_TEST_DATABASE_URL)")
	}
	baseCfg, err := pgxpool.ParseConfig(baseDSN)
	if err != nil {
		return nil, nil, fmt.Errorf("parse database URL: %w", err)
	}
	var suffix [3]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return nil, nil, fmt.Errorf("generate database name: %w", err)
	}
	prefix := baseCfg.ConnConfig.Database
	if len(prefix) > 40 {
		prefix = prefix[:40]
	}
	dbName := fmt.Sprintf("%s_scanbench_%s", prefix, hex.EncodeToString(suffix[:]))

	adminCfg := baseCfg.Copy()
	adminCfg.ConnConfig.Database = pgMaintenanceDB
	admin, err := openBenchPool(ctx, adminCfg, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("connect maintenance database: %w", err)
	}
	defer admin.Close()

	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{dbName}.Sanitize()); err != nil {
		return nil, nil, fmt.Errorf("create temp database %s: %w", dbName, err)
	}

	cleanup := func() {
		if keepDB {
			return
		}
		dropCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		pool, err := openBenchPool(dropCtx, adminCfg, nil)
		if err != nil {
			return
		}
		defer pool.Close()
		_, _ = pool.Exec(dropCtx, "DROP DATABASE IF EXISTS "+pgx.Identifier{dbName}.Sanitize()+" WITH (FORCE)")
	}

	cloneCfg := baseCfg.Copy()
	cloneCfg.ConnConfig.Database = dbName
	migPool, err := openBenchPool(ctx, cloneCfg, nil)
	if err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("open temp database %s: %w", dbName, err)
	}
	migErr := database.MigrateOnly(ctx, migPool, migrations.FS, "sql")
	migPool.Close()
	if migErr != nil {
		cleanup()
		return nil, nil, fmt.Errorf("migrate temp database %s: %w", dbName, migErr)
	}
	return cloneCfg, cleanup, nil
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

func waitZeroBackends(ctx context.Context, conn *pgx.Conn, dbName string) error {
	deadline := time.Now().Add(15 * time.Second)
	for {
		var n int
		if err := conn.QueryRow(ctx,
			`SELECT count(*) FROM pg_stat_activity WHERE datname = $1 AND backend_type = 'client backend' AND pid <> pg_backend_pid()`,
			dbName,
		).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for %d client backends on %s", n, dbName)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

// RunPipelineBenchmark executes the full in-process PostgreSQL scan+match suite
// (first scan, no-op rescan, incremental add rescan, and scoped subtree rescan).
func RunPipelineBenchmark(ctx context.Context, cfg PipelineConfig) (*PipelineReport, error) {
	if cfg.Workers <= 0 {
		cfg.Workers = 8
	}
	if cfg.MatchWorkers <= 0 {
		cfg.MatchWorkers = 8
	}
	kinds := cfg.Scenarios
	if len(kinds) == 0 {
		kinds = []string{kindMovies, kindSeries}
	}

	workDir, err := os.MkdirTemp("", "silo-scanbench-*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	var baseClip string
	if cfg.RealProbe {
		baseClip = filepath.Join(workDir, "base.mkv")
		if err := GenerateBaseClip(ctx, cfg.FFmpegPath, baseClip); err != nil {
			return nil, err
		}
	}

	probePath, err := pipelineProbePath(ctx, cfg, workDir, baseClip)
	if err != nil {
		return nil, err
	}

	report := &PipelineReport{
		Config: PipelineConfigSummary{
			Movies:            cfg.Movies,
			Series:            cfg.Series,
			EpisodesPerSeries: cfg.EpisodesPerSeries,
			Workers:           cfg.Workers,
			MatchWorkers:      cfg.MatchWorkers,
			TiePct:            cfg.TiePct,
			RealProbe:         cfg.RealProbe,
			ProviderDelayMS:   float64(cfg.ProviderDelay.Nanoseconds()) / 1e6,
		},
	}

	for _, kind := range kinds {
		results, err := runKindPipeline(ctx, cfg, workDir, baseClip, probePath, kind)
		if err != nil {
			return nil, fmt.Errorf("pipeline %s: %w", kind, err)
		}
		report.Scenarios = append(report.Scenarios, results...)
	}
	return report, nil
}

func runKindPipeline(
	ctx context.Context,
	cfg PipelineConfig,
	workDir, baseClip, probePath string,
	kind string,
) ([]PipelineScenarioResult, error) {
	tree, err := BuildSyntheticTree(workDir, kind, cfg, baseClip)
	if err != nil {
		return nil, err
	}
	dbCfg, cleanup, err := createTempBenchDB(ctx, cfg.DatabaseURL, cfg.KeepDB)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	// Create the library folder outside measured windows.
	setupPool, err := openBenchPool(ctx, dbCfg, nil)
	if err != nil {
		return nil, err
	}
	folderType := kindMovies
	if kind == kindSeries {
		folderType = "tv"
	}
	folder, err := catalog.NewFolderRepository(setupPool).Create(ctx, catalog.CreateFolderInput{
		Name:  "ScanBench " + kind,
		Type:  folderType,
		Paths: []string{tree.Root},
	})
	setupPool.Close()
	if err != nil {
		return nil, fmt.Errorf("create folder: %w", err)
	}

	provider := newBenchProvider(tree.Titles, cfg.ProviderDelay)

	var out []PipelineScenarioResult

	// 1. First scan
	firstRes, err := measurePipelinePass(ctx, dbCfg, cfg, folder, tree, probePath, provider, kind, "first", "")
	if err != nil {
		return nil, fmt.Errorf("first pass: %w", err)
	}
	out = append(out, firstRes)

	// 2. No-op rescan
	noopRes, err := measurePipelinePass(ctx, dbCfg, cfg, folder, tree, probePath, provider, kind, "noop", "")
	if err != nil {
		return nil, fmt.Errorf("noop pass: %w", err)
	}
	out = append(out, noopRes)

	// 3. Incremental (+5% new files) rescan
	if _, err := tree.AddIncrementalFiles(provider); err != nil {
		return nil, fmt.Errorf("add incremental files: %w", err)
	}
	incRes, err := measurePipelinePass(ctx, dbCfg, cfg, folder, tree, probePath, provider, kind, "incremental", "")
	if err != nil {
		return nil, fmt.Errorf("incremental pass: %w", err)
	}
	out = append(out, incRes)

	// 4. Scoped subtree no-op rescan
	subRes, err := measurePipelinePass(ctx, dbCfg, cfg, folder, tree, probePath, provider, kind, "subtree", tree.SubtreeScope)
	if err != nil {
		return nil, fmt.Errorf("subtree pass: %w", err)
	}
	out = append(out, subRes)
	if kind == kindSeries {
		scope, err := tree.addUnseenSeason(provider)
		if err != nil {
			return nil, fmt.Errorf("add season: %w", err)
		}
		fresh, err := measurePipelinePass(ctx, dbCfg, cfg, folder, tree, probePath, provider, kind, "new_season", scope)
		if err != nil {
			return nil, fmt.Errorf("new season pass: %w", err)
		}
		out = append(out, fresh)
	}

	return out, nil
}

func measurePipelinePass(
	ctx context.Context,
	dbCfg *pgxpool.Config,
	cfg PipelineConfig,
	folder *models.MediaFolder,
	tree *SyntheticTree,
	probePath string,
	provider *benchProvider,
	kind, mode, scopePath string,
) (PipelineScenarioResult, error) {
	var res PipelineScenarioResult
	res.Name = kind + "_" + mode
	res.Kind = kind
	res.Mode = mode

	samplerCfg := dbCfg.ConnConfig.Copy()
	samplerCfg.Tracer = nil
	samplerCfg.RuntimeParams["jit"] = "off"
	samplerCfg.RuntimeParams["stats_fetch_consistency"] = "none"
	sampler, err := pgx.ConnectConfig(ctx, samplerCfg)
	if err != nil {
		return res, fmt.Errorf("connect stats sampler: %w", err)
	}
	defer func() { _ = sampler.Close(context.WithoutCancel(ctx)) }()

	if err := waitZeroBackends(ctx, sampler, dbCfg.ConnConfig.Database); err != nil {
		return res, err
	}
	beforeTuples, err := sampleTableTuples(ctx, sampler)
	if err != nil {
		return res, err
	}

	beforeProbes, err := completedPipelineProbes()
	if err != nil {
		return res, err
	}
	tracer := newBenchTracer()
	pool, err := openBenchPool(ctx, dbCfg, tracer)
	if err != nil {
		return res, err
	}

	executor := wirePipelineExecutor(pool, probePath, provider, cfg)

	beforeProvider := provider.snapshot()

	runtime.GC()
	var memBefore, memAfter runtime.MemStats
	runtime.ReadMemStats(&memBefore)

	start := time.Now()
	var ingestRes *libraryingest.Result
	var ingestErr error
	if scopePath == "" {
		ingestRes, ingestErr = executor.IngestFolder(ctx, folder)
	} else {
		ingestRes, ingestErr = executor.IngestSubtree(ctx, folder, scopePath)
	}
	wall := time.Since(start)
	runtime.ReadMemStats(&memAfter)

	pool.Close()
	if ingestErr != nil {
		return res, fmt.Errorf("ingest %s: %w", res.Name, ingestErr)
	}

	if err := waitZeroBackends(ctx, sampler, dbCfg.ConnConfig.Database); err != nil {
		return res, err
	}
	afterTuples, err := sampleTableTuples(ctx, sampler)
	if err != nil {
		return res, err
	}

	afterProbes, err := completedPipelineProbes()
	if err != nil {
		return res, err
	}
	afterProvider := provider.snapshot()

	populateScenarioResult(&res, ingestRes, wall, afterProbes-beforeProbes, beforeProvider, afterProvider, tracer, beforeTuples, afterTuples, memBefore, memAfter)
	res.Accuracy, err = measurePipelineAccuracy(ctx, sampler, folder.ID, tree)
	if err != nil {
		return res, err
	}
	return res, nil
}

func populateScenarioResult(
	res *PipelineScenarioResult,
	ingestRes *libraryingest.Result,
	wall time.Duration,
	probes int64,
	beforeProvider, afterProvider ProviderCallStats,
	tracer *benchTracer,
	beforeTuples, afterTuples map[string]TupleDelta,
	memBefore, memAfter runtime.MemStats,
) {
	res.WallMS = float64(wall.Nanoseconds()) / 1e6
	res.ScanPhaseMS = float64(ingestRes.ScanDuration.Nanoseconds()) / 1e6
	res.MatchPhaseMS = float64(ingestRes.MatchDuration.Nanoseconds()) / 1e6
	res.RetryPhaseMS = float64(ingestRes.RetryDuration.Nanoseconds()) / 1e6
	if ingestRes.ScanResult != nil {
		sr := ingestRes.ScanResult
		res.FilesNew = sr.New
		res.FilesUpdated = sr.Updated
		res.FilesUnchanged = sr.Unchanged
		res.FilesMissing = sr.Missing
		res.ScanErrors = sr.Errors
		res.FilesTotal = sr.New + sr.Updated + sr.Unchanged
	}
	if res.FilesTotal > 0 && wall > 0 {
		res.FilesPerSec = float64(res.FilesTotal) / wall.Seconds()
		res.MSPerFile = res.WallMS / float64(res.FilesTotal)
	}
	res.Probes = probes
	res.ProviderCalls = ProviderCallStats{
		Search:      afterProvider.Search - beforeProvider.Search,
		GetMetadata: afterProvider.GetMetadata - beforeProvider.GetMetadata,
		GetSeasons:  afterProvider.GetSeasons - beforeProvider.GetSeasons,
		GetEpisodes: afterProvider.GetEpisodes - beforeProvider.GetEpisodes,
		GetImages:   afterProvider.GetImages - beforeProvider.GetImages,
	}
	res.DBStatementsByPhase = make(map[string]int64, len(tracer.statements))
	for phase, count := range tracer.statements {
		res.DBStatementsByPhase[phase] = count
		res.DBStatementsTotal += count
	}
	res.DBTopQueries = tracer.topQueries(8)
	res.DBTableWrites = make(map[string]TupleDelta)
	for table, after := range afterTuples {
		before := beforeTuples[table]
		delta := TupleDelta{
			Ins: after.Ins - before.Ins,
			Upd: after.Upd - before.Upd,
			Del: after.Del - before.Del,
		}
		if delta.Total() > 0 {
			res.DBTableWrites[table] = delta
			res.DBTuplesWritten += delta.Total()
		}
	}
	res.GoMallocs = memAfter.Mallocs - memBefore.Mallocs
	res.GoAllocBytes = memAfter.TotalAlloc - memBefore.TotalAlloc
	res.GoHeapInuseEndBytes = memAfter.HeapInuse
}

func wirePipelineExecutor(pool *pgxpool.Pool, ffprobePath string, provider metadata.Provider, cfg PipelineConfig) *libraryingest.Executor {
	files := scanner.NewFileRepository(pool)
	folders := catalog.NewFolderRepository(pool)
	skipped := metadata.NewSkippedRootRepository(pool)
	service := metadata.NewMetadataService(
		metadata.NewChainRepository(pool),
		nil,
		nil,
		catalog.NewItemRepository(pool),
		catalog.NewProviderIDRepository(pool),
		catalog.NewEpisodeRepository(pool),
		catalog.NewSeasonRepository(pool),
		catalog.NewLibraryItemRepository(pool),
		folders,
		catalog.NewPersonRepository(pool),
		files,
		skipped,
		nil,
		catalog.NewRootClaimRepository(pool),
	)
	service.SetLibraryRootResolver(folders)
	service.SetLocalSidecarStore(metadata.NewLocalSidecarRepository(pool))
	service.SetStaticProviders("en", provider)

	movieQueue := metadata.NewMovieMatchQueueRepository(pool, files)
	seriesQueue := metadata.NewSeriesRootMatchQueueRepository(pool)
	matchWorker := metadata.NewMatchWorker(service, files, cfg.MatchWorkers, 500, 30*time.Second)
	matchWorker.SetMovieFileClaimer(movieQueue)
	matchWorker.SetSeriesRootClaimer(seriesQueue, true)

	scan := scanner.NewScanner(files, ffprobePath, nil, cfg.Workers, true, 24*time.Hour)
	scan.SetMetadataQueueProducer(metadata.NewMatchQueueCoordinator(movieQueue, seriesQueue))
	scan.SetMovieQueueSyncer(movieQueue)
	movieQueue.SetExtraAttacher(matchWorker.MovieExtraAttacher(scan.AttachMovieExtras))
	scan.SetSeriesQueueSyncer(seriesQueue)

	exec := libraryingest.NewExecutor(
		&phaseScanner{Scanner: scan},
		&phaseMatcher{MatchWorker: matchWorker},
		folders,
		skipped,
		nil,
		nil,
	)
	exec.SetLocalSidecarChecker(service)
	return exec
}

type episodePosition struct {
	Season  int `json:"season"`
	Episode int `json:"episode"`
}

type pipelineFileMatch struct {
	filePath    string
	status      string
	tmdbID      string
	tvdbID      string
	position    episodePosition
	wrongSeries bool
}

func measurePipelineAccuracy(ctx context.Context, conn *pgx.Conn, folderID int, tree *SyntheticTree) (*PipelineAccuracy, error) {
	itemType := kindMovie
	if tree.Kind == kindSeries {
		itemType = kindSeries
	}
	rows, err := conn.Query(ctx, `
		SELECT f.file_path, mi.status,
			COALESCE(mip_tmdb.provider_id, COALESCE(mi.tmdb_id::text, '')),
			COALESCE(mip_tvdb.provider_id, ''),
			COALESCE(e.season_number,0), COALESCE(e.episode_number,0),
			e.content_id IS NOT NULL AND e.series_id <> mi.content_id
		FROM media_files f
		LEFT JOIN episodes e ON e.content_id = f.episode_id
		JOIN media_items mi ON mi.content_id = COALESCE(f.content_id, e.series_id)
		LEFT JOIN media_item_provider_ids mip_tmdb
			ON mip_tmdb.content_id = mi.content_id AND mip_tmdb.provider = 'tmdb'
		LEFT JOIN media_item_provider_ids mip_tvdb
			ON mip_tvdb.content_id = mi.content_id AND mip_tvdb.provider = 'tvdb'
		WHERE f.media_folder_id = $1 AND f.missing_since IS NULL AND mi.type = $2
	`, folderID, itemType)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var matches []pipelineFileMatch
	for rows.Next() {
		var m pipelineFileMatch
		if err := rows.Scan(&m.filePath, &m.status, &m.tmdbID, &m.tvdbID, &m.position.Season, &m.position.Episode, &m.wrongSeries); err != nil {
			return nil, err
		}
		matches = append(matches, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return scorePipelineIdentityMatches(tree, matches), nil
}

func scorePipelineIdentityMatches(tree *SyntheticTree, matches []pipelineFileMatch) *PipelineAccuracy {
	acc := &PipelineAccuracy{ExpectedItems: tree.ExpectedItems, ExpectedEpFiles: tree.ExpectedEps}
	byPath := make(map[string]pipelineFileMatch, len(matches))
	for _, m := range matches {
		byPath[m.filePath] = m
	}
	// Start from the generator's paths and coordinates. A missing file must
	// count even when another version in the same folder matched.
	byFolder := make(map[string][]string, len(tree.Titles))
	for _, path := range tree.Files {
		rel, err := filepath.Rel(tree.Root, path)
		if err != nil {
			continue
		}
		folder, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
		byFolder[folder] = append(byFolder[folder], path)
	}
	for _, title := range tree.Titles {
		paths := byFolder[title.Folder]
		want := title.providerIDs()
		correct, wrong := len(paths) > 0, false
		for _, path := range paths {
			got := byPath[path]
			delete(byPath, path)
			if got.status != statusMatched {
				correct = false
				continue
			}
			same := pipelineMatchMatchesExpected(title.Kind, want, got)
			wrong = wrong || !same
			if title.Kind != kindSeries {
				continue
			}
			switch {
			case got.position.Episode == 0:
				correct = false
			case !same || got.wrongSeries || got.position != tree.episodes[path]:
				acc.WrongEpFiles++
				wrong = true
			default:
				acc.LinkedEpFiles++
			}
		}
		switch {
		case wrong:
			acc.WrongItems++
		case correct:
			acc.MatchedItems++
		default:
			acc.UnmatchedItems++
		}
	}
	for _, extra := range byPath {
		if extra.status == statusMatched {
			acc.UnexpectedMatches++
		}
	}
	if acc.ExpectedItems > 0 {
		acc.MatchPct = 100 * float64(acc.MatchedItems) / float64(acc.ExpectedItems)
	}
	return acc
}

func pipelineMatchMatchesExpected(kind string, want map[string]string, got pipelineFileMatch) bool {
	if kind == kindSeries {
		wantTVDB := want["tvdb"]
		wantTMDB := want[providerTMDB]
		hasMatch := (wantTVDB != "" && got.tvdbID == wantTVDB) || (wantTMDB != "" && got.tmdbID == wantTMDB)
		if !hasMatch {
			return false
		}
		if got.tvdbID != "" && wantTVDB != "" && got.tvdbID != wantTVDB {
			return false
		}
		if got.tmdbID != "" && wantTMDB != "" && got.tmdbID != wantTMDB {
			return false
		}
		return true
	}
	wantTMDB := want[providerTMDB]
	return wantTMDB != "" && got.tmdbID == wantTMDB
}

// FormatPipelineSummary renders a concise terminal table for a PipelineReport.
func FormatPipelineSummary(r *PipelineReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Pipeline Benchmark (movies=%d, series=%d×%d eps, workers=%d/%d, tie=%d%%, real_probe=%t)\n",
		r.Config.Movies, r.Config.Series, r.Config.EpisodesPerSeries, r.Config.Workers, r.Config.MatchWorkers, r.Config.TiePct, r.Config.RealProbe)
	fmt.Fprintf(&b, "  %-19s %6s %9s %8s %7s %7s %8s %8s %9s\n",
		"Scenario", "Files", "Wall(ms)", "Files/s", "Probes", "ProvRPC", "DBStmts", "DBWrites", "Alloc(MB)")
	for _, s := range r.Scenarios {
		fmt.Fprintf(&b, "  %-19s %6d %9.1f %8.1f %7d %7d %8d %8d %9.1f\n",
			s.Name, s.FilesTotal, s.WallMS, s.FilesPerSec, s.Probes, s.ProviderCalls.Total(),
			s.DBStatementsTotal, s.DBTuplesWritten, float64(s.GoAllocBytes)/(1024*1024))
		if s.Accuracy != nil {
			extra := ""
			if s.Accuracy.WrongItems > 0 {
				extra += fmt.Sprintf(", %d wrong", s.Accuracy.WrongItems)
			}
			if s.Accuracy.ExpectedEpFiles > 0 {
				extra += fmt.Sprintf(", correct episode links %d/%d (%d wrong)", s.Accuracy.LinkedEpFiles, s.Accuracy.ExpectedEpFiles, s.Accuracy.WrongEpFiles)
			}
			if s.Accuracy.UnexpectedMatches > 0 {
				extra += fmt.Sprintf(", %d unexpected matches", s.Accuracy.UnexpectedMatches)
			}
			fmt.Fprintf(&b, "      accuracy: %d/%d matched (%.1f%%), %d unmatched%s\n",
				s.Accuracy.MatchedItems, s.Accuracy.ExpectedItems, s.Accuracy.MatchPct, s.Accuracy.UnmatchedItems, extra)
		}
		if s.Mode == "noop" || s.Mode == "subtree" {
			if len(s.DBTableWrites) > 0 {
				tables := make([]string, 0, len(s.DBTableWrites))
				for k := range s.DBTableWrites {
					tables = append(tables, k)
				}
				slices.Sort(tables)
				parts := make([]string, 0, len(tables))
				for _, t := range tables {
					d := s.DBTableWrites[t]
					parts = append(parts, fmt.Sprintf("%s(+%d/~%d/-%d)", t, d.Ins, d.Upd, d.Del))
				}
				fmt.Fprintf(&b, "      writes: %s\n", strings.Join(parts, ", "))
			}
		}
	}
	return b.String()
}

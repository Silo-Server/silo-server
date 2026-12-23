package metadata_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/libraryingest"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/migrations"
)

const (
	scanCostMaxConns       = 20
	scanCostBarrierTimeout = 30 * time.Second
	scanCostBarrierPoll    = 10 * time.Millisecond
	scanCostFolderPathsSQL = "SELECT media_folder_id, path FROM media_folder_paths WHERE media_folder_id = ANY($1) ORDER BY id ASC"

	// scanCostTemplateURLEnv and scanCostRunEnv come from scripts/ci/dbpins
	// (cloneEnv): the migrated template's URL and the run token that names, and
	// so sweeps, every database a run creates.
	scanCostTemplateURLEnv = "DBPINS_TEST_TEMPLATE_URL"
	scanCostRunEnv         = "DBPINS_TEST_RUN"
	// PostgreSQL silently truncates a longer database name.
	scanCostMaxDatabaseName = 63
)

func scanCostOpenPool(ctx context.Context, config *pgxpool.Config, tracer *scanCostTracer) (*pgxpool.Pool, error) {
	config = config.Copy()
	config.ConnConfig.RuntimeParams["jit"] = "off"
	config.ConnConfig.Tracer = nil
	config.AfterConnect = nil
	config.MinConns = 0
	config.MinIdleConns = 0
	if tracer != nil {
		config.MaxConns = scanCostMaxConns
		config.ConnConfig.Tracer = tracer
	}
	return pgxpool.NewWithConfig(ctx, config)
}

func scanCostClone(t testing.TB) *pgxpool.Config {
	t.Helper()
	config, cleanup := scanCostNewClone(t)
	t.Cleanup(cleanup)
	return config
}

// scanCostNewClone makes a migrated database this test owns. Under dbpins in
// its default mode the database is a copy of the run's template
// (DBPINS_TEST_TEMPLATE_URL), named dbpins_<run>_scancost_<hex>, which dbpins
// drops if the test binary is killed. Everywhere else (dbpins -shared, a direct
// go test, the benchmark) other sessions may be connected to the database
// SILO_TEST_DATABASE_URL names, and PostgreSQL refuses to copy a database that
// has a session, so the test never reads that database: it creates an empty
// <name>_scancost_<hex> on the same server and applies the repository's
// migrations to it. Both paths run CREATE DATABASE and DROP DATABASE on the
// postgres maintenance database. A benchmark drops each clone before the next
// iteration through the returned function.
func scanCostNewClone(t testing.TB) (*pgxpool.Config, func()) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	source, prefix, copyTemplate := dsn, "", false
	if template, run := os.Getenv(scanCostTemplateURLEnv), os.Getenv(scanCostRunEnv); template != "" && run != "" {
		source, prefix, copyTemplate = template, "dbpins_"+run+"_scancost_", true
	}
	ctx := t.Context()
	config, err := pgxpool.ParseConfig(source)
	if err != nil {
		t.Fatalf("parse scan-cost source database config: %v", err)
	}
	sourceName := config.ConnConfig.Database
	if prefix == "" {
		prefix = sourceName + "_scancost_"
	}
	suffix := make([]byte, 3)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatalf("name scan-cost clone: %v", err)
	}
	name := prefix + hex.EncodeToString(suffix)
	if len(name) > scanCostMaxDatabaseName {
		t.Fatalf("scan-cost clone name %q has %d bytes, want at most %d", name, len(name), scanCostMaxDatabaseName)
	}
	adminConfig := config.Copy()
	adminConfig.ConnConfig.Database = "postgres"
	admin, err := scanCostOpenPool(ctx, adminConfig, nil)
	if err != nil {
		t.Fatalf("open scan-cost clone admin pool: %v", err)
	}
	defer admin.Close()
	create := "CREATE DATABASE " + pgx.Identifier{name}.Sanitize()
	if copyTemplate {
		if err := scanCostCreateFromTemplate(ctx, adminConfig.ConnConfig, name, sourceName); err != nil {
			t.Fatalf("create scan-cost database %s (copy of template %t, from %s): %v", name, copyTemplate, sourceName, err)
		}
	} else if _, err := admin.Exec(ctx, create); err != nil {
		t.Fatalf("create scan-cost database %s (copy of template %t, from %s): %v", name, copyTemplate, sourceName, err)
	}
	cleanup := func() {
		ctx, cancel := context.WithTimeout(context.Background(), scanCostBarrierTimeout)
		defer cancel()
		if err := scanCostDropDatabase(ctx, adminConfig, name); err != nil {
			t.Errorf("drop scan-cost clone: %v", err)
		}
	}
	var backends int
	if err := admin.QueryRow(ctx, scanCostBackendsSQL, name).Scan(&backends); err != nil {
		cleanup()
		t.Fatalf("check fresh scan-cost clone sessions: %v", err)
	}
	if backends != 0 {
		cleanup()
		t.Fatalf("fresh scan-cost clone has %d client backends, want 0", backends)
	}
	clone := config.Copy()
	clone.ConnConfig.Database = name
	if !copyTemplate {
		if err := scanCostMigrate(ctx, clone); err != nil {
			cleanup()
			t.Fatalf("migrate scan-cost database %s: %v", name, err)
		}
	}
	return clone, cleanup
}

// scanCostCreateFromTemplate clones sourceName on a dedicated maintenance
// connection while holding the same per-template advisory lock used by dbpins
// and backuptest, retrying briefly on SQLSTATE 55006 if another session touches
// the template concurrently.
func scanCostCreateFromTemplate(ctx context.Context, connCfg *pgx.ConnConfig, name, sourceName string) error {
	conn, err := pgx.ConnectConfig(ctx, connCfg.Copy())
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.Background()) }()
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock(hashtext($1)::bigint)", sourceName); err != nil {
		return err
	}
	createSQL := "CREATE DATABASE " + pgx.Identifier{name}.Sanitize() + " TEMPLATE " + pgx.Identifier{sourceName}.Sanitize()
	const maxAttempts = 40
	for attempt := range maxAttempts {
		_, err = conn.Exec(ctx, createSQL)
		if err == nil {
			return nil
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "55006" || attempt == maxAttempts-1 {
			return err
		}
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return nil
}

// scanCostMigrate prepares the empty database config names the way the CI
// migrator and cmd/silo --migrate-only do: the repository's migrations, then the
// audit-detail indexes (database.MigrateOnly). It closes its connections before
// it returns.
func scanCostMigrate(ctx context.Context, config *pgxpool.Config) error {
	pool, err := scanCostOpenPool(ctx, config, nil)
	if err != nil {
		return err
	}
	defer pool.Close()
	return database.MigrateOnly(ctx, pool, migrations.FS, "sql")
}

// scanCostDropDatabase drops name through adminConfig, which must name the
// postgres maintenance database.
func scanCostDropDatabase(ctx context.Context, adminConfig *pgxpool.Config, name string) error {
	admin, err := scanCostOpenPool(ctx, adminConfig, nil)
	if err != nil {
		return err
	}
	defer admin.Close()
	_, err = admin.Exec(ctx, "DROP DATABASE "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
	return err
}

const scanCostBackendsSQL = `SELECT count(*) FROM pg_stat_activity
	WHERE datname = $1 AND backend_type = 'client backend' AND pid <> pg_backend_pid()`

func scanCostBarrier(ctx context.Context, conn *pgx.Conn, name string) error {
	ctx, cancel := context.WithTimeout(ctx, scanCostBarrierTimeout)
	defer cancel()
	ticker := time.NewTicker(scanCostBarrierPoll)
	defer ticker.Stop()
	for {
		var backends int
		if err := conn.QueryRow(ctx, scanCostBackendsSQL, name).Scan(&backends); err != nil {
			return fmt.Errorf("scan-cost backend barrier: %w", err)
		}
		if backends == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("scan-cost backend barrier: %d client backends remain: %w", backends, ctx.Err())
		case <-ticker.C:
		}
	}
}

type scanCostPhaseKey struct{}
type scanCostSQLKey struct{}

func scanCostPhase(ctx context.Context) string {
	phase, _ := ctx.Value(scanCostPhaseKey{}).(string)
	switch phase {
	case "drain", "match", "finalize":
		return phase
	default:
		return "other"
	}
}

func scanCostFolderRead(phase, sql string) bool {
	return phase == "other" && (sql == scanCostFolderPathsSQL ||
		(strings.HasPrefix(sql, "SELECT ") && strings.HasSuffix(sql, " FROM media_folders WHERE id = $1")))
}

type scanCostStatementError struct {
	phase      string
	folderRead bool
	sql        string
	err        error
}

func (e *scanCostStatementError) Error() string {
	return fmt.Sprintf("scan-cost statement phase=%s folder-read=%t SQL=%q: %v", e.phase, e.folderRead, e.sql, e.err)
}

func (e *scanCostStatementError) Unwrap() error { return e.err }

type scanCostTracer struct {
	mu                  sync.Mutex
	statements          map[string]int64
	folderReads         int64
	exemptCancellations int64
	errors              []*scanCostStatementError
}

func (tracer *scanCostTracer) count(ctx context.Context, sql string) {
	phase := scanCostPhase(ctx)
	tracer.mu.Lock()
	defer tracer.mu.Unlock()
	tracer.statements[phase]++
	if scanCostFolderRead(phase, sql) {
		tracer.folderReads++
	}
}

func (tracer *scanCostTracer) recordError(ctx context.Context, sql string, err error) {
	if err == nil {
		return
	}
	phase := scanCostPhase(ctx)
	folderRead := scanCostFolderRead(phase, sql)
	tracer.mu.Lock()
	defer tracer.mu.Unlock()
	if folderRead && errors.Is(err, context.Canceled) {
		tracer.exemptCancellations++
		return
	}
	tracer.errors = append(tracer.errors, &scanCostStatementError{
		phase: phase, folderRead: folderRead, sql: sql, err: err,
	})
}

func (tracer *scanCostTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	tracer.count(ctx, data.SQL)
	return context.WithValue(ctx, scanCostSQLKey{}, data.SQL)
}

func (tracer *scanCostTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	sql, _ := ctx.Value(scanCostSQLKey{}).(string)
	tracer.recordError(ctx, sql, data.Err)
}

func (*scanCostTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchStartData) context.Context {
	statements := make([]string, len(data.Batch.QueuedQueries))
	for i, query := range data.Batch.QueuedQueries {
		statements[i] = query.SQL
	}
	return context.WithValue(ctx, scanCostSQLKey{}, strings.Join(statements, ";\n"))
}

func (tracer *scanCostTracer) TraceBatchQuery(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	tracer.count(ctx, data.SQL)
	tracer.recordError(ctx, data.SQL, data.Err)
}

func (tracer *scanCostTracer) TraceBatchEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchEndData) {
	sql, _ := ctx.Value(scanCostSQLKey{}).(string)
	tracer.recordError(ctx, sql, data.Err)
}

func TestScanCostTracerCancellationExemption(t *testing.T) {
	tests := []struct {
		name                    string
		phase                   string
		sql                     string
		err                     error
		wantExemptCancellations int64
		wantStatementErrors     int
	}{
		{
			name:                    "bucket read canceled",
			sql:                     scanCostFolderPathsSQL,
			err:                     fmt.Errorf("query canceled: %w", context.Canceled),
			wantExemptCancellations: 1,
			wantStatementErrors:     0,
		},
		{
			name:                    "non-bucket statement canceled",
			sql:                     "SELECT 1",
			err:                     fmt.Errorf("query canceled: %w", context.Canceled),
			wantExemptCancellations: 0,
			wantStatementErrors:     1,
		},
		{
			name:                    "bucket read fails otherwise",
			sql:                     scanCostFolderPathsSQL,
			err:                     errors.New("query failed"),
			wantExemptCancellations: 0,
			wantStatementErrors:     1,
		},
		{
			name:                    "folder read outside other canceled",
			phase:                   "drain",
			sql:                     scanCostFolderPathsSQL,
			err:                     fmt.Errorf("query canceled: %w", context.Canceled),
			wantExemptCancellations: 0,
			wantStatementErrors:     1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tracer := &scanCostTracer{statements: make(map[string]int64)}
			ctx := t.Context()
			if tt.phase != "" {
				ctx = context.WithValue(ctx, scanCostPhaseKey{}, tt.phase)
			}
			ctx = tracer.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{SQL: tt.sql})
			tracer.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{Err: tt.err})
			if got := tracer.exemptCancellations; got != tt.wantExemptCancellations {
				t.Errorf("exempt cancellations: observed %d, want %d", got, tt.wantExemptCancellations)
			}
			if got := len(tracer.errors); got != tt.wantStatementErrors {
				t.Errorf("statement errors: observed %d, want %d", got, tt.wantStatementErrors)
			}
		})
	}
}

type scanCostTuples struct {
	ins int64
	upd int64
	del int64
}

func scanCostSample(ctx context.Context, conn *pgx.Conn) (map[string]scanCostTuples, error) {
	rows, err := conn.Query(ctx, `SELECT relname, n_tup_ins, n_tup_upd, n_tup_del FROM pg_stat_user_tables`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sample := make(map[string]scanCostTuples)
	for rows.Next() {
		var table string
		var tuples scanCostTuples
		if err := rows.Scan(&table, &tuples.ins, &tuples.upd, &tuples.del); err != nil {
			return nil, err
		}
		sample[table] = tuples
	}
	return sample, rows.Err()
}

func scanCostSampler(ctx context.Context, config *pgxpool.Config) (*pgx.Conn, error) {
	connConfig := config.ConnConfig.Copy()
	connConfig.Tracer = nil
	connConfig.RuntimeParams["jit"] = "off"
	connConfig.RuntimeParams["stats_fetch_consistency"] = "none"
	conn, err := pgx.ConnectConfig(ctx, connConfig)
	if err != nil {
		return nil, fmt.Errorf("connect scan-cost sampler: %w", err)
	}
	var trackCounts string
	err = conn.QueryRow(ctx, "SELECT current_setting('track_counts')").Scan(&trackCounts)
	if err == nil && trackCounts != "on" {
		err = fmt.Errorf("scan-cost track_counts = %q, want on", trackCounts)
	}
	if err != nil {
		return nil, errors.Join(err, conn.Close(context.WithoutCancel(ctx)))
	}
	return conn, nil
}

type scanCostOperation func(context.Context, *pgxpool.Pool) error

type scanCostMeasurement struct {
	writes map[string]scanCostTuples
	tracer *scanCostTracer
	wall   time.Duration
}

func scanCostSetup(ctx context.Context, config *pgxpool.Config, setup scanCostOperation) error {
	if setup == nil {
		return nil
	}
	pool, err := scanCostOpenPool(ctx, config, nil)
	if err != nil {
		return err
	}
	defer pool.Close()
	return setup(ctx, pool)
}

func scanCostWarmPool(ctx context.Context, pool *pgxpool.Pool) error {
	conns := make([]*pgxpool.Conn, 0, scanCostMaxConns)
	defer func() {
		for _, conn := range conns {
			conn.Release()
		}
	}()
	for range scanCostMaxConns {
		conn, err := pool.Acquire(ctx)
		if err != nil {
			return fmt.Errorf("warm scan-cost measured pool: %w", err)
		}
		conns = append(conns, conn)
	}
	return nil
}

func scanCostMeasure(ctx context.Context, config *pgxpool.Config, setup, operation scanCostOperation) (result scanCostMeasurement, err error) {
	if err := scanCostSetup(ctx, config, setup); err != nil {
		return result, fmt.Errorf("scan-cost setup: %w", err)
	}
	sampler, err := scanCostSampler(ctx, config)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, sampler.Close(context.WithoutCancel(ctx))) }()
	if err := scanCostBarrier(ctx, sampler, config.ConnConfig.Database); err != nil {
		return result, err
	}
	baseline, err := scanCostSample(ctx, sampler)
	if err != nil {
		return result, fmt.Errorf("scan-cost baseline sample: %w", err)
	}
	result.tracer = &scanCostTracer{statements: make(map[string]int64)}
	pool, err := scanCostOpenPool(ctx, config, result.tracer)
	if err != nil {
		return result, err
	}
	defer pool.Close()
	if err := scanCostWarmPool(ctx, pool); err != nil {
		return result, err
	}
	start := time.Now()
	operationErr := operation(ctx, pool)
	result.wall = time.Since(start)
	pool.Close()
	barrierErr := scanCostBarrier(ctx, sampler, config.ConnConfig.Database)
	err = errors.Join(operationErr, barrierErr)
	for _, statementErr := range result.tracer.errors {
		err = errors.Join(err, statementErr)
	}
	if barrierErr != nil {
		return result, err
	}
	final, sampleErr := scanCostSample(ctx, sampler)
	if sampleErr != nil {
		return result, errors.Join(err, fmt.Errorf("scan-cost final sample: %w", sampleErr))
	}
	result.writes = make(map[string]scanCostTuples, len(final)+len(baseline))
	for table, counts := range final {
		result.writes[table] = counts
	}
	for table, counts := range baseline {
		last := result.writes[table]
		result.writes[table] = scanCostTuples{ins: last.ins - counts.ins, upd: last.upd - counts.upd, del: last.del - counts.del}
	}
	return result, err
}

func scanCostCheckWrites(t testing.TB, label string, got, want map[string]scanCostTuples) {
	t.Helper()
	tables := make(map[string]struct{}, len(got)+len(want))
	for table := range got {
		tables[table] = struct{}{}
	}
	for table := range want {
		tables[table] = struct{}{}
	}
	names := make([]string, 0, len(tables))
	for table := range tables {
		names = append(names, table)
	}
	slices.Sort(names)
	mismatch := false
	for _, table := range names {
		if got[table] != want[table] {
			t.Errorf("scan-cost %s table %s: want %+v, observed %+v", label, table, want[table], got[table])
			mismatch = true
		}
	}
	if mismatch {
		t.Error("update the want map and label each change legitimate or debt")
	}
}

func scanCostSeedFolder(ctx context.Context, pool *pgxpool.Pool, kind string) (int64, error) {
	var id int64
	err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name) VALUES ($1, 'Scan cost control') RETURNING id`, kind).Scan(&id)
	return id, err
}

func scanCostControl(t *testing.T, config *pgxpool.Config, setup, operation scanCostOperation, want map[string]scanCostTuples) {
	t.Helper()
	result, err := scanCostMeasure(t.Context(), config, setup, operation)
	if err != nil {
		t.Fatalf("scan-cost measurement: %v", err)
	}
	t.Logf("statements=%v folder-reads=%d exempt-cancellations=%d wall=%s",
		result.tracer.statements, result.tracer.folderReads, result.tracer.exemptCancellations, result.wall)
	scanCostCheckWrites(t, "control", result.writes, want)
}

// TestScanCostCounterSeesNestedWritesDB checks the counter against writes hidden
// by SELECT and UPDATE command tags. Setup always closes before the baseline.
func TestScanCostCounterSeesNestedWritesDB(t *testing.T) {
	config := scanCostClone(t)
	t.Run("setup_does_not_leak", func(t *testing.T) {
		scanCostControl(t, config, func(ctx context.Context, pool *pgxpool.Pool) error {
			_, err := scanCostSeedFolder(ctx, pool, "movies")
			return err
		}, func(ctx context.Context, pool *pgxpool.Pool) error {
			_, err := pool.Exec(ctx, "SELECT 1")
			return err
		}, nil)
	})
	t.Run("write_under_select", func(t *testing.T) {
		scanCostControlWriteUnderSelect(t, config)
	})
	t.Run("insert_under_update_with_triggers", func(t *testing.T) {
		scanCostControlInsertUnderUpdate(t, config)
	})
	t.Run("swallowed_statement_error", func(t *testing.T) {
		_, err := scanCostMeasure(t.Context(), config, nil, func(ctx context.Context, pool *pgxpool.Pool) error {
			_, _ = pool.Exec(ctx, "SELECT 1 FROM scan_cost_missing_table")
			return nil
		})
		if err == nil {
			t.Fatal("scan-cost helper error = nil, want swallowed statement error SQLSTATE 42P01")
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "42P01" {
			t.Fatalf("scan-cost helper error = %v, want *pgconn.PgError with SQLSTATE 42P01", err)
		}
	})
}

func scanCostOwnTag(tag pgconn.CommandTag, err error, want string) error {
	if err != nil {
		return err
	}
	if tag.String() != want {
		return fmt.Errorf("scan-cost own command tag = %q, want %q", tag.String(), want)
	}
	return nil
}

func scanCostControlWriteUnderSelect(t *testing.T, config *pgxpool.Config) {
	t.Helper()
	var fileID int64
	scanCostControl(t, config, func(ctx context.Context, pool *pgxpool.Pool) error {
		folderID, err := scanCostSeedFolder(ctx, pool, "movies")
		if err != nil {
			return err
		}
		if err := pool.QueryRow(ctx, `INSERT INTO media_files (media_folder_id, file_path, base_type, file_size)
			VALUES ($1, '/scan-cost/control/movie.mp4', 'movie', 1) RETURNING id`, folderID).Scan(&fileID); err != nil {
			return err
		}
		_, err = pool.Exec(ctx, `INSERT INTO movie_match_queue (media_file_id, media_folder_id, available_at)
			VALUES ($1, $2, NOW() - INTERVAL '1 minute')`, fileID, folderID)
		return err
	}, func(ctx context.Context, pool *pgxpool.Pool) error {
		// Claim form from movie_match_queue_repo.go, eligible only for the seed.
		tag, err := pool.Exec(ctx, `
			WITH candidates AS (
				SELECT q.media_file_id, q.available_at, q.last_attempted_at,
					(q.rerun_requested OR q.lease_forced_rerun) AS rerun_requested
				FROM movie_match_queue q
				JOIN media_files mf ON mf.id = q.media_file_id
				JOIN media_folders folders ON folders.id = mf.media_folder_id
				LEFT JOIN media_items mi ON mi.content_id = mf.content_id
				WHERE q.media_file_id = $1 AND q.state = 'pending' AND q.available_at <= NOW()
				ORDER BY q.available_at ASC, q.last_attempted_at ASC NULLS FIRST, q.media_file_id ASC
				LIMIT 1
				FOR UPDATE OF q SKIP LOCKED
			), updated AS (
				UPDATE movie_match_queue q
				SET last_attempted_at = NOW(), attempt_count = q.attempt_count + 1,
					available_at = NOW() + INTERVAL '1 minute', lease_token = 'scan-cost-control',
					lease_forced_rerun = c.rerun_requested, rerun_requested = false, updated_at = NOW()
				FROM candidates c
				WHERE q.media_file_id = c.media_file_id
				RETURNING q.media_file_id
			)
			SELECT c.media_file_id, c.rerun_requested
			FROM candidates c JOIN updated u ON u.media_file_id = c.media_file_id
			ORDER BY c.available_at ASC, c.last_attempted_at ASC NULLS FIRST, c.media_file_id ASC
		`, fileID)
		return scanCostOwnTag(tag, err, "SELECT 1")
	}, map[string]scanCostTuples{"movie_match_queue": {upd: 1}})
}

func scanCostControlInsertUnderUpdate(t *testing.T, config *pgxpool.Config) {
	t.Helper()
	var folderID int64
	scanCostControl(t, config, func(ctx context.Context, pool *pgxpool.Pool) error {
		var err error
		folderID, err = scanCostSeedFolder(ctx, pool, "tv")
		if err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title)
			VALUES ('scan-cost-series', 'series', 'Scan Cost Series')`); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
			VALUES ('scan-cost-episode', 'scan-cost-series', 1, 1, 'Scan Cost Episode')`); err != nil {
			return err
		}
		_, err = pool.Exec(ctx, `INSERT INTO media_files (media_folder_id, file_path, base_type, file_size, episode_id)
			VALUES ($1, '/scan-cost/control/series/episode.mp4', 'series', 1, 'scan-cost-episode')`, folderID)
		return err
	}, func(ctx context.Context, pool *pgxpool.Pool) error {
		// Copy the scanner's membership restore with an empty file predicate.
		tag, err := pool.Exec(ctx, `
			WITH target_episode AS (
				SELECT DISTINCT mf.episode_id, mf.media_folder_id
				FROM media_files mf JOIN episodes e ON e.content_id = mf.episode_id
				WHERE mf.media_folder_id = $1 AND mf.missing_since IS NULL AND mf.episode_id IS NOT NULL
				  AND NOT EXISTS (
					SELECT 1 FROM episode_libraries el
					WHERE el.episode_id = mf.episode_id AND el.media_folder_id = mf.media_folder_id
				  )
			), candidate AS (
				SELECT target.episode_id, target.media_folder_id, MIN(mf.created_at) AS first_seen_at,
					(array_agg(mf.first_seen_scan_run_id ORDER BY mf.created_at ASC, mf.id ASC))[1] AS first_seen_scan_run_id
				FROM target_episode target JOIN media_files mf
				  ON mf.episode_id = target.episode_id AND mf.media_folder_id = target.media_folder_id
				 AND mf.missing_since IS NULL
				GROUP BY target.episode_id, target.media_folder_id
			), inserted AS (
				INSERT INTO episode_libraries (episode_id, media_folder_id, first_seen_at, first_seen_scan_run_id)
				SELECT episode_id, media_folder_id, first_seen_at, first_seen_scan_run_id FROM candidate
				ON CONFLICT (episode_id, media_folder_id) DO NOTHING
				RETURNING episode_id, first_seen_at
			)
			UPDATE media_items mi
			SET latest_episode_added_at = GREATEST(mi.latest_episode_added_at, sub.latest_added)
			FROM (
				SELECT e.series_id, MAX(i.first_seen_at) AS latest_added
				FROM inserted i JOIN episodes e ON e.content_id = i.episode_id GROUP BY e.series_id
			) sub
			WHERE mi.content_id = sub.series_id AND mi.type = 'series'
		`, folderID)
		return scanCostOwnTag(tag, err, "UPDATE 1")
	}, map[string]scanCostTuples{
		"episode_libraries": {ins: 1},
		"media_items":       {upd: 1},
		// legitimate: membership materialization via migrations/sql/142_episode_catalog_entries.sql:594-597,
		// whose refresh function inserts at migrations/sql/20261008034854_skip_unchanged_episode_catalog_refresh.sql:213.
		"episode_catalog_entries": {ins: 1},
		// legitimate: the statement trigger on episode_libraries queues one added-to-library
		// event for the administrator catalog (migrations/sql/20261027195324_catalog_item_change_events.sql:162-164).
		"catalog_item_change_events": {ins: 1},
	})
}

// scanCostTitle is the provider identity of one recipe movie or show.
type scanCostTitle struct {
	title string
	year  int
	kind  string
	id    string
}

func (title scanCostTitle) ids() map[string]string {
	if title.kind == "series" {
		return map[string]string{"tvdb": title.id}
	}
	return map[string]string{"tmdb": title.id}
}

type scanCostProvider struct {
	titles []scanCostTitle
	calls  atomic.Int64
}

func (provider *scanCostProvider) Slug() string {
	provider.calls.Add(1)
	return "tmdb"
}

func (provider *scanCostProvider) Name() string {
	provider.calls.Add(1)
	return "Scan cost provider"
}

func (provider *scanCostProvider) find(kind string, ids map[string]string) (scanCostTitle, bool) {
	for _, title := range provider.titles {
		if title.kind != kind {
			continue
		}
		for key, id := range title.ids() {
			if ids[key] == id {
				return title, true
			}
		}
	}
	return scanCostTitle{}, false
}

func (provider *scanCostProvider) Search(_ context.Context, query metadata.SearchQuery) ([]metadata.SearchResult, error) {
	provider.calls.Add(1)
	result := func(title scanCostTitle) []metadata.SearchResult {
		return []metadata.SearchResult{{
			Name: title.title, Year: title.year, ProviderIDs: title.ids(), Provider: "tmdb",
		}}
	}
	if len(query.ProviderIDs) > 0 {
		if title, ok := provider.find(query.ContentType, query.ProviderIDs); ok {
			return result(title), nil
		}
		return nil, nil
	}
	for _, title := range provider.titles {
		if title.kind == query.ContentType && title.year == query.Year && strings.EqualFold(title.title, query.Title) {
			return result(title), nil
		}
	}
	return nil, nil
}

func (provider *scanCostProvider) GetMetadata(_ context.Context, req metadata.MetadataRequest) (*metadata.MetadataResult, error) {
	provider.calls.Add(1)
	title, ok := provider.find(req.ContentType, req.ProviderIDs)
	if !ok {
		return &metadata.MetadataResult{}, nil
	}
	return &metadata.MetadataResult{
		HasMetadata: true, Title: title.title, Year: title.year,
		ReleaseDate: fmt.Sprintf("%d-06-01", title.year), ProviderIDs: title.ids(),
	}, nil
}

func (provider *scanCostProvider) GetSeasons(_ context.Context, req metadata.SeasonsRequest) ([]metadata.SeasonResult, error) {
	provider.calls.Add(1)
	if _, ok := provider.find("series", req.ProviderIDs); !ok {
		return nil, nil
	}
	return []metadata.SeasonResult{
		{SeasonNumber: 1, Title: "Season 1"},
		{SeasonNumber: 2, Title: "Season 2"},
	}, nil
}

func (provider *scanCostProvider) GetEpisodes(_ context.Context, req metadata.EpisodesRequest) ([]metadata.EpisodeResult, error) {
	provider.calls.Add(1)
	if _, ok := provider.find("series", req.ProviderIDs); !ok || req.SeasonNumber < 1 || req.SeasonNumber > 2 {
		return nil, nil
	}
	episodes := make([]metadata.EpisodeResult, 0, 4)
	for episode := 1; episode <= 4; episode++ {
		episodes = append(episodes, metadata.EpisodeResult{
			SeasonNumber: req.SeasonNumber, EpisodeNumber: episode, Title: fmt.Sprintf("Episode %d", episode),
		})
	}
	return episodes, nil
}

type scanCostTree struct {
	kind      string
	wantFiles int
	wantItems int
	roots     []string
	files     []string
	titles    []scanCostTitle
	versions  []string
	parts     []string
	rejected  string
	// scope is the selective subtree the scoped no-op pass ingests; scopeFiles
	// is how many recipe files lie under it.
	scope      string
	scopeFiles int
}

func scanCostCode(index int) string {
	// Only these three-letter codes are release tokens in naming's variant
	// and root-inference expressions; skipping them preserves literal titles.
	for candidate, accepted := 0, 0; ; candidate++ {
		code := string([]byte{'A' + byte(candidate/676), 'a' + byte(candidate/26%26), 'a' + byte(candidate%26)})
		switch strings.ToLower(code) {
		case "aac", "dts", "hdr", "sdr", "vff":
			continue
		}
		if accepted == index {
			return code
		}
		accepted++
	}
}

func scanCostWriteMedia(t testing.TB, tree *scanCostTree, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	err = file.Truncate(1<<20 + int64(len(tree.files)))
	if err := errors.Join(err, file.Close()); err != nil {
		t.Fatal(err)
	}
	mtime := time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	tree.files = append(tree.files, path)
}

func scanCostBuildTree(t testing.TB, kind string) *scanCostTree {
	t.Helper()
	base := t.TempDir()
	tree := &scanCostTree{kind: kind, roots: []string{filepath.Join(base, kind+"-a"), filepath.Join(base, kind+"-b")}}
	for _, root := range tree.roots {
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if kind == "movies" {
		tree.wantFiles, tree.wantItems = 42, 40
		scanCostBuildMovies(t, tree)
	} else {
		tree.wantFiles, tree.wantItems = 47, 6
		scanCostBuildSeries(t, tree)
	}
	if tree.scope == "" {
		t.Fatalf("scan-cost %s recipe sets no scoped no-op scope", kind)
	}
	prefix := tree.scope + string(filepath.Separator)
	for _, path := range tree.files {
		if strings.HasPrefix(path, prefix) {
			tree.scopeFiles++
		}
	}
	return tree
}

func scanCostBuildMovies(t testing.TB, tree *scanCostTree) {
	t.Helper()
	for k := range 40 {
		title := scanCostTitle{title: "Cost Movie " + scanCostCode(k), year: 1990 + k%30, kind: "movie", id: strconv.Itoa(100000 + k)}
		if k == 39 {
			title.title, title.year = "Rejected Movie", 2004
		}
		tree.titles = append(tree.titles, title)
		stem := fmt.Sprintf("%s (%d)", title.title, title.year)
		folder := stem
		if k < 33 || k >= 37 {
			folder += " {tmdb-" + title.id + "}"
		}
		dir := filepath.Join(tree.roots[k%2], folder)
		suffixes := []string{""}
		switch k {
		case 37:
			suffixes = []string{" - 1080p", " - 2160p"}
			// The two-version title's folder is the movie recipe's scope.
			tree.scope = dir
		case 38:
			suffixes = []string{" - cd1", " - cd2"}
		}
		for _, suffix := range suffixes {
			path := filepath.Join(dir, stem+suffix+".mp4")
			scanCostWriteMedia(t, tree, path)
			switch k {
			case 37:
				tree.versions = append(tree.versions, path)
			case 38:
				tree.parts = append(tree.parts, path)
			case 39:
				tree.rejected = path
			}
		}
	}
}

func scanCostBuildSeries(t testing.TB, tree *scanCostTree) {
	t.Helper()
	for k := range 6 {
		title := scanCostTitle{title: "Cost Show " + scanCostCode(k), year: 1990 + k%30, kind: "series", id: strconv.Itoa(200000 + k)}
		tree.titles = append(tree.titles, title)
		stem := fmt.Sprintf("%s (%d)", title.title, title.year)
		folder := stem
		if k < 5 {
			folder += " {tvdb-" + title.id + "}"
		}
		for season := 1; season <= 2; season++ {
			seasonDir := filepath.Join(tree.roots[k%2], folder, fmt.Sprintf("Season %02d", season))
			if k == 1 && season == 1 {
				// One tagged show's first season, under the second root, is the
				// series recipe's scope: a season-level subtree.
				tree.scope = seasonDir
			}
			for episode := 1; episode <= 4; episode++ {
				if k == 0 && season == 1 && episode == 2 {
					continue
				}
				suffix := fmt.Sprintf(" - S%02dE%02d", season, episode)
				if k == 0 && season == 1 && episode == 1 {
					suffix += "-E02"
				}
				scanCostWriteMedia(t, tree, filepath.Join(seasonDir, stem+suffix+".mp4"))
			}
		}
	}
}

type scanCostProbe struct {
	path  string
	count string
}

func scanCostFakeProbe(t testing.TB) scanCostProbe {
	t.Helper()
	fixture, err := os.ReadFile("testdata/scan_cost_ffprobe.json")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	probe := scanCostProbe{path: filepath.Join(dir, "ffprobe"), count: filepath.Join(dir, "calls")}
	if err := os.WriteFile(probe.count, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }
	script := "#!/bin/sh\nprintf x >> " + quote(probe.count) + `
for arg do
  case "$arg" in
    *Rejected*) printf '%s\n' 'Invalid data found when processing input' >&2; exit 1 ;;
  esac
done
cat <<'SCAN_COST_FFPROBE'
` + string(fixture) + "\nSCAN_COST_FFPROBE\n"
	// execve fails with ETXTBSY if a concurrent fork inherits the writing fd.
	// Hold the fork lock until the executable is closed, as writeFakeTool does.
	syscall.ForkLock.Lock()
	err = os.WriteFile(probe.path, []byte(script), 0o755)
	syscall.ForkLock.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	return probe
}

func (probe scanCostProbe) calls(t testing.TB) int64 {
	t.Helper()
	info, err := os.Stat(probe.count)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

type scanCostMatcher struct {
	*metadata.MatchWorker
	polls atomic.Int64
}

func (matcher *scanCostMatcher) ProcessBatchByFolderAndPathPrefix(ctx context.Context, folderID int, prefix string, before time.Time) (int, error) {
	processed, err := matcher.MatchWorker.ProcessBatchByFolderAndPathPrefix(
		context.WithValue(ctx, scanCostPhaseKey{}, "drain"), folderID, prefix, before)
	matcher.polls.Add(1)
	return processed, err
}

func (matcher *scanCostMatcher) ProcessAllByFolderAndPathPrefix(ctx context.Context, folderID int, prefix string, before time.Time) (int, error) {
	return matcher.MatchWorker.ProcessAllByFolderAndPathPrefix(
		context.WithValue(ctx, scanCostPhaseKey{}, "match"), folderID, prefix, before)
}

func (matcher *scanCostMatcher) RetryUnmatchedItemsByFolderAndPathPrefix(ctx context.Context, folderID int, prefix string) (int, int, error) {
	return matcher.MatchWorker.RetryUnmatchedItemsByFolderAndPathPrefix(
		context.WithValue(ctx, scanCostPhaseKey{}, "match"), folderID, prefix)
}

type scanCostScanner struct {
	*scanner.Scanner
	matcher *scanCostMatcher
}

func (scan *scanCostScanner) FinalizeVariantsByPathPrefix(ctx context.Context, folder *models.MediaFolder, prefix string) error {
	return scan.Scanner.FinalizeVariantsByPathPrefix(context.WithValue(ctx, scanCostPhaseKey{}, "finalize"), folder, prefix)
}

// ScanFolder and ScanSubtree hold the scan open until the matcher's first poll
// has finished. The executor starts one drainer per match scope before the scan
// and stops them when it returns, so on a fast scan a drainer could otherwise
// stop before its first poll and the drain statement count would follow
// scheduling. With the wait, at least one poll is always counted, the drain
// budget is statements per poll, and the executor joins every drainer before
// it returns.
func (scan *scanCostScanner) ScanFolder(ctx context.Context, folder *models.MediaFolder) (*scanner.ScanResult, error) {
	result, err := scan.Scanner.ScanFolder(ctx, folder)
	if err != nil {
		return result, err
	}
	return result, scan.awaitFirstDrainPoll(ctx)
}

func (scan *scanCostScanner) ScanSubtree(ctx context.Context, folder *models.MediaFolder, subtreePath string) (*scanner.ScanResult, error) {
	result, err := scan.Scanner.ScanSubtree(ctx, folder, subtreePath)
	if err != nil {
		return result, err
	}
	return result, scan.awaitFirstDrainPoll(ctx)
}

func (scan *scanCostScanner) awaitFirstDrainPoll(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, scanCostBarrierTimeout)
	defer cancel()
	ticker := time.NewTicker(scanCostBarrierPoll)
	defer ticker.Stop()
	for scan.matcher.polls.Load() < 1 {
		select {
		case <-ctx.Done():
			return fmt.Errorf("scan-cost first drainer poll: %w", ctx.Err())
		case <-ticker.C:
		}
	}
	return nil
}

type scanCostHarness struct {
	executor *libraryingest.Executor
	matcher  *scanCostMatcher
}

// scanCostNewHarness wires each ingest on its own pool. It omits the
// availability detector, event bus, realtime hub, image cacher, person and
// stale-ID repositories, and plugin resolver (stub providers instead).
func scanCostNewHarness(pool *pgxpool.Pool, probe scanCostProbe, provider *scanCostProvider) scanCostHarness {
	files := scanner.NewFileRepository(pool)
	folders := catalog.NewFolderRepository(pool)
	skipped := metadata.NewSkippedRootRepository(pool)
	service := metadata.NewMetadataService(metadata.NewChainRepository(pool), nil, nil,
		catalog.NewItemRepository(pool), catalog.NewProviderIDRepository(pool),
		catalog.NewEpisodeRepository(pool), catalog.NewSeasonRepository(pool),
		catalog.NewLibraryItemRepository(pool), folders,
		nil, files, skipped, nil, catalog.NewRootClaimRepository(pool))
	service.SetLibraryRootResolver(folders)
	service.SetLocalSidecarStore(metadata.NewLocalSidecarRepository(pool))
	metadata.MatchWithProvidersForTest(service, "en", provider)

	movieQueue := metadata.NewMovieMatchQueueRepository(pool, files)
	seriesQueue := metadata.NewSeriesRootMatchQueueRepository(pool)
	worker := metadata.NewMatchWorker(service, files, 8, 500, 30*time.Second)
	worker.SetMovieFileClaimer(movieQueue)
	worker.SetSeriesRootClaimer(seriesQueue, true)
	matcher := &scanCostMatcher{MatchWorker: worker}
	scan := scanner.NewScanner(files, probe.path, nil, 8, true, 24*time.Hour)
	scan.SetMetadataQueueProducer(metadata.NewMatchQueueCoordinator(movieQueue, seriesQueue))
	scan.SetMovieQueueSyncer(movieQueue)
	scan.SetSeriesQueueSyncer(seriesQueue)
	executor := libraryingest.NewExecutor(&scanCostScanner{Scanner: scan, matcher: matcher}, matcher, folders, skipped, nil, nil)
	executor.SetLocalSidecarChecker(service)
	return scanCostHarness{executor: executor, matcher: matcher}
}

type scanCostPass struct {
	measurement scanCostMeasurement
	result      *libraryingest.Result
	err         error
	polls       int64
	probes      int64
	providers   int64
}

// scanCostIngest measures one ingest of folder: the whole library when scope is
// empty, else the subtree at scope.
func scanCostIngest(t testing.TB, config *pgxpool.Config, setup scanCostOperation, folder **models.MediaFolder,
	probe scanCostProbe, provider *scanCostProvider, scope string,
) scanCostPass {
	t.Helper()
	var pass scanCostPass
	beforeProbes, beforeProviders := probe.calls(t), provider.calls.Load()
	pass.measurement, pass.err = scanCostMeasure(t.Context(), config, setup, func(ctx context.Context, pool *pgxpool.Pool) error {
		harness := scanCostNewHarness(pool, probe, provider)
		var err error
		if scope == "" {
			pass.result, err = harness.executor.IngestFolder(ctx, *folder)
		} else {
			pass.result, err = harness.executor.IngestSubtree(ctx, *folder, scope)
		}
		pass.polls = harness.matcher.polls.Load()
		return err
	})
	pass.probes = probe.calls(t) - beforeProbes
	pass.providers = provider.calls.Load() - beforeProviders
	return pass
}

func scanCostCheckValue(t testing.TB, check string, observed, want int64) {
	t.Helper()
	if observed != want {
		t.Errorf("scan-cost %s: observed %d, want %d", check, observed, want)
	}
}

func scanCostCheckOutcome(t testing.TB, label string, pass scanCostPass, noop bool, files int) {
	t.Helper()
	if pass.err != nil {
		t.Errorf("scan-cost %s measured ingest error: observed %v, want nil", label, pass.err)
	}
	if pass.result == nil || pass.result.ScanResult == nil {
		t.Errorf("scan-cost %s scan result: observed nil, want non-nil", label)
		return
	}
	result := pass.result.ScanResult
	scanCostCheckValue(t, label+" scan errors", int64(result.Errors), 0)
	if noop {
		scanCostCheckValue(t, label+" New", int64(result.New), 0)
		scanCostCheckValue(t, label+" Updated", int64(result.Updated), 0)
		scanCostCheckValue(t, label+" Unchanged", int64(result.Unchanged), int64(files))
		scanCostCheckValue(t, label+" Missing", int64(result.Missing), 0)
	}
}

func scanCostCheckProbeState(t testing.TB, tree *scanCostTree, files []*models.MediaFile) {
	t.Helper()
	byPath := make(map[string]*models.MediaFile, len(files))
	for _, file := range files {
		byPath[file.FilePath] = file
	}
	scanCostCheckValue(t, "pass-one catalog files", int64(len(files)), int64(tree.wantFiles))
	for _, path := range tree.files {
		file := byPath[path]
		if file == nil {
			t.Errorf("scan-cost pass-one file %s: observed absent, want present", path)
			continue
		}
		if path == tree.rejected {
			if file.ProbeFailedAt == nil {
				t.Errorf("scan-cost rejected file %s probe_failed_at: observed nil, want set", path)
			}
			continue
		}
		if file.ProbeUpdatedAt == nil {
			t.Errorf("scan-cost file %s probe_updated_at: observed nil, want set", path)
		}
		if scanner.NeedsCriticalProbeRepair(file) {
			t.Errorf("scan-cost file %s NeedsCriticalProbeRepair: observed true, want false", path)
		}
	}
}

func scanCostCheckMatches(t testing.TB, ctx context.Context, pool *pgxpool.Pool, folderID int, tree *scanCostTree) {
	t.Helper()
	rows, err := pool.Query(ctx, `SELECT mf.file_path, COALESCE(mi.content_id, ''), COALESCE(mi.status, '')
		FROM media_files mf LEFT JOIN episodes e ON e.content_id = mf.episode_id
		LEFT JOIN media_items mi ON mi.content_id = COALESCE(e.series_id, mf.content_id)
		WHERE mf.media_folder_id = $1`, folderID)
	if err != nil {
		t.Errorf("scan-cost pass-one matches: %v", err)
		return
	}
	defer rows.Close()
	items := make(map[string]string)
	statuses := make(map[string]string)
	distinct := make(map[string]struct{})
	for rows.Next() {
		var path, contentID, status string
		if err := rows.Scan(&path, &contentID, &status); err != nil {
			t.Errorf("scan-cost pass-one match row: %v", err)
			return
		}
		items[path], statuses[path] = contentID, status
		if contentID != "" {
			distinct[contentID] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		t.Errorf("scan-cost pass-one match rows: %v", err)
	}
	for _, path := range tree.files {
		if items[path] == "" || statuses[path] != "matched" {
			t.Errorf("scan-cost pass-one match %s: observed item=%q status=%q, want nonempty matched item", path, items[path], statuses[path])
		}
	}
	scanCostCheckValue(t, "pass-one distinct items", int64(len(distinct)), int64(tree.wantItems))
	for _, group := range [][]string{tree.versions, tree.parts} {
		if len(group) == 2 && (items[group[0]] == "" || items[group[0]] != items[group[1]]) {
			t.Errorf("scan-cost pass-one shared item %v: observed %q and %q, want same nonempty item", group, items[group[0]], items[group[1]])
		}
	}
}

func scanCostCheckFirst(t testing.TB, config *pgxpool.Config, folder *models.MediaFolder, tree *scanCostTree, pass scanCostPass) {
	t.Helper()
	scanCostCheckOutcome(t, "pass-one", pass, false, tree.wantFiles)
	scanCostCheckValue(t, "recipe files", int64(len(tree.files)), int64(tree.wantFiles))
	scanCostCheckValue(t, "recipe items", int64(len(tree.titles)), int64(tree.wantItems))
	// Every recipe file is an MP4: a successful probe runs ffprobe twice, once for the
	// streams and once to read the file from five seconds before its end (scanner
	// ProbeFile, #5423), and a rejected file fails on its first run.
	wantProbes := 2 * tree.wantFiles
	if tree.rejected != "" {
		wantProbes--
	}
	scanCostCheckValue(t, "pass-one probes", pass.probes, int64(wantProbes))
	scanCostCheckValue(t, "pass-one media_files inserts", pass.measurement.writes["media_files"].ins, int64(tree.wantFiles))
	pool, err := scanCostOpenPool(t.Context(), config, nil)
	if err != nil {
		t.Errorf("scan-cost pass-one check pool: %v", err)
		return
	}
	defer pool.Close()
	var files []*models.MediaFile
	for _, root := range folder.Paths {
		inRoot, err := scanner.NewFileRepository(pool).GetByFolderAndPathPrefix(t.Context(), folder.ID, root)
		if err != nil {
			t.Errorf("scan-cost pass-one files: %v", err)
			return
		}
		files = append(files, inRoot...)
	}
	scanCostCheckProbeState(t, tree, files)
	scanCostCheckMatches(t, t.Context(), pool, folder.ID, tree)
}

// scanCostBudget is what one no-op pass may cost. Every value is exact, so a pass
// that does less fails too and a cut lowers its budget in the same change, except
// the folder-read bucket, which scanCostCheckNoop bounds because the folder
// watcher adds reads with elapsed time.
type scanCostBudget struct {
	// writes are tuple counts per table. Each line says legitimate: (the pass
	// must do it) or debt: (a rewrite of unchanged data that a later change
	// removes).
	writes map[string]scanCostTuples
	// statements are counts per phase; "other" leaves out the folder reads.
	statements map[string]int64
	// folderReads is the number of synchronous folder reads of the pass; each 1 s
	// watcher tick adds up to two more.
	folderReads int64
}

// scanCostLibraryBudget is the budget of a no-op IngestFolder. Both kinds
// read the database clock once before walking to fence missing-file writes.
func scanCostLibraryBudget(kind string) scanCostBudget {
	if kind == "movies" {
		return scanCostBudget{
			writes: map[string]scanCostTuples{
				// legitimate: 1 last-scanned update.
				"media_folders": {upd: 1},
				// legitimate: one-time cleanup; the next sync deletes the rows of the four untagged titles, whose queued match failed
				// and which the post-scan retry then matched without deleting the row.
				"movie_match_queue": {del: 4},
				// legitimate: sighting writes; last_seen_at is a shown sighting time the admin Skipped Roots list sorts on.
				"skipped_media_roots": {upd: 4},
			},
			// other includes the removed-path sweep: three batches of two statements (folder lock, delete).
			// legitimate: the inventory lock, its held checks before and after the deferred missing
			// pass and its release, which let scoped scans skip sightings while no full scan runs, and
			// the unfinished-departure check before the trash sweep.
			statements:  map[string]int64{"finalize": 4, "match": 12, "other": 99},
			folderReads: 4,
		}
	}
	return scanCostBudget{
		writes: map[string]scanCostTuples{
			// legitimate: 1 last-scanned update.
			"media_folders": {upd: 1},
			// legitimate: one-time cleanup; the next sync deletes the row of the untagged show, whose queued match failed
			// and which the post-scan retry then matched without deleting the row.
			"series_root_match_queue": {del: 1},
			// legitimate: sighting writes; last_seen_at is a shown sighting time the admin Skipped Roots list sorts on.
			"skipped_media_roots": {upd: 1},
		},
		// other includes the removed-path sweep: three batches of two statements (folder lock, delete).
		// legitimate: the inventory lock, its held checks before and after the deferred missing
		// pass and its release, which let scoped scans skip sightings while no full scan runs, and
		// the unfinished-departure check before the trash sweep.
		statements:  map[string]int64{"finalize": 4, "match": 12, "other": 99},
		folderReads: 4,
	}
}

// scanCostScopeBudget is the budget of a no-op IngestSubtree on the recipe's scope.
// No full scan holds the inventory lock, so unchanged files are only checked:
// a sighting is written only while a concurrent full scan could miss them.
// other counts that lock check and the unfinished-departure check before the
// trash sweep.
func scanCostScopeBudget(kind string) scanCostBudget {
	if kind == "movies" {
		// The scope is one title's folder: its group and locations lie inside it.
		return scanCostBudget{
			writes:      map[string]scanCostTuples{},
			statements:  map[string]int64{"finalize": 2, "match": 5, "other": 59},
			folderReads: 4,
		}
	}
	// The scope is one season: its group, locations and root lie above it, so the
	// scan writes none of them, and the ancestor series root's snapshot is not
	// written either: a complete scan writes only the roots at or under its scope.
	return scanCostBudget{
		writes: map[string]scanCostTuples{
			// legitimate: checked_at of the item record whose folder digest the narrower scan keeps
			// (LocalSidecarRepository.AdvanceFolderDigest in internal/metadata/local_sidecar_repo.go); not this arc's to remove.
			"local_sidecar_fingerprints": {upd: 1},
		},
		statements:  map[string]int64{"finalize": 2, "match": 5, "other": 88},
		folderReads: 4,
	}
}

// scanCostCheckNoop pins one no-op pass: outcomes, probes, provider calls,
// per-table tuples and per-phase statements. label names the pass in failures.
func scanCostCheckNoop(t testing.TB, label string, pass scanCostPass, files int, budget scanCostBudget) {
	t.Helper()
	scanCostCheckOutcome(t, label, pass, true, files)
	scanCostCheckValue(t, label+" probes", pass.probes, 0)
	scanCostCheckValue(t, label+" provider calls", pass.providers, 0)
	scanCostCheckWrites(t, label, pass.measurement.writes, budget.writes)
	tracer := pass.measurement.tracer
	if tracer == nil {
		t.Errorf("scan-cost %s tracer: observed nil, want non-nil; wall=%s polls=%d", label, pass.measurement.wall, pass.polls)
		return
	}
	t.Logf("scan-cost %s statements=%v folder-reads=%d wall=%s polls=%d exempt-cancellations=%d",
		label, tracer.statements, tracer.folderReads, pass.measurement.wall, pass.polls, tracer.exemptCancellations)
	for _, phase := range []string{"finalize", "match", "other"} {
		count := tracer.statements[phase]
		if phase == "other" {
			count -= tracer.folderReads
		}
		scanCostCheckValue(t, label+" "+phase+" statements", count, budget.statements[phase])
	}
	// A pass runs below 1 s; the folder-read bucket is bounded, not exact, because
	// each 1 s watcher tick adds up to two reads.
	maxFolderReads := budget.folderReads + 2*int64(pass.measurement.wall/time.Second)
	if tracer.folderReads < budget.folderReads || tracer.folderReads > maxFolderReads {
		t.Errorf("scan-cost %s folder-read bucket: observed %d, want [%d, %d]", label, tracer.folderReads, budget.folderReads, maxFolderReads)
	}
	if pass.polls < 1 {
		t.Errorf("scan-cost %s drain polls: observed %d, want >= 1; drain statements=%d", label, pass.polls, tracer.statements["drain"])
	}
	// Each drain poll issues the same statements, so the drain budget is per poll.
	const statementsPerPoll int64 = 1
	scanCostCheckValue(t, label+" drain statements", tracer.statements["drain"], pass.polls*statementsPerPoll)
}

// scanCostSnapshotTables are the four scanner snapshot tables with the columns
// that name their rows, in primary-key order.
var scanCostSnapshotTables = []struct{ name, order string }{
	{"media_group_locations", "group_key_version, content_group_key, observed_root_path"},
	{"observed_media_locations", "observed_root_path"},
	{"scanned_media_groups", "group_key_version, content_group_key"},
	{"scanned_media_roots", "root_path"},
}

// scanCostRowVersion is one stored row as the heap holds it: where, which
// transaction wrote it, which transaction locked or deleted it, and its content.
type scanCostRowVersion struct {
	ctid, xmin, xmax, body string
}

// changes names what differs between two reads of one row. xmax moves when a
// row is locked, which the tuple counters do not see.
func (row scanCostRowVersion) changes(other scanCostRowVersion) []string {
	var parts []string
	if row.ctid != other.ctid {
		parts = append(parts, "ctid")
	}
	if row.xmin != other.xmin {
		parts = append(parts, "xmin")
	}
	if row.xmax != other.xmax {
		parts = append(parts, "xmax")
	}
	if row.body != other.body {
		parts = append(parts, "row")
	}
	return parts
}

// scanCostSnapshotRows reads every row of folderID in the four snapshot tables,
// with the identity of its heap tuple, on a pool of its own that closes before it
// returns.
func scanCostSnapshotRows(t testing.TB, config *pgxpool.Config, folderID int) map[string][]scanCostRowVersion {
	t.Helper()
	pool, err := scanCostOpenPool(t.Context(), config, nil)
	if err != nil {
		t.Fatalf("scan-cost snapshot read pool: %v", err)
	}
	defer pool.Close()
	rows := make(map[string][]scanCostRowVersion, len(scanCostSnapshotTables))
	for _, table := range scanCostSnapshotTables {
		result, err := pool.Query(t.Context(), `SELECT t.ctid::text, t.xmin::text, t.xmax::text, to_jsonb(t)::text
			FROM `+table.name+` t WHERE t.media_folder_id = $1 ORDER BY `+table.order, folderID)
		if err != nil {
			t.Fatalf("scan-cost snapshot read %s: %v", table.name, err)
		}
		for result.Next() {
			var row scanCostRowVersion
			if err := result.Scan(&row.ctid, &row.xmin, &row.xmax, &row.body); err != nil {
				result.Close()
				t.Fatalf("scan-cost snapshot read %s row: %v", table.name, err)
			}
			rows[table.name] = append(rows[table.name], row)
		}
		result.Close()
		if err := result.Err(); err != nil {
			t.Fatalf("scan-cost snapshot read %s rows: %v", table.name, err)
		}
	}
	return rows
}

// scanCostCheckSnapshotsUntouched fails unless every snapshot row of the folder
// is the same heap tuple after a no-op pass as before it: same place, same
// writer, no lock or delete mark, same content. The tuple counters count only
// inserts, updates and deletes; xmax catches the row lock an equal row would
// take if a write path skipped its equality filter. Each table must hold rows
// before the pass, or the check would pass on an empty fixture.
func scanCostCheckSnapshotsUntouched(t testing.TB, label string, before, after map[string][]scanCostRowVersion) {
	t.Helper()
	for _, table := range scanCostSnapshotTables {
		was, now := before[table.name], after[table.name]
		if len(was) == 0 {
			t.Errorf("scan-cost %s snapshot %s: observed 0 rows before the pass, want rows", label, table.name)
			continue
		}
		if len(was) != len(now) {
			t.Errorf("scan-cost %s snapshot %s: observed %d rows after the pass, want %d", label, table.name, len(now), len(was))
			continue
		}
		changed, first := 0, ""
		for i := range was {
			if parts := was[i].changes(now[i]); len(parts) > 0 {
				if changed == 0 {
					first = fmt.Sprintf("row %d changed [%s] before %+v after %+v", i, strings.Join(parts, " "), was[i], now[i])
				}
				changed++
			}
		}
		if changed > 0 {
			t.Errorf("scan-cost %s snapshot %s: observed %d of %d rows changed, want 0; first: %s", label, table.name, changed, len(was), first)
		}
	}
}

func scanCostGate(t *testing.T, kind string) {
	t.Helper()
	config := scanCostClone(t)
	tree := scanCostBuildTree(t, kind)
	probe := scanCostFakeProbe(t)
	provider := &scanCostProvider{titles: tree.titles}
	var folder *models.MediaFolder
	setup := func(ctx context.Context, pool *pgxpool.Pool) error {
		folderType := "movies"
		if kind == "series" {
			folderType = "tv"
		}
		var err error
		folder, err = catalog.NewFolderRepository(pool).Create(ctx, catalog.CreateFolderInput{
			Name: "Scan cost " + kind, Type: folderType, Paths: tree.roots,
		})
		return err
	}
	first := scanCostIngest(t, config, setup, &folder, probe, provider, "")
	if folder == nil {
		t.Fatalf("scan-cost library setup: observed folder=nil error=%v, want a library with both roots", first.err)
	}
	scanCostCheckFirst(t, config, folder, tree, first)
	if t.Failed() {
		t.FailNow()
	}
	rows := scanCostSnapshotRows(t, config, folder.ID)
	second := scanCostIngest(t, config, nil, &folder, probe, provider, "")
	scanCostCheckNoop(t, "library no-op", second, tree.wantFiles, scanCostLibraryBudget(kind))
	afterLibrary := scanCostSnapshotRows(t, config, folder.ID)
	scanCostCheckSnapshotsUntouched(t, "library no-op", rows, afterLibrary)
	third := scanCostIngest(t, config, nil, &folder, probe, provider, tree.scope)
	scanCostCheckNoop(t, "scoped no-op", third, tree.scopeFiles, scanCostScopeBudget(kind))
	scanCostCheckSnapshotsUntouched(t, "scoped no-op", afterLibrary, scanCostSnapshotRows(t, config, folder.ID))
}

// TestScanCostNoopRescanDB measures a whole-library ingest twice, then a
// selective subtree ingest, on owned movie and series databases. Each no-op
// pass pins outcomes, probes, provider calls, per-table writes, and per-phase
// statements, including concurrent drain polls, and requires every row the
// folder holds in the four scan snapshot tables to be the same heap tuple
// afterwards (same place, writer, lock mark and content), which the tuple
// counters do not show for a row lock. Completed directory scans flush the TV
// queue's quiet window when the matcher supports it; otherwise the series first
// pass waits out the executor's fixed 11 s settle window.
func TestScanCostNoopRescanDB(t *testing.T) {
	t.Run("movies", func(t *testing.T) {
		scanCostGate(t, "movies")
	})
	t.Run("series", func(t *testing.T) {
		scanCostGate(t, "series")
	})
}

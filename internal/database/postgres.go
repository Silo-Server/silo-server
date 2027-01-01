package database

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/database/queryattr"
	"github.com/Silo-Server/silo-server/internal/telemetry"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// jitOff is the jit setting Silo runs with, on its own connections and in the
// tuner's server recommendations.
const jitOff = "off"

const (
	// defaultPoolMaxConnIdleTime closes burst connections promptly once load
	// subsides. pgxpool's default is 30 minutes, which leaves every backend
	// opened during startup or a scan holding private memory while idle, 15 to
	// 35 MB each.
	defaultPoolMaxConnIdleTime = 30 * time.Second
	// defaultPoolHealthCheckPeriod is how often idle connections are checked
	// against defaultPoolMaxConnIdleTime, and must not be shorter than it.
	// The pool hands out the newest idle connection first, but each check puts
	// them back in reverse, so the oldest is used next. With checks more often
	// than the limit, a steady load keeps using two sets of connections in
	// turn and neither reaches the limit.
	defaultPoolHealthCheckPeriod = 30 * time.Second
	// defaultPoolMaxConnLifetime rotates long-lived backends so relcache,
	// catcache, PL/pgSQL trigger plan caches, and glibc arena growth from
	// scans or browsing are reclaimed within ~15 minutes instead of staying
	// pinned for pgxpool's 1-hour default.
	defaultPoolMaxConnLifetime = 15 * time.Minute
	// defaultPoolMaxConnLifetimeJitter spreads lifetime closures so connections
	// opened together do not recycle simultaneously.
	defaultPoolMaxConnLifetimeJitter = 2 * time.Minute
	// defaultPoolStatementCacheCapacity bounds per-connection server-side
	// prepared statements. pgx's default is 512 per connection, which accumulates
	// 15-35 MiB of cached plans per PostgreSQL backend across Silo's schema.
	// Capping at 64 keeps hot queries planned in PostgreSQL without re-parsing
	// on every execution while pgx DEALLOCATEs colder statements.
	defaultPoolStatementCacheCapacity = 64
)

// NewPool creates a new PostgreSQL connection pool using the provided
// DatabaseConfig. It configures the pool with the specified maximum number of
// connections and verifies the connection by issuing a ping.
func NewPool(ctx context.Context, cfg config.DatabaseConfig) (*pgxpool.Pool, error) {
	return NewPoolForRole(ctx, cfg, "application")
}

// NewPoolForRole labels a pool with a bounded operational purpose.
func NewPoolForRole(ctx context.Context, cfg config.DatabaseConfig, role string) (*pgxpool.Pool, error) {
	role = telemetry.Role(role)
	poolCfg, err := parsePoolConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("parsing database URL: %w", err)
	}
	poolCfg.AfterConnect = prepareConnection

	poolCfg.ConnConfig.Tracer = postgresTracer{
		role: role, attribute: queryattr.Initialize(), background: newBackgroundShare(poolCfg.MaxConns),
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("creating connection pool: %w", err)
	}

	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("pinging database: %w", err)
	}

	postgresPools.add(pool, role)
	return pool, nil
}

// parsePoolConfig parses cfg.URL and applies Silo's low-footprint pool defaults
// for settings the connection string (or pg_service.conf) did not explicitly
// choose. pgconn.ParseConfig runs the exact libpq/URL parser pgxpool uses and
// leaves pool and cache parameters intact in RuntimeParams before pgx/pgxpool
// consume them.
func parsePoolConfig(cfg config.DatabaseConfig) (*pgxpool.Config, error) {
	rawCfg, err := pgconn.ParseConfig(cfg.URL)
	if err != nil {
		return nil, err
	}
	poolCfg, err := pgxpool.ParseConfig(cfg.URL)
	if err != nil {
		return nil, err
	}
	if cfg.MaxConnections > 0 {
		poolCfg.MaxConns = int32(min(cfg.MaxConnections, math.MaxInt32))
	}
	if _, ok := rawCfg.RuntimeParams["pool_max_conn_idle_time"]; !ok {
		poolCfg.MaxConnIdleTime = defaultPoolMaxConnIdleTime
	}
	if _, ok := rawCfg.RuntimeParams["pool_health_check_period"]; !ok {
		poolCfg.HealthCheckPeriod = max(defaultPoolHealthCheckPeriod, poolCfg.MaxConnIdleTime)
	}
	if _, ok := rawCfg.RuntimeParams["pool_max_conn_lifetime"]; !ok {
		poolCfg.MaxConnLifetime = defaultPoolMaxConnLifetime
	}
	if _, ok := rawCfg.RuntimeParams["pool_max_conn_lifetime_jitter"]; !ok {
		poolCfg.MaxConnLifetimeJitter = defaultPoolMaxConnLifetimeJitter
	}
	if _, ok := rawCfg.RuntimeParams["statement_cache_capacity"]; !ok {
		poolCfg.ConnConfig.StatementCacheCapacity = defaultPoolStatementCacheCapacity
	}
	return poolCfg, nil
}

// prepareConnection sets up each new pool connection.
func prepareConnection(ctx context.Context, conn *pgx.Conn) error {
	if err := disableUnconfiguredJIT(ctx, conn); err != nil {
		return err
	}
	return registerVectorTypes(ctx, conn)
}

// disableUnconfiguredJIT turns JIT off for the session unless something
// already chose it: the server configuration, ALTER DATABASE or ROLE, or
// DATABASE_URL, directly or through options. Silo's queries are short reads the
// planner often prices past jit_above_cost, and compiling them then takes
// longer than running them.
func disableUnconfiguredJIT(ctx context.Context, conn *pgx.Conn) error {
	if _, err := conn.Exec(ctx,
		`SELECT set_config('jit', $1, false) FROM pg_settings WHERE name = 'jit' AND source = 'default'`,
		jitOff,
	); err != nil {
		return fmt.Errorf("disabling JIT: %w", err)
	}
	return nil
}

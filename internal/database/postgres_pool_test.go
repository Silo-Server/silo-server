package database

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/config"
)

func TestParsePoolConfigDefaultsAndOverrides(t *testing.T) {
	t.Run("applies low-footprint defaults when URL omits them", func(t *testing.T) {
		cfg, err := parsePoolConfig(config.DatabaseConfig{
			URL:            "postgres://silo:pw@localhost:5432/silo?sslmode=disable",
			MaxConnections: 20,
		})
		if err != nil {
			t.Fatal(err)
		}
		if cfg.MaxConns != 20 {
			t.Fatalf("MaxConns = %d, want 20", cfg.MaxConns)
		}
		if cfg.MaxConnIdleTime != defaultPoolMaxConnIdleTime {
			t.Fatalf("MaxConnIdleTime = %v, want %v", cfg.MaxConnIdleTime, defaultPoolMaxConnIdleTime)
		}
		if cfg.HealthCheckPeriod != defaultPoolHealthCheckPeriod {
			t.Fatalf("HealthCheckPeriod = %v, want %v", cfg.HealthCheckPeriod, defaultPoolHealthCheckPeriod)
		}
		if cfg.ConnConfig.DefaultQueryExecMode != pgx.QueryExecModeCacheStatement {
			t.Fatalf("DefaultQueryExecMode = %v, want %v", cfg.ConnConfig.DefaultQueryExecMode, pgx.QueryExecModeCacheStatement)
		}
		if cfg.ConnConfig.StatementCacheCapacity != defaultPoolStatementCacheCapacity {
			t.Fatalf("StatementCacheCapacity = %d, want %d", cfg.ConnConfig.StatementCacheCapacity, defaultPoolStatementCacheCapacity)
		}
	})

	t.Run("honors explicit URL overrides", func(t *testing.T) {
		cfg, err := parsePoolConfig(config.DatabaseConfig{
			URL: "postgres://silo:pw@localhost:5432/silo?sslmode=disable&pool_max_conn_idle_time=15m&pool_health_check_period=2m&statement_cache_capacity=256&default_query_exec_mode=cache_describe",
		})
		if err != nil {
			t.Fatal(err)
		}
		if cfg.MaxConnIdleTime != 15*time.Minute {
			t.Fatalf("MaxConnIdleTime = %v, want 15m", cfg.MaxConnIdleTime)
		}
		if cfg.HealthCheckPeriod != 2*time.Minute {
			t.Fatalf("HealthCheckPeriod = %v, want 2m", cfg.HealthCheckPeriod)
		}
		if cfg.ConnConfig.StatementCacheCapacity != 256 {
			t.Fatalf("StatementCacheCapacity = %d, want 256", cfg.ConnConfig.StatementCacheCapacity)
		}
		if cfg.ConnConfig.DefaultQueryExecMode != pgx.QueryExecModeCacheDescribe {
			t.Fatalf("DefaultQueryExecMode = %v, want %v", cfg.ConnConfig.DefaultQueryExecMode, pgx.QueryExecModeCacheDescribe)
		}
	})

	t.Run("honors keyword-value overrides including spaces and zero cache", func(t *testing.T) {
		cfg, err := parsePoolConfig(config.DatabaseConfig{
			URL: "host=localhost dbname=silo pool_max_conn_idle_time = 5m statement_cache_capacity = 0 default_query_exec_mode=simple_protocol",
		})
		if err != nil {
			t.Fatal(err)
		}
		if cfg.MaxConnIdleTime != 5*time.Minute {
			t.Fatalf("MaxConnIdleTime = %v, want 5m", cfg.MaxConnIdleTime)
		}
		if cfg.ConnConfig.StatementCacheCapacity != 0 {
			t.Fatalf("StatementCacheCapacity = %d, want 0", cfg.ConnConfig.StatementCacheCapacity)
		}
		if cfg.ConnConfig.DefaultQueryExecMode != pgx.QueryExecModeSimpleProtocol {
			t.Fatalf("DefaultQueryExecMode = %v, want %v", cfg.ConnConfig.DefaultQueryExecMode, pgx.QueryExecModeSimpleProtocol)
		}
	})

	t.Run("does not treat option-like password text as an explicit override", func(t *testing.T) {
		cfg, err := parsePoolConfig(config.DatabaseConfig{
			URL: "postgres://silo:pw&pool_max_conn_idle_time=1m@localhost:5432/silo?sslmode=disable",
		})
		if err != nil {
			t.Fatal(err)
		}
		if cfg.MaxConnIdleTime != defaultPoolMaxConnIdleTime {
			t.Fatalf("MaxConnIdleTime = %v, want %v", cfg.MaxConnIdleTime, defaultPoolMaxConnIdleTime)
		}
		if cfg.ConnConfig.StatementCacheCapacity != defaultPoolStatementCacheCapacity {
			t.Fatalf("StatementCacheCapacity = %d, want %d", cfg.ConnConfig.StatementCacheCapacity, defaultPoolStatementCacheCapacity)
		}
	})
}

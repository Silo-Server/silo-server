package database

import (
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
)

func TestParsePoolConfigHealthCheckInvariant(t *testing.T) {
	poolCfg, err := parsePoolConfig(config.DatabaseConfig{
		URL:            "postgres://silo:secret@127.0.0.1:5432/silo",
		MaxConnections: 20,
	})
	if err != nil {
		t.Fatalf("parsePoolConfig: %v", err)
	}
	if poolCfg.HealthCheckPeriod < poolCfg.MaxConnIdleTime {
		t.Errorf("HealthCheckPeriod (%s) < MaxConnIdleTime (%s): violates idle-close invariant",
			poolCfg.HealthCheckPeriod, poolCfg.MaxConnIdleTime)
	}

	// When a URL sets only pool_max_conn_idle_time above the default health
	// check period, HealthCheckPeriod must still stay >= MaxConnIdleTime.
	customIdle, err := parsePoolConfig(config.DatabaseConfig{
		URL: "postgres://silo:secret@127.0.0.1:5432/silo?pool_max_conn_idle_time=2m",
	})
	if err != nil {
		t.Fatalf("parsePoolConfig(custom idle): %v", err)
	}
	if customIdle.HealthCheckPeriod < customIdle.MaxConnIdleTime {
		t.Errorf("custom idle HealthCheckPeriod (%s) < MaxConnIdleTime (%s)",
			customIdle.HealthCheckPeriod, customIdle.MaxConnIdleTime)
	}
}

func TestParsePoolConfigRespectsURLOverrides(t *testing.T) {
	poolCfg, err := parsePoolConfig(config.DatabaseConfig{
		URL: "postgres://silo:secret@127.0.0.1:5432/silo?" +
			"pool_max_conn_idle_time=2m&" +
			"pool_health_check_period=3m&" +
			"pool_max_conn_lifetime=45m&" +
			"pool_max_conn_lifetime_jitter=5m&" +
			"statement_cache_capacity=128",
	})
	if err != nil {
		t.Fatalf("parsePoolConfig: %v", err)
	}
	if poolCfg.MaxConnIdleTime != 2*time.Minute {
		t.Errorf("MaxConnIdleTime = %s, want 2m", poolCfg.MaxConnIdleTime)
	}
	if poolCfg.HealthCheckPeriod != 3*time.Minute {
		t.Errorf("HealthCheckPeriod = %s, want 3m", poolCfg.HealthCheckPeriod)
	}
	if poolCfg.MaxConnLifetime != 45*time.Minute {
		t.Errorf("MaxConnLifetime = %s, want 45m", poolCfg.MaxConnLifetime)
	}
	if poolCfg.MaxConnLifetimeJitter != 5*time.Minute {
		t.Errorf("MaxConnLifetimeJitter = %s, want 5m", poolCfg.MaxConnLifetimeJitter)
	}
	if poolCfg.ConnConfig.StatementCacheCapacity != 128 {
		t.Errorf("StatementCacheCapacity = %d, want 128", poolCfg.ConnConfig.StatementCacheCapacity)
	}
}

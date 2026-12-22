package database

import (
	"context"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// recommendPostgresOLTPCases are the hosts TestRecommendPostgresOLTPSettings
// sizes.
var recommendPostgresOLTPCases = []struct {
	name           string
	memoryBudget   int64
	memoryExplicit bool
	cpus           int
	detectedCPUs   int
	want           map[string]string
}{
	{
		name:         "mid-sized host reaches the detected ceilings",
		memoryBudget: 16 * sizeGB,
		cpus:         8,
		want: map[string]string{
			"max_connections":                  "100",
			"shared_buffers":                   "256MB",
			"effective_cache_size":             "12GB",
			"maintenance_work_mem":             "256MB",
			"autovacuum_work_mem":              "64MB",
			"wal_buffers":                      "7864kB",
			"min_wal_size":                     "256MB",
			"max_wal_size":                     "2GB",
			"random_page_cost":                 "1.1",
			"effective_io_concurrency":         "1000",
			"work_mem":                         "16MB",
			"huge_pages":                       "off",
			"jit":                              "off",
			"wal_compression":                  "lz4",
			"max_worker_processes":             "8",
			"max_parallel_workers_per_gather":  "4",
			"max_parallel_workers":             "8",
			"max_parallel_maintenance_workers": "4",
		},
	},
	{
		name:         "small host stays under the ceilings",
		memoryBudget: 1 * sizeGB,
		cpus:         4,
		want: map[string]string{
			"shared_buffers":       "256MB",
			"effective_cache_size": "768MB",
			"maintenance_work_mem": "64MB",
			"autovacuum_work_mem":  "64MB",
			"work_mem":             "4MB",
			"wal_buffers":          "7864kB",
			"min_wal_size":         "256MB",
			"max_wal_size":         "2GB",
			"huge_pages":           "off",
		},
	},
	{
		name:         "large host with an explicit CPU count",
		memoryBudget: 48 * sizeGB,
		cpus:         64,
		want: map[string]string{
			"shared_buffers":         "256MB",
			"effective_cache_size":   "36GB",
			"maintenance_work_mem":   "256MB",
			"autovacuum_work_mem":    "64MB",
			"work_mem":               "16MB",
			"huge_pages":             "off",
			"max_worker_processes":   "64",
			"max_parallel_workers":   "64",
			"autovacuum_max_workers": "5",
			"io_workers":             "16",
		},
	},
	{
		// POSTGRES_TUNE_MEMORY is the way above the detected ceilings.
		name:           "explicit memory budget is not bounded",
		memoryBudget:   32 * sizeGB,
		memoryExplicit: true,
		cpus:           8,
		want: map[string]string{
			"shared_buffers":       "8GB",
			"effective_cache_size": "24GB",
			"maintenance_work_mem": "2GB",
			"autovacuum_work_mem":  "64MB",
			"work_mem":             "77672kB",
			"min_wal_size":         "2GB",
			"max_wal_size":         "8GB",
			"huge_pages":           "try",
		},
	},
	{
		// A small explicit POSTGRES_TUNE_MEMORY keeps compact WAL sizing
		// rather than jumping to the 2GB-8GB tier.
		name:           "small explicit memory budget keeps compact WAL sizing",
		memoryBudget:   1 * sizeGB,
		memoryExplicit: true,
		cpus:           4,
		want: map[string]string{
			"shared_buffers":       "256MB",
			"maintenance_work_mem": "64MB",
			"min_wal_size":         "256MB",
			"max_wal_size":         "2GB",
		},
	},
	{
		// Between the detected ceiling on shared_buffers and the 512MB above
		// which WAL grows.
		name:           "explicit memory budget above the detected ceiling keeps compact WAL sizing",
		memoryBudget:   1536 * sizeMB,
		memoryExplicit: true,
		cpus:           4,
		want: map[string]string{
			"shared_buffers": "384MB",
			"min_wal_size":   "256MB",
			"max_wal_size":   "2GB",
		},
	},
	{
		// Workers follow the bounded count; work_mem keeps the detected
		// one so bounding CPUs does not raise it.
		name:         "detected CPU count was bounded",
		memoryBudget: 16 * sizeGB,
		cpus:         8,
		detectedCPUs: 224,
		want: map[string]string{
			"max_worker_processes": "8",
			"max_parallel_workers": "8",
			"work_mem":             "12945kB",
		},
	},
}

func TestRecommendPostgresOLTPSettings(t *testing.T) {
	for _, tc := range recommendPostgresOLTPCases {
		t.Run(tc.name, func(t *testing.T) {
			opts := PostgresTuneOptions{
				Enabled:           true,
				Profile:           postgresTuneProfileOLTP,
				MemoryBudgetBytes: tc.memoryBudget,
				MemoryExplicit:    tc.memoryExplicit,
				CPUs:              tc.cpus,
				DetectedCPUs:      tc.detectedCPUs,
				Connections:       100,
				Storage:           postgresTuneStorageNVMe,
				DBSize:            postgresTuneDBSizeMidRAM,
				OSType:            "linux",
			}
			got := make(map[string]string)
			for _, s := range RecommendPostgresOLTPSettings(opts, 18) {
				got[s.Name] = s.Value
			}
			for k, want := range tc.want {
				if got[k] != want {
					t.Errorf("%s = %q, want %q", k, got[k], want)
				}
			}
		})
	}
}

func TestDetectedPostgresTuneCPUsBoundsHighCoreHosts(t *testing.T) {
	if got := detectedPostgresTuneCPUs(8); got != 8 {
		t.Fatalf("detectedPostgresTuneCPUs(8) = %d, want 8", got)
	}
	if got := detectedPostgresTuneCPUs(9); got != 8 {
		t.Fatalf("detectedPostgresTuneCPUs(9) = %d, want 8", got)
	}
	if got := detectedPostgresTuneCPUs(32); got != 8 {
		t.Fatalf("detectedPostgresTuneCPUs(32) = %d, want 8", got)
	}
}

func TestLoadPostgresTuneOptionsUsesApplicationPoolForHighConnectionCounts(t *testing.T) {
	t.Setenv("POSTGRES_TUNE", "oltp")
	t.Setenv("POSTGRES_TUNE_MEMORY", "8GB")
	t.Setenv("POSTGRES_TUNE_CPUS", "4")

	opts, err := LoadPostgresTuneOptionsFromEnv(120)
	if err != nil {
		t.Fatal(err)
	}
	if opts.Connections != 140 {
		t.Fatalf("Connections = %d, want 140", opts.Connections)
	}
}

func TestLoadPostgresTuneOptionsFloorsExplicitConnectionsAtApplicationPoolHeadroom(t *testing.T) {
	t.Setenv("POSTGRES_TUNE", "oltp")
	t.Setenv("POSTGRES_TUNE_MEMORY", "8GB")
	t.Setenv("POSTGRES_TUNE_CPUS", "4")
	t.Setenv("POSTGRES_TUNE_CONNECTIONS", "80")

	opts, err := LoadPostgresTuneOptionsFromEnv(90)
	if err != nil {
		t.Fatal(err)
	}
	if opts.Connections != 110 {
		t.Fatalf("Connections = %d, want 110", opts.Connections)
	}
}

func TestParsePostgresTuneByteSizeRequiresUnit(t *testing.T) {
	if _, err := parsePostgresTuneByteSize("16"); err == nil {
		t.Fatal("expected bare memory value to be rejected")
	}
}

// postgresStartupTuneSetting mirrors which tuned settings PostgreSQL reads
// only at start. A new major version can move a setting either way: a
// reloadable one in the startup file is wasted, and a restart-only one left
// out brings back the restart a new cluster needs.
func TestPostgresStartupSettingsMatchServerPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	major, err := postgresMajorVersion(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}

	// Enough memory and CPUs that every tuned setting is recommended.
	opts := PostgresTuneOptions{
		Enabled:           true,
		MemoryBudgetBytes: 64 * sizeGB,
		CPUs:              32,
		Connections:       100,
		Storage:           postgresTuneStorageSSD,
		DBSize:            postgresTuneDBSizeMidRAM,
		OSType:            "linux",
		IOMethod:          "worker",
	}
	for _, setting := range RecommendPostgresOLTPSettings(opts, major) {
		atStart, err := postgresSettingRequiresRestart(ctx, pool, setting.Name)
		if err != nil {
			t.Fatalf("%s: %v", setting.Name, err)
		}
		startup := postgresStartupTuneSetting(setting.Name, major)
		leftOut := setting.Name == "max_connections" || setting.Name == "io_method"
		if startup && !atStart {
			t.Errorf("%s is reloadable on PostgreSQL %d; drop it from the startup settings", setting.Name, major)
		}
		if atStart && !startup && !leftOut {
			t.Errorf("%s needs a restart on PostgreSQL %d; add it to the startup settings", setting.Name, major)
		}
	}
}

// ALTER SYSTEM writes postgresql.auto.conf for the whole cluster but changes
// nothing until a reload or restart, which this test never does. It restores
// the file's max_worker_processes entry when it finishes.
func TestPostgresSettingsPendingRestartPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	const name = "max_worker_processes"
	var running int
	var source string
	if err := pool.QueryRow(ctx, "SELECT setting::int, source FROM pg_settings WHERE name = $1", name).Scan(&running, &source); err != nil {
		t.Fatal(err)
	}
	if source != "default" {
		t.Skipf("%s runs from %s; the test needs its built-in default", name, source)
	}
	var saved *string
	if err := pool.QueryRow(ctx, `SELECT (SELECT setting FROM pg_file_settings
WHERE name = $1 AND sourcefile LIKE '%postgresql.auto.conf' ORDER BY seqno DESC LIMIT 1)`, name).Scan(&saved); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		statement := "ALTER SYSTEM RESET " + name
		if saved != nil {
			statement = "ALTER SYSTEM SET " + name + " = " + quotePostgresLiteral(*saved)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := pool.Exec(ctx, statement); err != nil {
			t.Error(err)
		}
	})

	names := []string{name, "max_connections"}
	for _, tt := range []struct {
		name, statement string
		want            []string
	}{
		{name: "set to the running value", statement: "ALTER SYSTEM SET " + name + " = " + strconv.Itoa(running)},
		{name: "set to another value", statement: "ALTER SYSTEM SET " + name + " = " + strconv.Itoa(running+1), want: []string{name}},
		{name: "reset while running on the default", statement: "ALTER SYSTEM RESET " + name},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := pool.Exec(ctx, tt.statement); err != nil {
				t.Fatal(err)
			}
			got, err := postgresSettingsPendingRestart(ctx, pool, names)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("pending = %v, want %v", got, tt.want)
			}
		})
	}
}

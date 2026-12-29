package scanbench

import (
	"maps"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/migrations"
)

func TestVerdict(t *testing.T) {
	timed, counted := passMetric{noisy: true}, passMetric{}
	for _, tc := range []struct {
		name       string
		metric     passMetric
		base, head spread
		runs       int
		want       string
	}{
		{"equal counts", counted, spread{5, 5, 5}, spread{5, 5, 5}, 1, "same"},
		{"a count wobbles", counted, spread{4874, 4874, 4874}, spread{4882, 4882, 4882}, 1, "under 1%"},
		{"a count moves a little once", counted, spread{100, 100, 100}, spread{97, 97, 97}, 1, "apart, too few runs"},
		{"a count halves in one run", counted, spread{100, 100, 100}, spread{50, 50, 50}, 1, "**better**"},
		{"times overlap", timed, spread{90, 100, 110}, spread{80, 85, 95}, 5, "within the spread"},
		{"three separate times", timed, spread{90, 100, 110}, spread{50, 55, 60}, 3, "apart, too few runs"},
		{"five separate times", timed, spread{90, 100, 110}, spread{50, 55, 60}, 5, "**better**"},
		{"five slower times", timed, spread{50, 55, 60}, spread{90, 100, 110}, 5, "**worse**"},
		{"work that was not there before", counted, spread{}, spread{7, 7, 7}, 1, "**worse**"},
	} {
		if got := verdict(tc.metric, tc.base, tc.head, tc.runs); got != tc.want {
			t.Errorf("%s: verdict = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestUnevenRounds(t *testing.T) {
	run := func(load float64) *Report {
		return &Report{Pipeline: &PipelineReport{Scenarios: []PipelineScenarioResult{
			{Name: "movies_noop", Cost: &PassCost{LoadBefore: load, LoadAfter: load}}}}}
	}
	r := &ABResult{Base: []*Report{run(20), run(1), run(90)}, Head: []*Report{run(24), run(3), run(30)}}
	if got := r.unevenRounds("movies_noop"); len(got) != 1 || got[0] != "round 3 (90 and 30)" {
		t.Errorf("uneven rounds = %q, want only round 3", got)
	}
}

func TestParseCounters(t *testing.T) {
	for _, tc := range []struct{ name, tail string }{
		{"storage.bt, cut off at both ends", "ens: 7\n@opens: 8\n@reads: 1\n\n@opens: 9\n@reads: 4\n@ope"},
		{"JSON from another program", "{\"opens\":8,\"reads\":1}\n{\"opens\":9,\"reads\":4}\n{\"ope"},
	} {
		got, err := parseCounters(tc.tail)
		if err != nil || !maps.Equal(got, map[string]int64{"opens": 9, "reads": 4}) {
			t.Errorf("%s: counters = %v, %v, want the newest complete ones", tc.name, got, err)
		}
	}
	if got, err := parseCounters("@ope"); err == nil {
		t.Errorf("a file without a complete line gave %v", got)
	}
}

// The template of the wrong server would be prepared if one of these forms were
// missed, because the runs themselves accept all of them.
func TestForwardedFlag(t *testing.T) {
	const dsn = "postgres://bench@127.0.0.1/bench?sslmode=disable"
	for _, args := range [][]string{{"-db", dsn}, {"--db", dsn}, {"-db=" + dsn}, {"-db", "other", "--db=" + dsn, "-seed", "1"}} {
		if got, _ := forwardedFlag(args, "db"); got != dsn {
			t.Errorf("%q: got %q", args, got)
		}
	}
	if got, found := forwardedFlag([]string{"-from-db", "catalog", "-label"}, "db"); found {
		t.Errorf("found %q without -db", got)
	}
}

// The server's pool would work on the operator's own database, while the
// harness measures the one it created.
func TestWithDatabase(t *testing.T) {
	for _, dsn := range []string{
		"postgres://bench@127.0.0.1/mine?sslmode=disable",
		"postgres://bench@127.0.0.1/?dbname=mine&sslmode=disable",
		"postgres://bench@127.0.0.1/?database=mine&sslmode=disable",
		"host=127.0.0.1 user=bench dbname=mine sslmode=disable",
	} {
		cfg, err := pgx.ParseConfig(withDatabase(dsn, "scanbench_1"))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Database != "scanbench_1" || cfg.User != "bench" || cfg.TLSConfig != nil {
			t.Errorf("%s: database %q, user %q, TLS %v", dsn, cfg.Database, cfg.User, cfg.TLSConfig != nil)
		}
	}
}

// Two builds share one database for the migrations both name. One that isn't
// named would be missing from the build that adds it.
func TestBuildInfoNamesEveryMigration(t *testing.T) {
	info, err := ReadBuildInfo()
	if err != nil {
		t.Fatal(err)
	}
	versions, err := database.MigrationVersions(migrations.FS, migrationsDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Migrations) != len(versions) {
		t.Errorf("named %d of %d migrations", len(info.Migrations), len(versions))
	}
}

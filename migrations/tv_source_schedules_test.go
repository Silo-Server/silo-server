package migrations

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/taskmanager"
	"github.com/Silo-Server/silo-server/internal/taskmanager/repository"
)

// The schedule a server saved for the two TV refresh tasks moves to every
// minute only where it is still the one it saved: one an administrator
// changed, or made the same again, stays. Every schedule is saved as the
// server saves it.
func TestTVSourceSchedulesMoveOnlyFromTheOldDefaultPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("tv_schedules_test_%d", time.Now().UnixNano())
	config.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE SCHEMA " + schema)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	exec(`CREATE TABLE task_triggers (LIKE public.task_triggers INCLUDING ALL);
CREATE TABLE task_schedules (LIKE public.task_schedules INCLUDING ALL);
CREATE TABLE tv_epg_sources (id text PRIMARY KEY);`)
	const name = "20261222000338_retry_tv_sources_soon_and_read_guides_early_once"
	up, down := adminMigrationSQL(t, name, schema, false), adminMigrationSQL(t, name, schema, true)

	every := func(d time.Duration, more ...taskmanager.TriggerConfig) []taskmanager.TriggerConfig {
		return append([]taskmanager.TriggerConfig{{Type: taskmanager.TriggerTypeStartup}, {Type: taskmanager.TriggerTypeInterval, IntervalMs: d.Milliseconds()}}, more...)
	}
	old := every(15 * time.Minute)
	repo := repository.NewPgTriggerRepository(pool)
	interval := func(task string) time.Duration {
		t.Helper()
		triggers, err := repo.GetTriggers(ctx, task)
		if err != nil {
			t.Fatal(err)
		}
		for _, trigger := range triggers {
			if trigger.Type == taskmanager.TriggerTypeInterval {
				return time.Duration(trigger.IntervalMs) * time.Millisecond
			}
		}
		return 0
	}
	for _, c := range []struct {
		name  string
		edits [][]taskmanager.TriggerConfig // an administrator's, one after another
		want  time.Duration
	}{
		{"as the server saved it", nil, time.Minute},
		{"another interval", [][]taskmanager.TriggerConfig{every(time.Hour)}, time.Hour},
		{"edited and put back", [][]taskmanager.TriggerConfig{every(time.Hour), old}, 15 * time.Minute},
		{"saved as it was", [][]taskmanager.TriggerConfig{old}, 15 * time.Minute},
		{"not at startup", [][]taskmanager.TriggerConfig{old[1:]}, 15 * time.Minute},
		{"with a daily run beside it", [][]taskmanager.TriggerConfig{every(15*time.Minute, taskmanager.TriggerConfig{Type: taskmanager.TriggerTypeDaily, TimeOfDay: "04:00"})}, 15 * time.Minute},
	} {
		exec(`DELETE FROM task_triggers; DELETE FROM task_schedules;`)
		for _, task := range []string{"refresh_tv_guide_sources", "refresh_tv_live_sources", "sync_libraries"} {
			if _, err := repo.GetOrCreateTriggers(ctx, task, old); err != nil {
				t.Fatal(err)
			}
		}
		for _, edit := range c.edits {
			if err := repo.SetTriggers(ctx, "refresh_tv_guide_sources", edit); err != nil {
				t.Fatal(err)
			}
		}
		exec(up)
		got, live, other := interval("refresh_tv_guide_sources"), interval("refresh_tv_live_sources"), interval("sync_libraries")
		if got != c.want || live != time.Minute || other != 15*time.Minute {
			t.Errorf("%s: every %v, the untouched task every %v, one of another kind every %v; want %v, 1m and 15m", c.name, got, live, other, c.want)
		}
		exec(down)
		if got := interval("refresh_tv_live_sources"); got != 15*time.Minute {
			t.Errorf("%s: the untouched task is back at every %v; want 15m", c.name, got)
		}
	}
}

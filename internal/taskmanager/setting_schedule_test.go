package taskmanager_test

import (
	"context"
	"log/slog"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/taskmanager"
	taskdefs "github.com/Silo-Server/silo-server/internal/taskmanager/tasks"
)

// revisionedStore counts revisions as Postgres does: a task's first start leaves
// revision 2, and an administrator's save leaves at least 3.
type revisionedStore struct {
	scheduleStore
	revision int64
}

func (s *revisionedStore) GetOrCreateTriggers(ctx context.Context, key string, defaults []taskmanager.TriggerConfig) ([]taskmanager.TriggerConfig, error) {
	if s.revision == 0 {
		s.revision = 2
		return defaults, s.scheduleStore.SetTriggers(ctx, key, defaults)
	}
	return s.GetTriggers(ctx, key)
}

func (s *revisionedStore) SetTriggers(ctx context.Context, key string, configs []taskmanager.TriggerConfig) error {
	s.revision = max(s.revision+1, 3)
	return s.scheduleStore.SetTriggers(ctx, key, configs)
}

func (s *revisionedStore) GetSchedule(ctx context.Context, key string) (taskmanager.Schedule, error) {
	configs, err := s.GetTriggers(ctx, key)
	return taskmanager.Schedule{Revision: s.revision, Triggers: configs}, err
}

func (s *revisionedStore) ReplaceSchedule(ctx context.Context, key string, expected int64, configs []taskmanager.TriggerConfig) (taskmanager.Schedule, error) {
	if expected != s.revision {
		return taskmanager.Schedule{}, &taskmanager.ScheduleConflict{Actual: s.revision}
	}
	err := s.SetTriggers(ctx, key, configs)
	return taskmanager.Schedule{Revision: s.revision, Triggers: configs}, err
}

type cleanupSettings map[string]string

func (s cleanupSettings) Get(_ context.Context, key string) (string, error) { return s[key], nil }
func (s cleanupSettings) Set(_ context.Context, key, value string) error {
	s[key] = value
	return nil
}

func startupEvery(minutes int64) []taskmanager.TriggerConfig {
	return []taskmanager.TriggerConfig{
		{Type: taskmanager.TriggerTypeStartup},
		{Type: taskmanager.TriggerTypeInterval, IntervalMs: minutes * time.Minute.Milliseconds()},
	}
}

// The cleanup tasks run on their interval setting as it was when the server
// started, unless an administrator saved a schedule.
func TestCleanupTasksFollowIntervalSettingAtRestart(t *testing.T) {
	limited := startupEvery(15)
	limited[1].MaxRuntimeMs = 60000
	const longest = int64(math.MaxInt64 / time.Minute)
	for _, task := range []struct {
		setting string
		longest int64
		build   func(cleanupSettings) taskmanager.Task
	}{
		{"opslog.cleanup_interval_minutes", longest, func(s cleanupSettings) taskmanager.Task {
			return taskdefs.NewOperationalLogCleanupTask(nil, s, nil)
		}},
		{"diagnostics.cleanup_interval_minutes", 7 * 24 * 60, func(s cleanupSettings) taskmanager.Task {
			return taskdefs.NewClientDiagnosticsCleanupTask(nil, s, nil)
		}},
	} {
		start := func(t *testing.T, store *revisionedStore, settings cleanupSettings, want []taskmanager.TriggerConfig) (*taskmanager.TaskManager, string) {
			t.Helper()
			m := taskmanager.New(store, scheduleHistory{}, func(c taskmanager.TriggerConfig) taskmanager.Trigger {
				return scheduleTrigger{config: c}
			}, slog.New(slog.DiscardHandler))
			built := task.build(settings)
			m.Register(built)
			m.Start(t.Context())
			t.Cleanup(m.Stop)
			requireSchedule(t, m, built.Key(), want)
			return m, built.Key()
		}
		key := task.build(nil).Key()

		for _, tc := range []struct {
			name     string
			revision int64
			saved    []taskmanager.TriggerConfig
			setting  string
			want     []taskmanager.TriggerConfig
		}{
			{"generated", 2, startupEvery(15), "60", startupEvery(60)},
			{"generated before revisions", 1, startupEvery(15), "60", startupEvery(60)},
			{"generated, invalid setting", 2, startupEvery(15), "soon", startupEvery(15)},
			{"generated, setting too large for a duration", 2, startupEvery(15), "2147483647", startupEvery(task.longest)},
			{"generated, 30 days", 2, startupEvery(15), "43200", startupEvery(min(43200, task.longest))},
			{"saved empty", 2, []taskmanager.TriggerConfig{}, "60", nil},
			{"saved other interval", 2, startupEvery(120), "60", startupEvery(120)},
			{"saved run limit", 2, limited, "60", limited},
			{"saved same as generated", 3, startupEvery(15), "60", startupEvery(15)},
		} {
			t.Run(key+"/"+tc.name, func(t *testing.T) {
				store := &revisionedStore{revision: tc.revision}
				store.saved = map[string][]taskmanager.TriggerConfig{key: tc.saved}
				settings := cleanupSettings{task.setting: tc.setting}
				start(t, store, settings, tc.want)
				start(t, store, settings, tc.want)
				if store.saveCalls != 0 {
					t.Fatalf("restarts saved the schedule %d times", store.saveCalls)
				}
			})
		}

		t.Run(key+"/fresh install", func(t *testing.T) {
			store, settings := &revisionedStore{}, cleanupSettings{task.setting: "30"}
			m, _ := start(t, store, settings, startupEvery(30))
			// A change waits for the restart, also when the schedule reloads.
			settings[task.setting] = "60"
			if err := m.ReloadSchedule(t.Context(), key, false); err != nil {
				t.Fatal(err)
			}
			requireSchedule(t, m, key, startupEvery(30))
			m, _ = start(t, store, settings, startupEvery(60))

			// Saving exactly what is shown makes it the administrator's.
			shown, err := m.GetSchedule(t.Context(), key)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := m.UpdateSchedule(t.Context(), key, shown.Revision, shown.Triggers); err != nil {
				t.Fatal(err)
			}
			settings[task.setting] = "90"
			start(t, store, settings, startupEvery(60))
		})
	}
}

// requireSchedule checks what the worker runs and what the editor reads.
func requireSchedule(t *testing.T, m *taskmanager.TaskManager, key string, want []taskmanager.TriggerConfig) {
	t.Helper()
	if got := m.GetTaskInfo(key).Triggers; !slices.Equal(got, want) {
		t.Fatalf("running %+v, want %+v", got, want)
	}
	if got, err := m.GetSchedule(t.Context(), key); err != nil || !slices.Equal(got.Triggers, want) {
		t.Fatalf("editor reads %+v, %v; want %+v", got.Triggers, err, want)
	}
}

package taskmanager_test

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/taskmanager"
	"github.com/Silo-Server/silo-server/internal/taskmanager/triggers"
)

// sharedSchedules is one database's schedules, used by several managers.
type sharedSchedules struct {
	mu        sync.Mutex
	schedules map[string][]taskmanager.TriggerConfig
	revisions map[string]int64
	loadErr   error
}

func (s *sharedSchedules) setLoadErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadErr = err
}

func (s *sharedSchedules) GetTriggers(_ context.Context, key string) ([]taskmanager.TriggerConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.schedules[key], s.loadErr
}

func (s *sharedSchedules) GetOrCreateTriggers(ctx context.Context, key string, defaults []taskmanager.TriggerConfig) ([]taskmanager.TriggerConfig, error) {
	return defaults, s.SetTriggers(ctx, key, defaults)
}

func (s *sharedSchedules) SetTriggers(_ context.Context, key string, configs []taskmanager.TriggerConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.schedules[key] = configs
	s.revisions[key]++
	return nil
}

func (s *sharedSchedules) ScheduleRevisions(context.Context) (map[string]int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.revisions), nil
}

// timedTask runs for hold and records how each run ended.
type timedTask struct {
	stubTask
	hold    time.Duration
	mu      sync.Mutex
	started int
	ended   []error
}

func (t *timedTask) Execute(ctx context.Context, _ taskmanager.ProgressReporter) error {
	t.mu.Lock()
	t.started++
	t.mu.Unlock()
	select {
	case <-time.After(t.hold):
	case <-ctx.Done():
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ended = append(t.ended, ctx.Err())
	return ctx.Err()
}

func (t *timedTask) runs() (int, []error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.started, slices.Clone(t.ended)
}

func startServer(t *testing.T, store *sharedSchedules, hold time.Duration, defaults []taskmanager.TriggerConfig) (*taskmanager.TaskManager, *timedTask) {
	t.Helper()
	task := &timedTask{stubTask: stubTask{key: "built_in", triggers: defaults}, hold: hold}
	m := taskmanager.New(store, fakeExecutionRepository{}, triggers.New, slog.New(slog.DiscardHandler))
	m.Register(task)
	m.Start(t.Context())
	t.Cleanup(m.Stop)
	return m, task
}

func startupAndEvery(interval time.Duration) []taskmanager.TriggerConfig {
	return []taskmanager.TriggerConfig{
		{Type: taskmanager.TriggerTypeStartup},
		{Type: taskmanager.TriggerTypeInterval, IntervalMs: interval.Milliseconds()},
	}
}

// A schedule edit reaches a second server without a restart. The run in
// progress there finishes, and its startup trigger does not run the task again.
func TestScheduleEditReachesOtherServers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &sharedSchedules{schedules: map[string][]taskmanager.TriggerConfig{}, revisions: map[string]int64{}}
		a, _ := startServer(t, store, time.Second, startupAndEvery(time.Hour))
		b, task := startServer(t, store, 5*time.Minute, startupAndEvery(time.Hour))
		// b's startup run lasts until 5m05s
		time.Sleep(90 * time.Second) //nolint:forbidigo // synctest advances virtual time to the next sync or run

		after := startupAndEvery(3 * time.Hour)
		if err := a.UpdateTriggers("built_in", after); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute + time.Second) //nolint:forbidigo // synctest advances virtual time to the next sync or run
		if got := b.GetTaskInfo("built_in"); !slices.Equal(got.Triggers, after) || got.State != taskmanager.TaskStateRunning {
			t.Fatalf("a minute after the edit: %+v; want the new schedule and the run still going", got)
		}
		time.Sleep(2 * time.Hour) //nolint:forbidigo // synctest advances virtual time to the next sync or run
		if started, ended := task.runs(); started != 1 || len(ended) != 1 || ended[0] != nil {
			t.Fatalf("started %d, ended %v; want only the startup run, finished", started, ended)
		}
		time.Sleep(70 * time.Minute) //nolint:forbidigo // synctest advances virtual time to the next sync or run
		if started, _ := task.runs(); started != 2 {
			t.Fatalf("started %d; want a second run on the new interval", started)
		}
	})
}

// A schedule Start could not read is installed by a later sync, although its
// revision never changes, and its startup run still happens.
func TestScheduleSyncRecoversFailedLoad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		saved := startupAndEvery(time.Hour)
		store := &sharedSchedules{
			schedules: map[string][]taskmanager.TriggerConfig{"built_in": saved},
			revisions: map[string]int64{"built_in": 3},
			loadErr:   errors.New("database unavailable"),
		}
		m, task := startServer(t, store, time.Second, saved)
		time.Sleep(90 * time.Second) //nolint:forbidigo // synctest advances virtual time to the next sync or run
		store.setLoadErr(nil)
		time.Sleep(70 * time.Second) //nolint:forbidigo // synctest advances virtual time to the next sync or run
		if started, _ := task.runs(); started != 1 || !slices.Equal(m.GetTaskInfo("built_in").Triggers, saved) {
			t.Fatalf("started %d with %+v; want the saved schedule and its startup run", started, m.GetTaskInfo("built_in").Triggers)
		}
	})
}

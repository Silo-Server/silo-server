package taskmanager_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/taskmanager"
	"github.com/Silo-Server/silo-server/internal/taskmanager/triggers"
)

// runCountingTask reports each run on runs.
type runCountingTask struct {
	stubTask
	runs chan struct{}
}

func (t runCountingTask) Execute(context.Context, taskmanager.ProgressReporter) error {
	t.runs <- struct{}{}
	return nil
}

// A schedule saved for a task that has no triggers, such as one whose
// schedule was cleared or a plugin task without a default schedule, runs the
// task on its first firing and on later ones (#4073).
func TestScheduleSavedForATaskWithNoTriggersRunsIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		task := runCountingTask{stubTask: stubTask{key: "plugin:7:sync"}, runs: make(chan struct{}, 4)}
		manager := taskmanager.New(&fakeTriggerRepository{}, fakeExecutionRepository{}, triggers.New, nil)
		manager.Register(task)
		manager.Start(ctx)
		defer manager.Stop()
		synctest.Wait()

		if err := manager.UpdateTriggers(task.Key(), []taskmanager.TriggerConfig{{Type: taskmanager.TriggerTypeInterval, IntervalMs: 1_000}}); err != nil {
			t.Fatal(err)
		}
		for run := 1; run <= 2; run++ {
			select {
			case <-task.runs:
			case <-time.After(time.Minute):
				t.Fatalf("run %d of the saved schedule never came", run)
			}
		}
	})
}

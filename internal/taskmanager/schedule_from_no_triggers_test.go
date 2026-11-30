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
// task on its first firing and on the next (#4073). On the fake clock a
// firing that is skipped shows as a run that comes a whole interval late, so
// each run must come within half an interval of its firing.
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
		saved := time.Now()
		for run := 1; run <= 2; run++ {
			due := saved.Add(time.Duration(run) * time.Second)
			select {
			case <-task.runs:
				if late := time.Since(due); late >= 500*time.Millisecond {
					t.Fatalf("run %d came %v after its firing, want it at the firing: one was skipped", run, late)
				}
			case <-time.After(time.Until(due) + 500*time.Millisecond):
				t.Fatalf("run %d of the saved schedule didn't come at its firing", run)
			}
		}
	})
}

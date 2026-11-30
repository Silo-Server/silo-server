package taskmanager_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/taskmanager"
	"github.com/Silo-Server/silo-server/internal/taskmanager/triggers"
)

func TestStartupScheduleInstalledDuringRunFiresAfterward(t *testing.T) {
	for _, manual := range []bool{false, true} {
		name := "scheduled"
		if manual {
			name = "manual"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				task := gatedTask{
					stubTask: stubTask{key: "plugin:7:sync", triggers: []taskmanager.TriggerConfig{
						{Type: taskmanager.TriggerTypeInterval, IntervalMs: 1_000},
					}},
					entered: make(chan struct{}, 1), release: make(chan struct{}), runs: make(chan struct{}, 2),
				}
				manager := taskmanager.New(&fakeTriggerRepository{}, fakeExecutionRepository{}, triggers.New, nil)
				manager.Register(task)
				manager.Start(ctx)
				defer manager.Stop()
				if manual {
					if _, err := manager.StartTask(task.Key()); err != nil {
						t.Fatal(err)
					}
				}
				<-task.entered
				if err := manager.UpdateTriggers(task.Key(), []taskmanager.TriggerConfig{{Type: taskmanager.TriggerTypeStartup}}); err != nil {
					t.Fatal(err)
				}
				time.Sleep(6 * time.Second) //nolint:forbidigo // Advance past the real startup trigger's delay on the fake clock.
				close(task.release)
				<-task.runs
				select {
				case <-task.runs:
				case <-time.After(time.Minute):
					t.Fatal("startup schedule did not run after the earlier execution finished")
				}
			})
		})
	}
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
		task := gatedTask{stubTask: stubTask{key: "plugin:7:sync"}, runs: make(chan struct{}, 4)}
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

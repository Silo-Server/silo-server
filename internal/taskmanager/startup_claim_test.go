package taskmanager_test

import (
	"context"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/taskmanager"
	"github.com/Silo-Server/silo-server/internal/taskmanager/triggers"
)

type startupScanTask struct {
	stubTask
	ran chan struct{}
}

func (startupScanTask) ClaimsFirings() bool    { return true }
func (startupScanTask) RunsEveryStartup() bool { return true }
func (t startupScanTask) Execute(context.Context, taskmanager.ProgressReporter) error {
	t.ran <- struct{}{}
	return nil
}

type lostClaims struct{}

func (lostClaims) ClaimFiring(context.Context, string, time.Time, time.Duration, time.Time, taskmanager.FiringRequirements) (bool, error) {
	return false, nil
}

type oldRun struct{ fakeExecutionRepository }

func (oldRun) GetLatest(context.Context, string) (*taskmanager.ExecutionResult, error) {
	return &taskmanager.ExecutionResult{TaskKey: "scan", Status: "completed", CompletedAt: time.Now().Add(-2 * time.Hour)}, nil
}

// An overdue firing that another server claimed must not cancel the startup
// run that is still waiting for its delay.
func TestLostClaimKeepsPendingStartupRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := taskmanager.New(&fakeTriggerRepository{}, oldRun{}, triggers.New, slog.New(slog.DiscardHandler))
		m.SetFiringClaims(lostClaims{})
		task := startupScanTask{ran: make(chan struct{}, 4), stubTask: stubTask{key: "scan", triggers: []taskmanager.TriggerConfig{
			{Type: taskmanager.TriggerTypeStartup},
			{Type: taskmanager.TriggerTypeInterval, IntervalMs: time.Hour.Milliseconds()},
		}}}
		m.Register(task)
		m.Start(t.Context())
		defer m.Stop()
		time.Sleep(time.Minute) //nolint:forbidigo // the synctest clock, which moves at once.
		synctest.Wait()
		if len(task.ran) != 1 {
			t.Fatalf("startup runs = %d, want 1", len(task.ran))
		}
	})
}

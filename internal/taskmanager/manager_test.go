package taskmanager_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Silo-Server/silo-server/internal/backup"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
	taskdefs "github.com/Silo-Server/silo-server/internal/taskmanager/tasks"
)

type fakeTriggerRepository struct {
	mu       sync.Mutex
	triggers map[string][]taskmanager.TriggerConfig
	setCalls map[string][]taskmanager.TriggerConfig
}

func (r *fakeTriggerRepository) GetTriggers(_ context.Context, taskKey string) ([]taskmanager.TriggerConfig, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.triggers[taskKey]), nil
}

func (r *fakeTriggerRepository) GetOrCreateTriggers(_ context.Context, taskKey string, defaults []taskmanager.TriggerConfig) ([]taskmanager.TriggerConfig, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.triggers[taskKey]; !exists {
		r.setTriggers(taskKey, defaults)
	}
	return slices.Clone(r.triggers[taskKey]), nil
}

func (r *fakeTriggerRepository) SetTriggers(_ context.Context, taskKey string, triggers []taskmanager.TriggerConfig) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.setTriggers(taskKey, triggers)
	return nil
}

func (r *fakeTriggerRepository) setTriggers(taskKey string, triggers []taskmanager.TriggerConfig) {
	if r.triggers == nil {
		r.triggers = map[string][]taskmanager.TriggerConfig{}
	}
	if r.setCalls == nil {
		r.setCalls = map[string][]taskmanager.TriggerConfig{}
	}
	copied := append([]taskmanager.TriggerConfig{}, triggers...)
	r.triggers[taskKey] = copied
	r.setCalls[taskKey] = copied
}

type fakeExecutionRepository struct{}

func (fakeExecutionRepository) Insert(context.Context, taskmanager.ExecutionResult) error { return nil }
func (fakeExecutionRepository) GetLatest(context.Context, string) (*taskmanager.ExecutionResult, error) {
	return nil, nil
}
func (fakeExecutionRepository) List(context.Context, string, int) ([]taskmanager.ExecutionResult, error) {
	return nil, nil
}

type recordingExecutionRepository struct {
	mu      sync.Mutex
	inserts []taskmanager.ExecutionResult
	latest  *taskmanager.ExecutionResult
	recent  []taskmanager.ExecutionResult // List's result, newest first
	// failInserts is how many Insert calls fail before one succeeds.
	failInserts int
}

func (r *recordingExecutionRepository) Insert(_ context.Context, result taskmanager.ExecutionResult) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failInserts > 0 {
		r.failInserts--
		return errors.New("history write failed")
	}
	r.inserts = append(r.inserts, result)
	return nil
}

func (r *recordingExecutionRepository) GetLatest(context.Context, string) (*taskmanager.ExecutionResult, error) {
	return r.latest, nil
}

func (r *recordingExecutionRepository) List(context.Context, string, int) ([]taskmanager.ExecutionResult, error) {
	return r.recent, nil
}

type fakeTrigger struct {
	mu      sync.Mutex
	cfg     taskmanager.TriggerConfig
	ch      chan struct{}
	next    time.Time
	stopCh  chan struct{}
	started chan struct{}
}

func (t *fakeTrigger) Start(lastResult *taskmanager.ExecutionResult) {
	t.mu.Lock()
	defer t.mu.Unlock()
	interval := time.Minute
	if t.cfg.IntervalMs > 0 {
		interval = time.Duration(t.cfg.IntervalMs) * time.Millisecond
	}
	base := time.Now()
	if lastResult != nil && !lastResult.CompletedAt.IsZero() {
		base = lastResult.CompletedAt
	}
	t.next = base.Add(interval)
	if t.started != nil {
		select {
		case t.started <- struct{}{}:
		default:
		}
	}
}

func (t *fakeTrigger) Stop() {
	if t.stopCh != nil {
		select {
		case <-t.stopCh:
		default:
			close(t.stopCh)
		}
	}
}

func (t *fakeTrigger) NextRunTime() time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.next
}
func (t *fakeTrigger) Config() taskmanager.TriggerConfig { return t.cfg }
func (t *fakeTrigger) C() <-chan struct{}                { return t.ch }

type stubTask struct {
	key      string
	triggers []taskmanager.TriggerConfig
}

func (t stubTask) Key() string                        { return t.key }
func (t stubTask) Name() string                       { return t.key }
func (t stubTask) Description() string                { return t.key }
func (t stubTask) Category() taskmanager.TaskCategory { return taskmanager.TaskCategorySystem }
func (t stubTask) IsHidden() bool                     { return false }
func (t stubTask) Execute(context.Context, taskmanager.ProgressReporter) error {
	return nil
}

func (t stubTask) DefaultTriggers() []taskmanager.TriggerConfig {
	return append([]taskmanager.TriggerConfig(nil), t.triggers...)
}

func newFakeTrigger(cfg taskmanager.TriggerConfig) taskmanager.Trigger {
	return &fakeTrigger{
		cfg:    cfg,
		ch:     make(chan struct{}),
		stopCh: make(chan struct{}),
	}
}

type reservedTask struct {
	stubTask
	entered chan struct{}
	done    chan struct{}
}

func (t reservedTask) Execute(ctx context.Context, _ taskmanager.ProgressReporter) error {
	close(t.entered)
	<-ctx.Done()
	close(t.done)
	return ctx.Err()
}
func TestStartTaskReservesBeforeAcknowledgment(t *testing.T) {
	task := reservedTask{stubTask: stubTask{key: "reserved"}, entered: make(chan struct{}), done: make(chan struct{})}
	manager := taskmanager.New(&fakeTriggerRepository{}, fakeExecutionRepository{}, nil, nil)
	manager.Register(task)
	info, err := manager.StartTask(task.Key())
	if err != nil || info.State != taskmanager.TaskStateRunning || info.StartedAt == nil {
		t.Fatalf("start: %+v, %v", info, err)
	}
	t.Cleanup(manager.Stop)
	if _, err := manager.StartTask(task.Key()); !errors.Is(err, taskmanager.ErrTaskAlreadyRunning) {
		t.Fatalf("second start: %v", err)
	}
	if _, err := manager.CancelTask(task.Key()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-task.done:
	case <-time.After(time.Second):
		t.Fatal("reserved work did not receive cancellation")
	}
}

// insertSignalingRepository hands each recorded execution to the test.
type insertSignalingRepository struct {
	fakeExecutionRepository
	inserted chan taskmanager.ExecutionResult
}

func (r insertSignalingRepository) Insert(_ context.Context, result taskmanager.ExecutionResult) error {
	r.inserted <- result
	return nil
}

// A task registered after Start schedules like one registered before it.
// Unregister stops its triggers and cancels its run but keeps its saved
// schedule, which a later Register resumes.
func TestTaskManagerRegisterAndUnregisterAfterStart(t *testing.T) {
	const key = "plugin:7:sync"
	hourly := taskmanager.TriggerConfig{Type: taskmanager.TriggerTypeInterval, IntervalMs: int64(time.Hour / time.Millisecond)}
	triggerRepo := &fakeTriggerRepository{}
	historyRepo := insertSignalingRepository{inserted: make(chan taskmanager.ExecutionResult, 1)}
	var triggersMu sync.Mutex
	var triggers []*fakeTrigger
	factory := func(cfg taskmanager.TriggerConfig) taskmanager.Trigger {
		tr := &fakeTrigger{cfg: cfg, ch: make(chan struct{}, 1), stopCh: make(chan struct{})}
		triggersMu.Lock()
		triggers = append(triggers, tr)
		triggersMu.Unlock()
		return tr
	}
	manager := taskmanager.New(triggerRepo, historyRepo, factory, slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithCancel(context.Background())
	defer manager.Stop()
	defer cancel()
	manager.Start(ctx)

	task := reservedTask{stubTask: stubTask{key: key, triggers: []taskmanager.TriggerConfig{hourly}}, entered: make(chan struct{}), done: make(chan struct{})}
	manager.Register(task)
	if saved, _ := triggerRepo.GetTriggers(ctx, key); !slices.Equal(saved, []taskmanager.TriggerConfig{hourly}) {
		t.Fatalf("saved schedule = %+v, want the task's defaults", saved)
	}
	triggersMu.Lock()
	armed := triggers[len(triggers)-1]
	triggersMu.Unlock()
	armed.ch <- struct{}{}
	select {
	case <-task.entered:
	case <-time.After(time.Second):
		t.Fatal("trigger did not run the task registered after Start")
	}

	manager.Unregister(key)
	select {
	case <-task.done:
	case <-time.After(time.Second):
		t.Fatal("Unregister did not cancel the run")
	}
	select {
	case <-armed.stopCh:
	default:
		t.Fatal("Unregister left the trigger armed")
	}
	if _, err := manager.CancelTask(key); !errors.Is(err, taskmanager.ErrTaskNotFound) {
		t.Fatalf("CancelTask after Unregister = %v, want ErrTaskNotFound", err)
	}
	select {
	case result := <-historyRepo.inserted:
		if result.Status != "cancelled" { //nolint:misspell // the stored status value
			t.Fatalf("recorded status = %q, want the canceled status", result.Status)
		}
	case <-time.After(time.Second):
		t.Fatal("the canceled run was not recorded")
	}

	daily := taskmanager.TriggerConfig{Type: taskmanager.TriggerTypeDaily, TimeOfDay: "03:00"}
	manager.Register(stubTask{key: key, triggers: []taskmanager.TriggerConfig{daily}})
	if got := manager.GetTaskInfo(key).Triggers; !slices.Equal(got, []taskmanager.TriggerConfig{hourly}) {
		t.Fatalf("re-registered triggers = %+v, want the saved schedule", got)
	}
}

// interruptedMessage is taskmanager.InterruptedExecutionMessage, spelled out.
const interruptedMessage = "Interrupted: the server stopped before the task finished"

// errorOnCancelTask returns cancelErr once its context is canceled.
type errorOnCancelTask struct {
	stubTask
	entered   chan struct{}
	cancelErr func(ctx context.Context) error
}

func (t errorOnCancelTask) Execute(ctx context.Context, _ taskmanager.ProgressReporter) error {
	t.entered <- struct{}{}
	<-ctx.Done()
	return t.cancelErr(ctx)
}

// Stop waits for the run it cancels. A run that ends only on that cancellation
// is recorded as interrupted, however the cancellation reaches the task; a task
// that fails with its own error keeps it, and only that failure is logged.
func TestStopLabelsOnlyACanceledRunInterrupted(t *testing.T) {
	tests := []struct {
		name      string
		cancelErr func(ctx context.Context) error
		want      string
		logged    bool
	}{
		{"wrapped cancellation", func(ctx context.Context) error { return fmt.Errorf("scan: %w", ctx.Err()) }, interruptedMessage, false},
		{"plugin call canceled", func(context.Context) error {
			return fmt.Errorf("run plugin task index: %w", status.Error(codes.Canceled, "context canceled"))
		}, interruptedMessage, false},
		{"own error joined with the cancellation", func(ctx context.Context) error {
			return errors.Join(errors.New("flushing the index failed: api_key=hunter2"), ctx.Err())
		}, "flushing the index failed: api_key=hunter2\ncontext canceled", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			history := &recordingExecutionRepository{}
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
			manager := taskmanager.New(&fakeTriggerRepository{}, history, newFakeTrigger, logger)
			task := errorOnCancelTask{stubTask: stubTask{key: "index"}, entered: make(chan struct{}, 1), cancelErr: tt.cancelErr}
			manager.Register(task)
			manager.Start(context.Background())
			if _, err := manager.StartTask(task.Key()); err != nil {
				t.Fatalf("StartTask() error = %v", err)
			}
			<-task.entered

			manager.Stop()

			history.mu.Lock()
			defer history.mu.Unlock()
			if len(history.inserts) != 1 || history.inserts[0].Status != "failed" || history.inserts[0].ErrorMessage != tt.want {
				t.Fatalf("recorded runs = %#v, want one failed with %q", history.inserts, tt.want)
			}
			if logged := logs.Len() > 0; logged != tt.logged {
				t.Fatalf("logs = %q, want the failure logged: %t", logs.String(), tt.logged)
			}
			if bytes.Contains(logs.Bytes(), []byte("hunter2")) {
				t.Fatalf("logs = %q, want the credential masked", logs.String())
			}
		})
	}
}

// leasingRepository is an ExecutionTracker that hands out lease 7.
type leasingRepository struct {
	fakeExecutionRepository
	mu       sync.Mutex
	renewed  chan struct{}
	finished []taskmanager.ExecutionResult
	finishID int64
}

func (r *leasingRepository) StartRun(context.Context, string) (int64, error) { return 7, nil }

func (r *leasingRepository) RenewRun(context.Context, int64) (bool, error) {
	select {
	case r.renewed <- struct{}{}:
	default:
	}
	return true, nil
}

func (r *leasingRepository) FinishRun(_ context.Context, leaseID int64, result taskmanager.ExecutionResult) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.finishID = leaseID
	r.finished = append(r.finished, result)
	return nil
}

func (r *leasingRepository) ReconcileStaleRuns(context.Context, time.Duration) ([]string, error) {
	return nil, nil
}

// renewGatedTask finishes once its run lease has been renewed.
type renewGatedTask struct {
	stubTask
	renewed <-chan struct{}
}

func (t renewGatedTask) Execute(ctx context.Context, _ taskmanager.ProgressReporter) error {
	select {
	case <-t.renewed:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// With a tracker, a run holds a lease while it runs and is recorded by
// finishing that lease, which releases it.
func TestTrackedRunRenewsAndFinishesItsLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		history := &leasingRepository{renewed: make(chan struct{}, 1)}
		manager := taskmanager.New(&fakeTriggerRepository{}, history, newFakeTrigger, slog.New(slog.DiscardHandler))
		manager.SetRunLeaseTiming(time.Second, time.Minute)
		manager.Register(renewGatedTask{stubTask: stubTask{key: "scan"}, renewed: history.renewed})

		if err := manager.RunTask(context.Background(), "scan"); err != nil {
			t.Fatalf("RunTask() error = %v", err)
		}

		history.mu.Lock()
		defer history.mu.Unlock()
		if history.finishID != 7 || len(history.finished) != 1 || history.finished[0].Status != "completed" {
			t.Fatalf("finished lease %d with %#v, want lease 7 completed", history.finishID, history.finished)
		}
	})
}

func TestQuietModeKeepsProtectionAndRetentionScheduled(t *testing.T) {
	manager := taskmanager.New(&fakeTriggerRepository{}, fakeExecutionRepository{}, newFakeTrigger, slog.New(slog.DiscardHandler))
	manager.SetQuietMode(true)
	tasks := []taskmanager.Task{
		taskdefs.NewRecheckExternalIdentitiesTask(nil, nil),
		taskdefs.NewAppKeyChallengeCleanupTask(nil, nil),
		taskdefs.NewDatabaseMaintenanceTask(nil),
		taskdefs.NewClientDiagnosticsCleanupTask(nil, nil, nil),
		taskdefs.NewOperationalLogCleanupTask(nil, nil, nil),
		taskdefs.NewSettingMutationsRetentionTask(nil),
		taskdefs.NewSummarizeAPIUsageTask(nil),
		backup.NewTask(&backup.Service{}),
	}
	for _, task := range tasks {
		manager.Register(task)
	}
	manager.Start(t.Context())
	defer manager.Stop()
	for _, task := range tasks {
		if manager.GetTaskInfo(task.Key()).NextRunAt == nil {
			t.Errorf("quiet mode disabled %s", task.Key())
		}
	}
}

package taskmanager

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/logthrottle"
	"github.com/Silo-Server/silo-server/internal/pace"
)

// Run lease timing: a lease that misses five renewals is stale.
const (
	defaultRunLeaseRenewInterval = 30 * time.Second
	defaultRunLeaseStaleAfter    = 3 * time.Minute
	defaultRunReconcileInterval  = time.Minute
	historyWriteTimeout          = 5 * time.Second
	historyWriteAttempts         = 3
	defaultShutdownDrainTimeout  = 5 * time.Second
)

// failureLogInterval spaces the log lines of a task that keeps failing with
// the same error. Some tasks run every few seconds.
const failureLogInterval = 15 * time.Minute

// taskFailure is one task ending in one status with one error text. The status
// keeps a canceled run from silencing a later failure with the same text.
type taskFailure struct{ key, status, message string }

// TriggerFactory is a function that creates a live Trigger from a TriggerConfig.
type TriggerFactory func(TriggerConfig) Trigger

// LibraryTypesFunc lists the media_folders.type value of every library.
type LibraryTypesFunc func(ctx context.Context) ([]string, error)

// TaskManager is the central orchestrator for background tasks.
type TaskManager struct {
	tasks          map[string]*taskWorker
	mu             sync.RWMutex
	triggerRepo    TriggerRepository
	historyRepo    ExecutionRepository
	triggerFactory TriggerFactory
	quietMode      bool
	logger         *slog.Logger
	failureLogs    *logthrottle.Throttle[taskFailure]
	observers      []Observer
	libraryTypes   LibraryTypesFunc
	firingClaims   FiringClaims
	// startCtx is the context Start ran under, nil before Start. A task
	// registered later runs its trigger loop under it.
	startCtx  context.Context //nolint:containedctx // Start's context outlives the call: tasks registered after Start run under it
	stopLoops context.CancelFunc
	stopped   atomic.Bool

	// tracker is historyRepo's ExecutionTracker, or nil when it has none.
	tracker ExecutionTracker
	// Lease timing and the shutdown drain; tests shorten them before Start.
	leaseRenewInterval   time.Duration
	leaseStaleAfter      time.Duration
	reconcileInterval    time.Duration
	shutdownDrainTimeout time.Duration
	// runWG counts runs from reservation until their history write, so Stop
	// can wait for canceled runs to be recorded.
	runWG sync.WaitGroup
}

// New creates a new TaskManager.
func New(triggerRepo TriggerRepository, historyRepo ExecutionRepository, triggerFactory TriggerFactory, logger *slog.Logger) *TaskManager {
	if logger == nil {
		logger = slog.Default()
	}
	tracker, _ := historyRepo.(ExecutionTracker)
	return &TaskManager{
		tasks:                make(map[string]*taskWorker),
		triggerRepo:          triggerRepo,
		historyRepo:          historyRepo,
		triggerFactory:       triggerFactory,
		logger:               logger,
		failureLogs:          logthrottle.New[taskFailure](failureLogInterval),
		tracker:              tracker,
		leaseRenewInterval:   defaultRunLeaseRenewInterval,
		leaseStaleAfter:      defaultRunLeaseStaleAfter,
		reconcileInterval:    defaultRunReconcileInterval,
		shutdownDrainTimeout: defaultShutdownDrainTimeout,
	}
}

func (m *TaskManager) AddObserver(observer Observer) {
	if m == nil || observer == nil {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.observers = append(m.observers, observer)
}

// SetLibraryTypes installs the lookup ListRelevantTasks uses to omit
// LibraryScopedTask tasks for library kinds this server does not have. Without
// it, every non-hidden task is listed.
func (m *TaskManager) SetLibraryTypes(fn LibraryTypesFunc) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.libraryTypes = fn
}

// Register adds a task, replacing one registered under the same key as
// Unregister does. A task registered before Start starts with the others; one
// registered after Start loads its schedule and starts its trigger loop
// before Register returns. If that schedule cannot be read, the task is
// registered with no automatic runs until ReloadSchedule or an edit installs
// one; RegisterLive reports the failure instead.
func (m *TaskManager) Register(task Task) {
	if err := m.register(context.Background(), task, false); err != nil {
		m.logger.Error("failed to load triggers", "task", task.Key(), "error", err)
	}
}

// RegisterLive is Register for a caller that retries, such as the plugin
// task registry: when Start has run and the task's schedule cannot be read,
// it leaves no task under the key and returns the error.
func (m *TaskManager) RegisterLive(ctx context.Context, task Task) error {
	return m.register(ctx, task, true)
}

// register initializes a live worker before exposing it to callers.
func (m *TaskManager) register(loadCtx context.Context, task Task, requireSchedule bool) error {
	w := newTaskWorker(task, m)
	key := task.Key()
	m.mu.Lock()
	ctx := m.startCtx
	if m.stopped.Load() {
		m.mu.Unlock()
		return context.Canceled
	}
	if ctx == nil {
		replaced := m.tasks[key]
		m.tasks[key] = w
		m.mu.Unlock()
		if replaced != nil {
			replaced.retire()
		}
		return nil
	}
	m.mu.Unlock()

	if !requireSchedule {
		loadCtx = ctx
	}
	err := m.loadWorker(loadCtx, w)
	if err != nil && requireSchedule {
		return err
	}
	m.mu.Lock()
	replaced := m.tasks[key]
	if m.stopped.Load() || ctx.Err() != nil {
		m.mu.Unlock()
		w.stopTriggers()
		return context.Canceled
	}
	if replaced != nil && replaced.isRetired() {
		m.mu.Unlock()
		w.stopTriggers()
		return ErrTaskAlreadyRunning
	}
	m.tasks[key] = w
	m.mu.Unlock()
	if replaced != nil {
		replaced.retire()
	}
	go m.triggerLoop(ctx, w)
	w.notify()
	return err
}

// Unregister removes a task: its triggers stop, its trigger loop ends and a
// run in progress is canceled. Its saved schedule and history stay, so
// registering the key again resumes that schedule. An unknown key is ignored.
func (m *TaskManager) Unregister(key string) {
	w, err := m.getWorker(key)
	if err != nil {
		return
	}
	w.retire()
	m.removeRetiredWorker(w)
}

// A retired worker is hidden immediately. Keep it under its key until
// Execute returns, so a rapid disable and enable cannot start a second run.
func (m *TaskManager) removeRetiredWorker(w *taskWorker) {
	if !w.isRetired() {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	w.mu.RLock()
	defer w.mu.RUnlock()
	key := w.task.Key()
	if m.tasks[key] == w && w.state == TaskStateIdle {
		delete(m.tasks, key)
	}
}

// SetQuietMode defers scheduled maintenance in disposable sandboxes.
// Set it before registering tasks. Saved schedules and manual runs remain available.
func (m *TaskManager) SetQuietMode(enabled bool) {
	m.quietMode = enabled
}

func (m *TaskManager) schedules(task Task) bool {
	if !m.quietMode {
		return true
	}
	essential, ok := task.(interface{ KeepScheduledInQuietMode() bool })
	return ok && essential.KeepScheduledInQuietMode()
}

// Start loads triggers from the repository and begins all scheduling loops.
func (m *TaskManager) Start(ctx context.Context) {
	m.mu.Lock()
	if m.stopped.Load() {
		m.mu.Unlock()
		return
	}
	ctx, m.stopLoops = context.WithCancel(ctx)
	m.startCtx = ctx //nolint:fatcontext // set once, by Start
	workers := make([]*taskWorker, 0, len(m.tasks))
	for _, w := range m.tasks {
		workers = append(workers, w)
	}
	m.mu.Unlock()

	if m.tracker != nil {
		// Before loadWorker, so a run the last process lost is the task's
		// last execution.
		m.reconcileStaleRuns(ctx)
		go m.reconcileLoop(ctx)
	}

	for _, w := range workers {
		if err := m.loadWorker(ctx, w); err != nil {
			m.logger.ErrorContext(ctx, "failed to load triggers", "task", w.task.Key(), "error", err)
		}
		go m.triggerLoop(ctx, w)
		w.notify()
	}
	m.logger.InfoContext(ctx, "task manager started", "tasks", len(workers))
}

// loadWorker loads a task's last result and schedule before its loop starts.
func (m *TaskManager) loadWorker(ctx context.Context, w *taskWorker) error {
	key := w.task.Key()
	// A run can complete while history is read: a watcher may start the task
	// before startup reaches it. That run is newer than what the read
	// returned, so it stays the last result and the schedule counts from it.
	historyErr := m.reloadLastResult(ctx, w)
	w.mu.RLock()
	latest := w.lastResult
	w.mu.RUnlock()

	base := m.scheduleBase(ctx, key, latest)

	w.scheduleMu.Lock()
	configs, unsaved, err := m.savedSchedule(ctx, w)
	// Unread history may hold a recent run. The plugin registry retries
	// unsaved defaults on the next sync.
	if unsaved && historyErr != nil && hasInterval(configs) {
		err = historyErr
	}
	if base == nil && err == nil && (unsaved || historyErr == nil) {
		base, err = m.firstRunBase(ctx, w, unsaved, configs)
	}
	if err == nil {
		w.setTriggers(configs, m.triggerFactory, base, unsaved, false)
	}
	w.scheduleMu.Unlock()
	return err
}

// scheduleBase is the run a task's interval counts from at startup: its
// latest run, unless that run was interrupted, in which case the latest one
// before it that wasn't. A run cut off by a restart then runs again as soon
// as it is due rather than a full interval after the restart. When every
// recent run was interrupted, the interval counts from when the oldest of
// them started, so repeated restarts can't keep postponing the task.
func (m *TaskManager) scheduleBase(ctx context.Context, key string, latest *ExecutionResult) *ExecutionResult {
	if !latest.IsInterrupted() {
		return latest
	}
	recent, err := m.historyRepo.List(ctx, key, 20)
	if err != nil {
		m.logger.WarnContext(ctx, "failed to read task history for its schedule", "task", key, "error", err)
		return latest
	}
	for i := range recent {
		if !recent[i].IsInterrupted() {
			return &recent[i]
		}
	}
	if len(recent) == 0 {
		return latest
	}
	return &ExecutionResult{TaskKey: key, CompletedAt: recent[len(recent)-1].StartedAt}
}

// savedSchedule reads a task's saved schedule. With none, it is the task's
// DefaultTriggers, saved first unless the task is a DefaultFollowingTask.
// The bool reports whether the defaults are unsaved. Callers hold w.scheduleMu.
func (m *TaskManager) savedSchedule(ctx context.Context, w *taskWorker) ([]TriggerConfig, bool, error) {
	key := w.task.Key()
	if repo, ok := m.triggerRepo.(GuardedTriggerRepository); ok {
		if task, ok := w.task.(SettingScheduledTask); ok {
			configs, err := m.settingSchedule(ctx, w, repo, task)
			return configs, false, err
		}
	}
	configs, err := m.triggerRepo.GetTriggers(ctx, key)
	unsaved := false
	if err == nil && configs == nil {
		if followsDefaultTriggers(w.task) {
			configs = w.task.DefaultTriggers()
			unsaved = true
		} else {
			// Default providers may read settings. Resolve them only for new
			// schedules, outside the repository transaction. Initialization
			// rechecks saved state so a concurrent edit still takes precedence.
			configs, err = m.triggerRepo.GetOrCreateTriggers(ctx, key, w.task.DefaultTriggers())
		}
	}
	if err != nil {
		return nil, false, err
	}
	if isManualOnly(w.task) {
		// A schedule saved before the task became manual-only must not run it.
		return nil, false, nil
	}
	return configs, unsaved, nil
}

// ReloadSchedule applies schedule edits and plugin default changes after Start.
// A first default interval counts from registration. A saved interval replacing
// a default interval counts from the save time, even if the length is unchanged.
// A failed reload keeps the old schedule until the registry retries.
// Only tasks that do not follow defaults can seed a saved schedule.
func (m *TaskManager) ReloadSchedule(ctx context.Context, key string, presentationChanged bool) error {
	w, err := m.getWorker(key)
	if err != nil {
		return err
	}
	m.mu.RLock()
	started := m.startCtx != nil
	m.mu.RUnlock()
	if !started {
		return nil
	}
	w.scheduleMu.Lock()
	if w.isRetired() {
		w.scheduleMu.Unlock()
		return ErrTaskNotFound
	}
	schedule, unsaved, err := m.scheduleForReload(ctx, w)
	configs := schedule.Triggers
	// Saving the same interval on another replica changes both its
	// deadline and its admission rule, even when the fields match.
	w.mu.RLock()
	newlySaved := err == nil && !unsaved && w.unsavedInterval && hasInterval(configs)
	w.mu.RUnlock()
	scheduleChanged := err == nil && (newlySaved || !w.runsSchedule(configs))
	var base *ExecutionResult
	if newlySaved && !schedule.SavedAt.IsZero() {
		base = &ExecutionResult{TaskKey: key, CompletedAt: schedule.SavedAt}
	}
	if unsaved && (scheduleChanged || !w.pendingRegistration.IsZero()) {
		if historyErr := m.reloadLastResult(ctx, w); hasInterval(configs) {
			err = historyErr
		}
		w.mu.RLock()
		neverRun := w.lastResult == nil
		w.mu.RUnlock()
		if !neverRun {
			w.pendingRegistration = time.Time{}
		} else if err == nil {
			base, err = m.firstRunBase(ctx, w, true, configs)
		}
	}
	installed := scheduleChanged && err == nil
	if installed {
		w.setTriggers(configs, m.triggerFactory, base, unsaved, true)
	}
	w.scheduleMu.Unlock()
	if installed || presentationChanged {
		w.notify()
	}
	return err
}

// triggerLoop listens on all trigger channels for a worker and runs the task
// when any trigger fires.
func (m *TaskManager) triggerLoop(ctx context.Context, w *taskWorker) {
	for {
		w.mu.RLock()
		trigs := w.triggers
		gen := w.triggerGen
		w.mu.RUnlock()

		if len(trigs) == 0 {
			select {
			case <-ctx.Done():
				return
			case <-w.retired:
				return
			case <-w.triggerUpdate:
				continue
			}
		}

		// fired carries the triggers that fired: a config gives the run's
		// max runtime, and a due time names the firing to claim. It holds one
		// firing of each, so none that comes at the same moment is lost.
		fired := make(chan Trigger, len(trigs))
		done := make(chan struct{})
		var forwarders sync.WaitGroup

		for _, tr := range trigs {
			forwarders.Go(func() {
				select {
				case <-done:
				case _, ok := <-tr.C():
					if ok {
						fired <- tr
					}
				}
			})
		}

		firedTrigger, wait := m.awaitFiring(ctx, w, gen, fired)
		close(done)
		forwarders.Wait()
		if wait == firingStop {
			return
		}
		if wait == firingReplaced {
			continue
		}

		shouldRun, shouldRunErr := m.shouldRunScheduledTask(ctx, w)
		if shouldRunErr != nil {
			// Fail closed: a preflight that cannot answer must not launch the
			// task — for expensive conditional tasks a transient error would
			// otherwise trigger the exact work the gate exists to suppress.
			// Interval/daily triggers retry at their next firing; manual
			// RunTask always bypasses the gate.
			m.logger.WarnContext(ctx, "scheduled task preflight failed; skipping run",
				"task", w.task.Key(), "error", shouldRunErr)
			m.rearmTriggersFromNow(w, gen)
			continue
		}
		if !shouldRun {
			m.rearmTriggersFromNow(w, gen)
			continue
		}
		if !m.acquireRunSlot() {
			return
		}
		execCtx, cancel, err := m.reserveFiring(ctx, w, gen, firedTrigger, fired)
		if err != nil {
			m.runWG.Done()
			switch {
			case errors.Is(err, ErrTaskNotFound):
				return
			case errors.Is(err, errFiringNotClaimed):
				// Another server runs this firing. Rearm from now, as after a
				// skipped preflight: this server's last result is older than that
				// run, so an interval would otherwise fire again at once.
				_ = m.reloadLastResult(ctx, w)
				m.rearmTriggersFromNow(w, gen)
				continue
			}
			continue
		}

		m.executeAndRecord(w, execCtx, cancel)
	}
}

var (
	errFiringNotClaimed = errors.New("scheduled firing not claimed")
	errFiringReplaced   = errors.New("scheduled firing was replaced")
)

// reserveFiring serializes the claim and local reservation with schedule
// edits, retirement, and manual admission. Any retirement after admission
// cancels a reserved run, which still records an execution result. alsoFired
// holds the triggers that fired at the same moment. A run covers them all, also
// one on the server that claimed trigger's firing, except those that claim
// nothing: this server owes them a run of its own.
func (m *TaskManager) reserveFiring(ctx context.Context, w *taskWorker, gen uint64, trigger Trigger, alsoFired <-chan Trigger) (context.Context, context.CancelFunc, error) {
	w.scheduleMu.Lock()
	defer w.scheduleMu.Unlock()
	if w.isRetired() {
		return nil, nil, ErrTaskNotFound
	}
	w.mu.RLock()
	current, idle := w.triggerGen, w.state == TaskStateIdle
	w.mu.RUnlock()
	if current != gen {
		return nil, nil, errFiringReplaced
	}
	if !idle {
		return nil, nil, ErrTaskAlreadyRunning
	}
	due := m.claimFiring(ctx, w, trigger)
	for !due && len(alsoFired) > 0 {
		trigger = <-alsoFired
		due = !claimsFiring(w.task, trigger.Config())
	}
	if !due {
		return nil, nil, errFiringNotClaimed
	}
	return w.reserve(ctx, trigger.Config().MaxRuntime())
}

func (m *TaskManager) shouldRunScheduledTask(ctx context.Context, w *taskWorker) (bool, error) {
	task, ok := w.task.(ScheduledConditionalTask)
	if !ok {
		return true, nil
	}
	return task.ShouldRun(ctx)
}

// firingWait is how awaitFiring ended.
type firingWait int

const (
	firingRun      firingWait = iota // a current trigger fired
	firingReplaced                   // the triggers changed: wait on the new ones
	firingStop                       // the manager stopped or the task was retired
)

// awaitFiring waits for one of the triggers read at generation gen to fire.
// An update signal for a generation the loop already read is stale (it was
// sent while the loop ran the task or handled an earlier update) and is
// ignored, so it can't discard a firing a forwarder already took from a
// one-shot trigger. A firing from triggers replaced since gen is dropped:
// the update that replaced them wakes the loop for the new ones.
func (m *TaskManager) awaitFiring(ctx context.Context, w *taskWorker, gen uint64, fired <-chan Trigger) (Trigger, firingWait) {
	for {
		select {
		case <-ctx.Done():
			return nil, firingStop
		case <-w.retired:
			return nil, firingStop
		case <-w.triggerUpdate:
			if w.generation() != gen {
				return nil, firingReplaced
			}
		case tr := <-fired:
			if w.generation() != gen {
				return nil, firingReplaced
			}
			return tr, firingRun
		}
	}
}

// rearmTriggersFromNow restarts triggers after a skipped conditional task. This
// intentionally ignores lastResult; otherwise an old completed_at can make an
// interval trigger fire immediately in a loop while there is no work.
func (m *TaskManager) rearmTriggersFromNow(w *taskWorker, gen uint64) {
	w.mu.Lock()
	if w.triggerGen != gen || w.state != TaskStateIdle {
		w.mu.Unlock()
		return
	}
	w.rearmTriggersLocked(nil)
	w.mu.Unlock()
	w.notify()
}

// Stop stops all triggers, cancels running tasks, and waits briefly for
// active runs to persist their final execution history.
func (m *TaskManager) Stop() {
	m.mu.Lock()
	m.stopped.Store(true)
	if m.stopLoops != nil {
		m.stopLoops()
	}
	workers := make([]*taskWorker, 0, len(m.tasks))
	for _, w := range m.tasks {
		workers = append(workers, w)
	}
	m.mu.Unlock()
	for _, w := range workers {
		w.stopTriggers()
		w.mu.RLock()
		if w.cancel != nil {
			w.cancel()
		}
		w.mu.RUnlock()
	}
	if !waitGroupWithTimeout(&m.runWG, m.shutdownDrainTimeout) {
		m.logger.Warn("task manager stopped with active runs still draining", "timeout", m.shutdownDrainTimeout)
	}
	m.logger.Info("task manager stopped")
}

// RunTask triggers immediate execution of a task.
func (m *TaskManager) RunTask(ctx context.Context, key string) error {
	w, err := m.getWorker(key)
	if err != nil {
		return err
	}
	if !m.acquireRunSlot() {
		return ErrTaskNotFound
	}
	w.scheduleMu.Lock()
	execCtx, cancel, err := w.reserve(ctx, 0)
	w.scheduleMu.Unlock()
	if err != nil {
		m.runWG.Done()
		return err
	}

	m.executeAndRecord(w, execCtx, cancel)
	return nil
}

// manualStartKey marks the execution context of a run started by StartTask.
type manualStartKey struct{}

// StartedManually reports whether ctx belongs to a task run started through
// StartTask (the v2 admin run and trigger operations). Runs through RunTask,
// including the trigger loop, internal kicks and the v1 admin task run route,
// do not report it. Tasks use it to skip their scheduling floors when asked to
// run now.
func StartedManually(ctx context.Context) bool {
	manual, _ := ctx.Value(manualStartKey{}).(bool)
	return manual
}

// StartTask starts work on this process after synchronously reserving its worker.
// It does not persist work intent or guarantee execution after a process failure.
// The run's context reports StartedManually.
func (m *TaskManager) StartTask(key string) (TaskInfo, error) {
	w, err := m.getWorker(key)
	if err != nil {
		return TaskInfo{}, err
	}
	if !m.acquireRunSlot() {
		return TaskInfo{}, ErrTaskNotFound
	}
	w.scheduleMu.Lock()
	ctx, cancel, err := w.reserve(context.WithValue(context.Background(), manualStartKey{}, true), 0)
	w.scheduleMu.Unlock()
	if err != nil {
		m.runWG.Done()
		return TaskInfo{}, err
	}
	info := w.info()
	go m.executeAndRecord(w, ctx, cancel)
	return info, nil
}

// acquireRunSlot registers an in-flight execution in runWG unless Stop has
// already begun. Holding m.mu.RLock prevents Add(1) from racing with Stop's
// Wait after m.stopped becomes true.
func (m *TaskManager) acquireRunSlot() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.stopped.Load() {
		return false
	}
	m.runWG.Add(1)
	return true
}

// executeAndRecord runs a reserved task under a run lease and records the
// result. It releases the run slot acquireRunSlot took.
func (m *TaskManager) executeAndRecord(w *taskWorker, execCtx context.Context, cancel context.CancelFunc) {
	defer m.runWG.Done()
	key := w.task.Key()
	// History writes outlive the run's cancellation, so Stop can record it.
	writeCtx := context.WithoutCancel(execCtx)

	var leaseID int64
	if m.tracker != nil {
		startCtx, startCancel := context.WithTimeout(writeCtx, historyWriteTimeout)
		id, err := m.tracker.StartRun(startCtx, key)
		startCancel()
		if err != nil {
			m.logger.WarnContext(writeCtx, "failed to lease task run", "task", key, "error", err)
		}
		leaseID = id
	}
	stopRenewing := m.renewRunLease(writeCtx, key, leaseID)
	result := *w.executeReserved(execCtx, cancel)
	stopRenewing()
	m.recordRun(writeCtx, leaseID, result)
}

// shuttingDown reports whether the server is stopping: Stop has begun, or
// the context Start was given, which scheduled runs inherit, is done. main
// cancels that context well before it calls Stop.
func (m *TaskManager) shuttingDown() bool {
	if m.stopped.Load() {
		return true
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.startCtx != nil && m.startCtx.Err() != nil
}

// renewRunLease renews leaseID until the returned function is called, which
// waits for renewal to stop. A zero leaseID renews nothing.
func (m *TaskManager) renewRunLease(ctx context.Context, key string, leaseID int64) func() {
	if leaseID == 0 {
		return func() {}
	}
	ctx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(m.leaseRenewInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			renewCtx, renewCancel := context.WithTimeout(ctx, historyWriteTimeout)
			held, err := m.tracker.RenewRun(renewCtx, leaseID)
			renewCancel()
			switch {
			case err != nil && ctx.Err() == nil:
				m.logger.WarnContext(ctx, "failed to renew task run lease", "task", key, "lease", leaseID, "error", err)
			case err == nil && !held:
				m.logger.WarnContext(ctx, "task run lease expired while the run continues; it is recorded as interrupted", "task", key, "lease", leaseID)
				return
			}
		}
	}()
	return func() {
		stop()
		<-done
	}
}

// recordRun writes a finished run to history, retrying a failed write: a
// lease left behind would later record a finished run as interrupted.
func (m *TaskManager) recordRun(ctx context.Context, leaseID int64, result ExecutionResult) {
	var err error
	for attempt := 1; attempt <= historyWriteAttempts; attempt++ {
		writeCtx, writeCancel := context.WithTimeout(ctx, historyWriteTimeout)
		if leaseID != 0 {
			err = m.tracker.FinishRun(writeCtx, leaseID, result)
		} else {
			err = m.historyRepo.Insert(writeCtx, result)
		}
		writeCancel()
		if err == nil {
			return
		}
		if attempt < historyWriteAttempts {
			time.Sleep(time.Duration(attempt) * 250 * time.Millisecond)
		}
	}
	m.logger.ErrorContext(ctx, "failed to persist execution result", "task", result.TaskKey, "error", err)
}

func (m *TaskManager) reconcileLoop(ctx context.Context) {
	ticker := pace.NewTicker(m.reconcileInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.reconcileStaleRuns(ctx)
		}
	}
}

// reconcileStaleRuns records runs whose server stopped renewing their lease,
// on this server or any other, and refreshes those tasks' last execution.
func (m *TaskManager) reconcileStaleRuns(ctx context.Context) {
	reconcileCtx, cancel := context.WithTimeout(ctx, historyWriteTimeout)
	defer cancel()
	keys, err := m.tracker.ReconcileStaleRuns(reconcileCtx, m.leaseStaleAfter)
	if err != nil {
		if ctx.Err() == nil {
			m.logger.WarnContext(ctx, "failed to reconcile stale task runs", "error", err)
		}
		return
	}
	for _, key := range keys {
		m.logger.WarnContext(ctx, "recorded an interrupted task run", "task", key)
	}
	slices.Sort(keys)
	for _, key := range slices.Compact(keys) {
		if w, err := m.getWorker(key); err == nil {
			readCtx, readCancel := context.WithTimeout(ctx, historyWriteTimeout)
			_ = m.reloadLastResult(readCtx, w)
			readCancel()
			w.notify()
		}
	}
}

func waitGroupWithTimeout(wg *sync.WaitGroup, timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// CancelTask requests cancellation of a running task.
func (m *TaskManager) CancelTask(key string) (TaskInfo, error) {
	w, err := m.getWorker(key)
	if err != nil {
		return TaskInfo{}, err
	}
	return w.requestCancel()
}

// GetTaskInfo returns the current state of a task.
func (m *TaskManager) GetTaskInfo(key string) TaskInfo {
	w, err := m.getWorker(key)
	if err != nil {
		return TaskInfo{}
	}
	return w.info()
}

// ListTasks returns info for all registered tasks, optionally including hidden ones.
func (m *TaskManager) ListTasks(includeHidden bool) []TaskInfo {
	return m.listTasks(func(w *taskWorker) bool { return includeHidden || !w.task.IsHidden() })
}

// ListRelevantTasks returns the non-hidden tasks an administrator can act on:
// it also omits library-scoped tasks that no existing library needs. If the
// library lookup fails, those tasks are listed.
func (m *TaskManager) ListRelevantTasks(ctx context.Context) []TaskInfo {
	m.mu.RLock()
	lookup := m.libraryTypes
	m.mu.RUnlock()

	scoped := lookup != nil
	var libraryTypes []string
	if scoped {
		types, err := lookup(ctx)
		if err != nil {
			m.logger.WarnContext(ctx, "listing library types for task list", "error", err)
			scoped = false
		}
		libraryTypes = types
	}
	return m.listTasks(func(w *taskWorker) bool {
		return !w.task.IsHidden() && (!scoped || servesAnyLibrary(w.task, libraryTypes))
	})
}

func (m *TaskManager) listTasks(include func(*taskWorker) bool) []TaskInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var infos []TaskInfo
	for _, w := range m.tasks {
		if !w.isRetired() && include(w) {
			infos = append(infos, w.info())
		}
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].Key < infos[j].Key })
	return infos
}

func isManualOnly(task Task) bool {
	manual, ok := task.(ManualOnlyTask)
	return ok && manual.ManualOnly()
}

func followsDefaultTriggers(task Task) bool {
	follower, ok := task.(DefaultFollowingTask)
	return ok && follower.FollowsDefaultTriggers()
}

func startSpread(task Task) time.Duration {
	spreader, ok := task.(StartSpreader)
	if !ok {
		return 0
	}
	return spreader.StartSpread()
}

func servesAnyLibrary(task Task, libraryTypes []string) bool {
	scopedTask, ok := task.(LibraryScopedTask)
	if !ok {
		return true
	}
	for _, libraryType := range libraryTypes {
		if scopedTask.ServesLibrary(libraryType) {
			return true
		}
	}
	return false
}

// UpdateTriggers replaces the triggers for a task.
func (m *TaskManager) UpdateTriggers(key string, triggerConfigs []TriggerConfig) error {
	w, err := m.getWorker(key)
	if err != nil {
		return err
	}
	w.scheduleMu.Lock()
	defer w.scheduleMu.Unlock()
	if w.isRetired() {
		return ErrTaskNotFound
	}
	if isManualOnly(w.task) && len(triggerConfigs) > 0 {
		return ErrTaskManualOnly
	}

	if err := m.triggerRepo.SetTriggers(context.Background(), key, triggerConfigs); err != nil {
		return err
	}

	w.setTriggers(triggerConfigs, m.triggerFactory, nil, false, true)
	w.notify()
	return nil
}

// GetSchedule reads the durable editor state rather than a live trigger snapshot.
// A DefaultFollowingTask with no saved schedule reports its DefaultTriggers at
// revision zero, the schedule it runs until one is saved. A
// SettingScheduledTask with a generated schedule reports the one it runs.
func (m *TaskManager) GetSchedule(ctx context.Context, key string) (Schedule, error) {
	w, err := m.getWorker(key)
	if err != nil {
		return Schedule{}, err
	}
	repo, ok := m.triggerRepo.(GuardedTriggerRepository)
	if !ok {
		return Schedule{}, fmt.Errorf("guarded task schedules unavailable")
	}
	schedule, err := repo.GetSchedule(ctx, key)
	if err == nil && schedule.Revision == 0 && followsDefaultTriggers(w.task) {
		schedule.Triggers = w.task.DefaultTriggers()
	}
	if err == nil {
		schedule.Triggers = w.effectiveTriggers(schedule)
	}
	return schedule, err
}

// UpdateSchedule persists under the original revision and installs that schedule
// on this process. Other running processes reload it only through
// ReloadSchedule, which the plugin task registry calls for plugin tasks.
func (m *TaskManager) UpdateSchedule(ctx context.Context, key string, expected int64, configs []TriggerConfig) (Schedule, error) {
	w, err := m.getWorker(key)
	if err != nil {
		return Schedule{}, err
	}
	if isManualOnly(w.task) && len(configs) > 0 {
		return Schedule{}, ErrTaskManualOnly
	}
	repo, ok := m.triggerRepo.(GuardedTriggerRepository)
	if !ok {
		return Schedule{}, fmt.Errorf("guarded task schedules unavailable")
	}
	w.scheduleMu.Lock()
	defer w.scheduleMu.Unlock()
	if w.isRetired() {
		return Schedule{}, ErrTaskNotFound
	}
	saved, err := repo.ReplaceSchedule(ctx, key, expected, configs)
	if err != nil {
		return Schedule{}, err
	}
	w.setTriggers(saved.Triggers, m.triggerFactory, nil, false, true)
	w.notify()
	return saved, nil
}

func (m *TaskManager) notifyTaskUpdated(info TaskInfo) {
	if m == nil {
		return
	}

	m.mu.RLock()
	observers := append([]Observer(nil), m.observers...)
	m.mu.RUnlock()
	for _, observer := range observers {
		observer.TaskUpdated(info)
	}
}

func (m *TaskManager) getWorker(key string) (*taskWorker, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	w, ok := m.tasks[key]
	if !ok || w.isRetired() {
		return nil, ErrTaskNotFound
	}
	return w, nil
}

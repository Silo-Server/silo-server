package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

// TaskKey is the backup task's key.
const TaskKey = "backup"

// Task runs the nightly backup and "Back up now". Every API server registers
// it and fires the same daily trigger; the subsystem lock lets one of them
// back up, and the others record a skip.
type Task struct {
	service *Service
}

// NewTask wraps service as a taskmanager task.
func NewTask(service *Service) *Task { return &Task{service: service} }

func (t *Task) Key() string  { return TaskKey }
func (t *Task) Name() string { return "Back Up Server" }
func (t *Task) Description() string {
	return "Backs up the database and uploaded files to the backup destination, then deletes backups beyond the configured count"
}
func (t *Task) Category() taskmanager.TaskCategory { return taskmanager.TaskCategorySystem }
func (t *Task) IsHidden() bool                     { return false }

// KeepScheduledInQuietMode leaves the nightly decision to backup.enabled.
func (*Task) KeepScheduledInQuietMode() bool { return true }

// DefaultTriggers runs daily at backup.time. SyncSchedule keeps a stored
// schedule on the setting afterwards.
func (t *Task) DefaultTriggers() []taskmanager.TriggerConfig {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return scheduleFor(t.service.backupTime(ctx))
}

// ShouldRun gates scheduled runs on backup.enabled. "Back up now" runs either
// way.
func (t *Task) ShouldRun(ctx context.Context) (bool, error) {
	if t.service.opts.Settings == nil {
		return true, nil
	}
	raw, err := t.service.opts.Settings.Get(ctx, config.BackupEnabledSettingKey)
	if err != nil {
		return false, err
	}
	return config.AdminSettingEnabled(config.BackupEnabledSettingKey, raw), nil
}

func (t *Task) Execute(ctx context.Context, progress taskmanager.ProgressReporter) error {
	result, err := t.service.RunTask(ctx, progress.Report)
	data, _ := json.Marshal(result)
	progress.SetResultData(data)
	if err != nil {
		return err
	}
	switch {
	case result.Skipped != "":
		progress.Report(100, strings.ToUpper(result.Skipped[:1])+result.Skipped[1:])
	case result.Status == StatusCompleteWithWarnings:
		progress.Report(100, fmt.Sprintf("Backed up %s; %d referenced files were missing", result.ID, len(result.MissingBlobs)))
	}
	return nil
}

// backupTime is readBackupTime for the task's default trigger, which cannot
// fail: a setting it cannot read is the default. SyncSchedule replaces it
// once the setting can be read.
func (s *Service) backupTime(ctx context.Context) string {
	at, err := s.readBackupTime(ctx)
	if err != nil {
		return config.DefaultBackupTime
	}
	return at
}

// readBackupTime is backup.time as HH:MM. An unset or invalid value is the
// default; a read that failed is an error.
func (s *Service) readBackupTime(ctx context.Context) (string, error) {
	raw, err := s.readSetting(ctx, config.BackupTimeSettingKey)
	if err != nil {
		return "", err
	}
	hour, minute, ok := config.ParseBackupTime(raw)
	if !ok {
		return config.DefaultBackupTime, nil
	}
	return fmt.Sprintf("%02d:%02d", hour, minute), nil
}

// nightlySlot is the scheduled time a nightly run at now belongs to: the
// latest backup.time (HH:MM) at or before now, on the wall clock of loc,
// the zone the daily trigger fires in (Options.Location, time.Local
// unless set). prev is the previous night's slot: backup.time on the
// calendar day before slot's. Both come from their own date, because
// time.Date moves a backup.time the clocks skip on the spring-forward night
// (02:30 in New York becomes 01:30 EST), and a day before that moved slot
// would land before the previous night's backup (#4707).
func nightlySlot(now time.Time, at string, loc *time.Location) (slot, prev time.Time) {
	hour, minute, ok := config.ParseBackupTime(at)
	if !ok {
		hour, minute, _ = config.ParseBackupTime(config.DefaultBackupTime)
	}
	local := now.In(loc)
	year, month, day := local.Date()
	slot = time.Date(year, month, day, hour, minute, 0, 0, loc)
	if slot.After(local) {
		day--
		slot = time.Date(year, month, day, hour, minute, 0, 0, loc)
	}
	return slot, time.Date(year, month, day-1, hour, minute, 0, 0, loc)
}

// slotBackedUp reports whether a scheduled backup already succeeded for the
// night after prev, on any server: a recorded slot after prev, this server's
// previous slot (see nightlySlot; on a daylight saving change consecutive
// slots are 23 or 25 hours apart, and each night is still backed up).
// Servers in different time zones compute different slots for one night,
// and another zone's slot for the same night lands after this server's
// previous one, so the later server skips; a mismatch, or a backup.time
// moved earlier, at worst skips one night's run and never takes a second
// copy. A failed nightly records no slot, so the next server still tries.
func (s *Service) slotBackedUp(ctx context.Context, prev time.Time) (bool, error) {
	if s.opts.Status == nil {
		return false, nil
	}
	rec, err := s.opts.Status.Read(ctx)
	if err != nil {
		return false, fmt.Errorf("reading the latest nightly backup: %w", err)
	}
	return slotDone(rec.LastNightlySlot, prev), nil
}

// slotDone is slotBackedUp's rule for the latest recorded slot.
func slotDone(last *time.Time, prev time.Time) bool {
	return last != nil && last.After(prev)
}

// anyTimeCutoff is the latest previous-night slot (nightlySlot's prev) over
// every possible backup.time: a slot recorded after it covers tonight
// whatever the setting says (slotBackedUp). A fixed duration before now would
// not do: a day lasts 22 hours where the offset moves by two
// (Antarctica/Troll).
func anyTimeCutoff(now time.Time, loc *time.Location) time.Time {
	var cutoff time.Time
	for minute := range 24 * 60 {
		_, prev := nightlySlot(now, fmt.Sprintf("%02d:%02d", minute/60, minute%60), loc)
		if prev.After(cutoff) {
			cutoff = prev
		}
	}
	return cutoff
}

func scheduleFor(at string) []taskmanager.TriggerConfig {
	return []taskmanager.TriggerConfig{{Type: taskmanager.TriggerTypeDaily, TimeOfDay: at}}
}

// ScheduleManager is the part of the task manager SyncSchedule needs.
type ScheduleManager interface {
	GetTaskInfo(key string) taskmanager.TaskInfo
	UpdateTriggers(key string, triggers []taskmanager.TriggerConfig) error
}

// SyncSchedule points the backup task's trigger at backup.time. The setting
// is the one place the time is edited; main calls this at startup, on every
// settings change and every ten minutes, on each server. A trigger already at
// that time is left armed. A backup.time it cannot read leaves
// the trigger as it is: moving it to the default would run every nightly
// backup at that time until the next sync.
func (s *Service) SyncSchedule(ctx context.Context, mgr ScheduleManager) error {
	at, err := s.readBackupTime(ctx)
	if err != nil {
		return fmt.Errorf("backup schedule left unchanged: %w", err)
	}
	want := scheduleFor(at)
	if slices.Equal(mgr.GetTaskInfo(TaskKey).Triggers, want) {
		return nil
	}
	return mgr.UpdateTriggers(TaskKey, want)
}

// lockScheduled takes the lock for a run the task manager started: a
// manual one, or the nightly one, which skips when the lock is held or
// another server already backed up its slot. A nil run is a skip or an
// error.
func (s *Service) lockScheduled(ctx context.Context) (*pendingRun, RunResult, error) {
	kind := KindNightly
	if taskmanager.StartedManually(ctx) {
		kind = KindManual
	}
	held, err := s.opts.Locker.TryLock(ctx)
	if errors.Is(err, ErrBusy) {
		return nil, RunResult{Skipped: SkippedBusy}, nil
	}
	if err != nil {
		return nil, RunResult{}, err
	}
	if kind != KindNightly {
		return &pendingRun{held: held, kind: kind}, RunResult{}, nil
	}
	// Every API server fires the trigger; under the lock, the first to finish
	// the slot's backup leaves the others nothing to do. The run records this
	// slot, so moving backup.time while it runs cannot leave tonight open for
	// a second copy.
	at, readErr := s.readBackupTime(ctx)
	if readErr != nil {
		// Without backup.time the slot is unknown, and the default time would
		// name another one, which could skip tonight or leave it open for
		// another server. A slot recorded after anyTimeCutoff means tonight is
		// done whatever the setting says; otherwise the run fails
		// (failAdmission).
		if done, err := s.slotBackedUp(ctx, anyTimeCutoff(s.opts.Now(), s.opts.Location)); err == nil && done {
			slog.WarnContext(ctx, "skipping a nightly backup that already ran tonight, though backup.time could not be read", "component", "backup", "error", readErr)
			held.Release(context.WithoutCancel(ctx))
			return nil, RunResult{Skipped: SkippedAlreadyDone}, nil
		}
		return nil, RunResult{}, s.failAdmission(ctx, held, kind, readErr)
	}
	slot, prev := nightlySlot(s.opts.Now(), at, s.opts.Location)
	done, err := s.slotBackedUp(ctx, prev)
	if err != nil || done {
		held.Release(context.WithoutCancel(ctx))
		if err != nil {
			return nil, RunResult{}, err
		}
		return nil, RunResult{Skipped: SkippedAlreadyDone}, nil
	}
	return &pendingRun{held: held, kind: kind, slot: slot}, RunResult{}, nil
}

// failAdmission ends a scheduled run lockScheduled could not admit, such as
// one whose backup.time could not be read, and releases held. It is published
// as a failed run in backup status, with no nightly slot, so neither a later
// run that night nor another server takes it as done; cause fails the task.
func (s *Service) failAdmission(ctx context.Context, held Held, kind Kind, cause error) error {
	defer held.Release(context.WithoutCancel(ctx))
	started := s.opts.Now()
	id := FolderName(started, kind)
	op := s.beginOperation(ctx, held, ActiveOperation{Operation: OperationBackup, BackupID: id, Kind: kind, StartedAt: started})
	op.end(ctx, &LastRun{ID: id, Kind: kind, StartedAt: started, FinishedAt: s.opts.Now(), Status: RunFailed, Error: cause.Error()})
	return cause
}

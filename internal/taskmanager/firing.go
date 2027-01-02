package taskmanager

import (
	"context"
	"time"
)

// ClusterFiringTask marks a task that every API server schedules but that
// must run once per scheduled firing across them. Before a trigger runs it,
// the manager claims the firing through its FiringClaims; a server that loses
// the claim skips the firing and rearms. Manual runs never claim.
type ClusterFiringTask interface {
	ClaimsFirings() bool
}

// EveryStartupTask marks a ClusterFiringTask whose startup triggers run
// without a claim, on every server that starts. A startup claim holds for
// StartupClaimWindow and any claim of the task counts, so with one a server
// restarted soon after a scheduled run would skip its startup run.
type EveryStartupTask interface {
	RunsEveryStartup() bool
}

// FiringRequirements are checked under the task claim lock. A default
// interval still requires an unsaved schedule after the timer rearms.
type FiringRequirements struct {
	Unsaved  bool
	NeverRun bool
}

// FiringClaims records which process runs a scheduled firing.
type FiringClaims interface {
	// ClaimFiring records a claim for the task at slot and reports true,
	// unless a claim for the task at slot, one taken within window of due
	// or of now, or one whose own firing was due within window of due,
	// already exists. due is when the firing was scheduled, so servers that
	// reach the claim late, the winner included, are still measured from
	// the firing they serve. Claims of one task are serialized, so of any set
	// of calls that would conflict exactly one reports true. A stale firing
	// that no longer meets its schedule or history requirements loses.
	ClaimFiring(ctx context.Context, key string, slot time.Time, window time.Duration, due time.Time, requirements FiringRequirements) (bool, error)
}

// StartupClaimWindow is how long a startup firing's claim keeps other
// servers' startup firings of the task from running: API servers of one
// cluster start, or register a new task, within it, so a startup trigger runs
// once per cluster start rather than once per server.
const StartupClaimWindow = 10 * time.Minute

// FiringSlot is the cluster-wide identity of a firing of trigger at firedAt,
// the same on every server whose clock and time zone agree, and the window in
// which an earlier claim of the task also covers it. ok is false when the
// trigger names no slot every server would agree on (a malformed time of day,
// an interval that isn't positive, an unknown type, or no trigger at all): a
// claim keyed on firedAt alone could be won on several servers.
//
//   - daily and weekly: the scheduled instant nearest firedAt, so a start
//     spread or a late timer still names the firing it serves; no window.
//   - interval: firedAt truncated to the interval, plus a window of the
//     interval less a tenth (at most a minute) for timing slack, so two
//     servers whose timers straddle a slot boundary still run once, and a
//     server that lost a claim and rearmed waits a whole interval.
//   - startup: firedAt, with StartupClaimWindow.
func FiringSlot(trigger TriggerConfig, firedAt time.Time) (slot time.Time, window time.Duration, ok bool) {
	switch trigger.Type {
	case TriggerTypeDaily:
		slot, ok = nearestSlot(firedAt, trigger.TimeOfDay, 1, firedAt.Weekday())
		return slot, 0, ok
	case TriggerTypeWeekly:
		slot, ok = nearestSlot(firedAt, trigger.TimeOfDay, 7, time.Weekday(trigger.DayOfWeek))
		return slot, 0, ok
	case TriggerTypeInterval:
		interval := time.Duration(trigger.IntervalMs) * time.Millisecond
		if interval <= 0 {
			return time.Time{}, 0, false
		}
		return firedAt.Truncate(interval), interval - min(interval/10, time.Minute), true
	case TriggerTypeStartup:
		return firedAt, StartupClaimWindow, true
	default:
		return time.Time{}, 0, false
	}
}

// nearestSlot is the instant at timeOfDay on weekday nearest at, in at's
// location, for a schedule that repeats every periodDays days. ok is false
// for a time of day that doesn't parse.
func nearestSlot(at time.Time, timeOfDay string, periodDays int, weekday time.Weekday) (time.Time, bool) {
	clock, err := time.Parse("15:04", timeOfDay)
	if err != nil {
		return time.Time{}, false
	}
	days := int(weekday) - int(at.Weekday())
	best := WallClock(at, days, clock.Hour(), clock.Minute())
	for _, offset := range []int{-periodDays, periodDays} {
		other := WallClock(at, days+offset, clock.Hour(), clock.Minute())
		if other.Sub(at).Abs() < best.Sub(at).Abs() {
			best = other
		}
	}
	return best, true
}

// WallClock is hour:minute in now's location on the calendar day days after
// now's date. time.Date moves a time that a daylight-saving change skips by
// the gap's length, forward or back (Go doesn't say which). Moved back, it
// lands before the clocks change, on the previous day for a change at
// midnight, so WallClock returns the moment the clocks jump instead. A
// skipped time therefore runs at or after the jump, and never before
// time.Date's instant, which is the backup task's nightly slot for it. The
// daily and weekly triggers fire at this instant and FiringSlot names it, so
// two times of day share a slot only if they fire together.
func WallClock(now time.Time, days, hour, minute int) time.Time {
	slot := time.Date(now.Year(), now.Month(), now.Day()+days, hour, minute, 0, 0, now.Location())
	asked := time.Date(now.Year(), now.Month(), now.Day()+days, hour, minute, 0, 0, time.UTC)
	got := time.Date(slot.Year(), slot.Month(), slot.Day(), slot.Hour(), slot.Minute(), 0, 0, time.UTC)
	if got.Before(asked) {
		_, jump := slot.ZoneBounds()
		return jump
	}
	return slot
}

func claimsFiring(task Task, trigger TriggerConfig) bool {
	if claimer, ok := task.(ClusterFiringTask); !ok || !claimer.ClaimsFirings() {
		return false
	}
	if trigger.Type != TriggerTypeStartup {
		return true
	}
	every, ok := task.(EveryStartupTask)
	return !ok || !every.RunsEveryStartup()
}

// SetFiringClaims sets where ClusterFiringTask firings are claimed. With
// none, such a task runs every firing, as on a single server.
func (m *TaskManager) SetFiringClaims(claims FiringClaims) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.firingClaims = claims
}

// claimFiring reports whether this process runs a firing of w's task by
// fired. A claim that cannot be recorded fails closed: no server may be sure
// it won, so this one skips the firing.
func (m *TaskManager) claimFiring(ctx context.Context, w *taskWorker, fired Trigger) bool {
	trigger := fired.Config()
	if !claimsFiring(w.task, trigger) {
		return true
	}
	m.mu.RLock()
	claims := m.firingClaims
	m.mu.RUnlock()
	if claims == nil {
		return true
	}
	firedAt := time.Now()
	// A timer that wakes late (a paused process, a clock jump) still names
	// the firing it was armed for, not the slot of the late wake-up, which
	// another server's claim window may no longer cover. A due time in the
	// future means a run rearmed the trigger since it fired; keep the
	// wake-up. A startup trigger has no due time.
	if due := fired.NextRunTime(); !due.IsZero() && !due.After(firedAt) {
		firedAt = due
	}
	w.mu.RLock()
	base, unsaved := w.firstDefaultBase, w.unsavedInterval
	w.mu.RUnlock()
	firstDefault := trigger.Type == TriggerTypeInterval && !base.IsZero()
	if firstDefault {
		firedAt = base.Add(time.Duration(trigger.IntervalMs) * time.Millisecond)
	}
	slot, window, ok := FiringSlot(trigger, firedAt)
	if !ok {
		// Its slot isn't one every server would compute: running here
		// could repeat on another server, so skip.
		m.logger.WarnContext(ctx, "scheduled task firing has no cluster-wide slot; skipping it",
			"task", w.task.Key(), "trigger", trigger.Type)
		return false
	}
	// A waiting claim holds this worker's admission lock. Bound how long a
	// database stall can delay a task edit or retirement.
	claimCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	requirements := FiringRequirements{Unsaved: unsaved && trigger.Type == TriggerTypeInterval, NeverRun: firstDefault}
	if validator, ok := w.task.(DefaultTriggerValidator); ok && requirements.Unsaved {
		current, err := validator.DefaultTriggerCurrent(claimCtx, trigger)
		if err != nil {
			m.logger.WarnContext(ctx, "checking plugin task default failed; skipping firing", "task", w.task.Key(), "error", err)
			return false
		}
		if !current {
			return false
		}
	}
	won, err := claims.ClaimFiring(claimCtx, w.task.Key(), slot, window, firedAt, requirements)
	if err != nil {
		m.logger.WarnContext(ctx, "claiming scheduled task firing failed; skipping it",
			"task", w.task.Key(), "error", err)
		return false
	}
	if !won {
		m.logger.DebugContext(ctx, "scheduled task firing skipped",
			"task", w.task.Key(), "slot", slot)
	}
	return won
}

// reloadLastResult reads w's latest run from history, keeping the run w
// already holds when that one is newer. Startup loads the last result with it,
// and it runs again after another server took w's firing: only local runs
// update lastResult, so without this a server that keeps losing claims shows
// the run it loaded at startup as the task's last execution. It returns the
// history read's error.
func (m *TaskManager) reloadLastResult(ctx context.Context, w *taskWorker) error {
	latest, err := m.historyRepo.GetLatest(ctx, w.task.Key())
	if err != nil || latest == nil {
		return err
	}
	w.mu.Lock()
	if w.lastResult == nil || latest.CompletedAt.After(w.lastResult.CompletedAt) {
		w.lastResult = latest
	}
	w.mu.Unlock()
	return nil
}

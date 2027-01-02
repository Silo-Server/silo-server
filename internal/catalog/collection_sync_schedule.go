package catalog

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/Silo-Server/silo-server/internal/cronspec"
)

// ErrScheduleNeverRuns reports a well-formed cron expression no date matches.
var ErrScheduleNeverRuns = errors.New("no date matches this schedule")

// ParseCronExpression validates a cron expression string.
// It accepts the standard 5-field format: minute hour dom month dow, with an
// optional TZ= or CRON_TZ= prefix naming the zone the schedule runs in. It
// refuses a schedule no date matches, such as February 31, with
// ErrScheduleNeverRuns.
func ParseCronExpression(expr string) error {
	sched, err := cronspec.FiveField.Parse(expr)
	if err != nil {
		return fmt.Errorf("invalid cron expression: %w", err)
	}
	if sched.Next(time.Now()).IsZero() {
		return fmt.Errorf("invalid cron expression: %w", ErrScheduleNeverRuns)
	}
	return nil
}

// computeNextSyncAt parses a cron expression and returns the next scheduled
// time after now, with a small random jitter (0-15 minutes) to prevent
// thundering herd when many collections share the same schedule.
// Returns nil if the schedule is nil, empty or never runs.
func computeNextSyncAt(schedule *string) *time.Time {
	if schedule == nil || *schedule == "" {
		return nil
	}
	return ComputeNextSyncAtFrom(*schedule, time.Now())
}

// ComputeNextSyncAtFrom parses a cron expression and returns the next
// scheduled time after the given reference time, with a small random jitter
// (0-15 minutes) to prevent thundering herd on subsequent cycles. The
// expression is evaluated on the node's local clock (time.Local), whatever
// zone after is in, unless a TZ= or CRON_TZ= prefix names another zone. The
// result keeps after's location. It is nil when the expression is invalid or
// never runs.
func ComputeNextSyncAtFrom(schedule string, after time.Time) *time.Time {
	sched, err := cronspec.FiveField.Parse(schedule)
	if err != nil {
		return nil
	}
	next := sched.Next(after.In(time.Local))
	if next.IsZero() {
		return nil
	}
	jitter := time.Duration(rand.IntN(15*60)) * time.Second
	next = next.In(after.Location()).Add(jitter)
	return &next
}

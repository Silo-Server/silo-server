package taskmanager

import (
	"math"
	"slices"
	"time"
)

// TriggerType identifies the kind of schedule trigger.
type TriggerType string

const (
	TriggerTypeInterval TriggerType = "interval"
	TriggerTypeDaily    TriggerType = "daily"
	TriggerTypeWeekly   TriggerType = "weekly"
	TriggerTypeStartup  TriggerType = "startup"
)

// TriggerConfig is the serializable trigger configuration stored in the database
// and exposed via the API.
type TriggerConfig struct {
	Type         TriggerType `json:"type"`
	IntervalMs   int64       `json:"interval_ms,omitempty"`
	TimeOfDay    string      `json:"time_of_day,omitempty"`
	DayOfWeek    int         `json:"day_of_week,omitempty"`
	MaxRuntimeMs int64       `json:"max_runtime_ms,omitempty"`
}

// Only intervals need a reliable run or registration time to start.
func hasInterval(configs []TriggerConfig) bool {
	return slices.ContainsFunc(configs, func(c TriggerConfig) bool { return c.Type == TriggerTypeInterval })
}

// Normalized keeps the fields Type reads, and MaxRuntimeMs: IntervalMs for
// interval, TimeOfDay for daily and weekly, DayOfWeek for weekly. The task
// schedule store keeps day_of_week only on weekly triggers, so comparing
// normalized configs compares what fires.
func (c TriggerConfig) Normalized() TriggerConfig {
	out := TriggerConfig{Type: c.Type, MaxRuntimeMs: c.MaxRuntimeMs}
	switch c.Type {
	case TriggerTypeInterval:
		out.IntervalMs = c.IntervalMs
	case TriggerTypeDaily:
		out.TimeOfDay = c.TimeOfDay
	case TriggerTypeWeekly:
		out.TimeOfDay, out.DayOfWeek = c.TimeOfDay, c.DayOfWeek
	}
	return out
}

// MaxRuntime is the limit on each run this trigger starts, or 0 for none. The
// v1 route and plugin manifests accept any int64, so a value too large for a
// time.Duration counts as no limit instead of wrapping to a tiny or negative one.
func (c TriggerConfig) MaxRuntime() time.Duration {
	if c.MaxRuntimeMs <= 0 || c.MaxRuntimeMs > int64(math.MaxInt64/time.Millisecond) {
		return 0
	}
	return time.Duration(c.MaxRuntimeMs) * time.Millisecond
}

// Trigger is a live scheduling trigger that fires on a channel.
type Trigger interface {
	Start(lastResult *ExecutionResult)
	Stop()
	NextRunTime() time.Time
	Config() TriggerConfig
	C() <-chan struct{}
}

// SpreadableTrigger is a trigger that accepts its task's start spread. The
// manager sets it before Start.
type SpreadableTrigger interface {
	SetStartSpread(spread time.Duration)
}

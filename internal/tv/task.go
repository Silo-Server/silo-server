package tv

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

// ScheduleTaskKey is the task manager key of ScheduleTask.
const ScheduleTaskKey = "build_tv_schedules"

// ScheduleTask keeps every scheduled channel's timeline materialized for the
// window around now. Every API server schedules it and one runs each firing
// (ClaimsFirings); a run that dies part-way leaves whole channels done or
// untouched, and the next firing finishes the rest. It does nothing while TV
// channels are turned off.
type ScheduleTask struct {
	settings     *SettingsReader
	materializer *Materializer
	events       *Events
}

// NewScheduleTask builds timelines through materializer. events, which may
// be nil, is told which channels' guides a run changed.
func NewScheduleTask(settings *SettingsReader, materializer *Materializer, events *Events) *ScheduleTask {
	return &ScheduleTask{settings: settings, materializer: materializer, events: events}
}

func (t *ScheduleTask) Key() string { return ScheduleTaskKey }

// Name and Description are not shown: the task is hidden until the feature
// has an interface label.
func (t *ScheduleTask) Name() string        { return "Build TV Schedules" }
func (t *ScheduleTask) Description() string { return "Builds the timelines of scheduled TV channels." }
func (t *ScheduleTask) Category() taskmanager.TaskCategory {
	return taskmanager.TaskCategoryLibrary
}
func (t *ScheduleTask) IsHidden() bool { return true }

// DefaultTriggers runs the task at startup and every hour. The window
// reaches 14 days ahead, so the interval only bounds how long a hole left by
// a removed file stays open.
func (t *ScheduleTask) DefaultTriggers() []taskmanager.TriggerConfig {
	return []taskmanager.TriggerConfig{
		{Type: taskmanager.TriggerTypeStartup},
		{Type: taskmanager.TriggerTypeInterval, IntervalMs: time.Hour.Milliseconds()},
	}
}

// ClaimsFirings makes each scheduled firing run on one API server.
func (t *ScheduleTask) ClaimsFirings() bool { return true }

// ShouldRun skips scheduled firings while TV channels are turned off, so
// they leave no run history.
func (t *ScheduleTask) ShouldRun(ctx context.Context) (bool, error) {
	return t.settings.Enabled(ctx)
}

func (t *ScheduleTask) Execute(ctx context.Context, progress taskmanager.ProgressReporter) error {
	enabled, err := t.settings.Enabled(ctx)
	if err != nil || !enabled {
		return err
	}
	// Turned off part way, the run stops: that is not a failure of the run.
	changed, err := t.materializer.MaterializeAllWhile(ctx, t.settings.Enabled)
	if errors.Is(err, ErrTVDisabled) {
		err = nil
	}
	// One cue for the run, whatever failed: the channels in changed were
	// written.
	t.events.ScheduleChanged(ctx, changed)
	data, _ := json.Marshal(map[string]int{"channels_changed": len(changed)}) // a map of ints always encodes
	progress.SetResultData(data)
	return err
}

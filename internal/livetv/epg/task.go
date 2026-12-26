package epg

import (
	"context"
	"encoding/json"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

// PruneTaskKey is the task manager key of PruneTask.
const PruneTaskKey = "prune_tv_live_guide"

// PruneTask deletes the guide rows of live channels that ended more than
// livetv.GuidePast ago (Publisher.Prune), when the server starts and every
// livetv.GuidePruneInterval. Every API server schedules it and one runs each
// firing (ClaimsFirings). It does nothing while live channels are turned off.
type PruneTask struct {
	Publisher *Publisher
	// Enabled is livetv.Parts.LiveEnabled; nil counts as off.
	Enabled func(context.Context) (bool, error)
	// Now is the task's clock; time.Now unless a test sets it.
	Now func() time.Time
}

var (
	_ taskmanager.Task                     = (*PruneTask)(nil)
	_ taskmanager.ClusterFiringTask        = (*PruneTask)(nil)
	_ taskmanager.ScheduledConditionalTask = (*PruneTask)(nil)
)

func (t *PruneTask) Key() string { return PruneTaskKey }

// Name and Description are not shown: the task is hidden, as the scheduled
// channels' task is.
func (t *PruneTask) Name() string { return "Clean Up Live Guide" }
func (t *PruneTask) Description() string {
	return "Removes old guide rows of live TV channels."
}
func (t *PruneTask) Category() taskmanager.TaskCategory { return taskmanager.TaskCategoryLibrary }
func (t *PruneTask) IsHidden() bool                     { return true }

func (t *PruneTask) DefaultTriggers() []taskmanager.TriggerConfig {
	return []taskmanager.TriggerConfig{
		{Type: taskmanager.TriggerTypeStartup},
		{Type: taskmanager.TriggerTypeInterval, IntervalMs: livetv.GuidePruneInterval.Milliseconds()},
	}
}

func (t *PruneTask) ClaimsFirings() bool { return true }

func (t *PruneTask) ShouldRun(ctx context.Context) (bool, error) { return t.enabled(ctx) }

func (t *PruneTask) enabled(ctx context.Context) (bool, error) {
	if t.Enabled == nil {
		return false, nil
	}
	return t.Enabled(ctx)
}

func (t *PruneTask) Execute(ctx context.Context, progress taskmanager.ProgressReporter) error {
	on, err := t.enabled(ctx)
	if err != nil || !on {
		return err
	}
	now := time.Now()
	if t.Now != nil {
		now = t.Now()
	}
	pruned, err := t.Publisher.Prune(ctx, now)
	data, _ := json.Marshal(map[string]int{"pruned": pruned}) // a map of ints always encodes
	progress.SetResultData(data)
	return err
}

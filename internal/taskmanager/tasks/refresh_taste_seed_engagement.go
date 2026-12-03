package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Silo-Server/silo-server/internal/recommendations"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

// TasteSeedEngagementRefresher recounts the engagement the taste-seed picker
// ranks by. Satisfied by *recommendations.Repo.
type TasteSeedEngagementRefresher interface {
	RefreshTasteSeedEngagement(ctx context.Context) (recommendations.TasteSeedEngagementRefresh, error)
}

// tasteSeedEngagementInterval is how often the picker's engagement counts are
// refreshed, and so about the most they lag viewing.
const tasteSeedEngagementInterval = 15 * 60 * 1000

// RefreshTasteSeedEngagementTask recounts, for the "Pick what you love"
// picker, how many profiles watched each title recently. Every API server
// schedules it and one runs each firing.
type RefreshTasteSeedEngagementTask struct {
	refresher TasteSeedEngagementRefresher
}

// NewRefreshTasteSeedEngagementTask creates a new RefreshTasteSeedEngagementTask.
func NewRefreshTasteSeedEngagementTask(refresher TasteSeedEngagementRefresher) *RefreshTasteSeedEngagementTask {
	return &RefreshTasteSeedEngagementTask{refresher: refresher}
}

func (t *RefreshTasteSeedEngagementTask) Key() string { return "refresh_taste_seed_engagement" }
func (t *RefreshTasteSeedEngagementTask) Name() string {
	return "Refresh Taste Picker Ranking"
}
func (t *RefreshTasteSeedEngagementTask) Description() string {
	return "Counts how many profiles watched each title in the last 180 days, which orders the titles offered in Pick what you love"
}

func (t *RefreshTasteSeedEngagementTask) Category() taskmanager.TaskCategory {
	return taskmanager.TaskCategorySystem
}

func (t *RefreshTasteSeedEngagementTask) IsHidden() bool { return true }

// ClaimsFirings makes each scheduled firing run on one server only.
func (t *RefreshTasteSeedEngagementTask) ClaimsFirings() bool { return true }

func (t *RefreshTasteSeedEngagementTask) DefaultTriggers() []taskmanager.TriggerConfig {
	return []taskmanager.TriggerConfig{
		{Type: taskmanager.TriggerTypeStartup},
		{Type: taskmanager.TriggerTypeInterval, IntervalMs: tasteSeedEngagementInterval},
	}
}

func (t *RefreshTasteSeedEngagementTask) Execute(ctx context.Context, progress taskmanager.ProgressReporter) error {
	if t.refresher == nil {
		return errors.New("taste picker ranking refresh: refresher not configured")
	}
	progress.Report(0, "Counting recent viewing")
	result, err := t.refresher.RefreshTasteSeedEngagement(ctx)
	if err != nil {
		return fmt.Errorf("taste picker ranking refresh: %w", err)
	}
	data, _ := json.Marshal(result)
	progress.SetResultData(data)
	progress.Report(100, "Taste picker ranking refreshed")
	return nil
}

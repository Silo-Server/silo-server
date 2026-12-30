package tasks

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

// leftoverCollectionCleaner deletes the collections that outlived the row they
// were made for; *sections.CollectionCleaner satisfies it.
type leftoverCollectionCleaner interface {
	CleanUpLeftovers(ctx context.Context) (int, error)
}

// SectionCollectionCleanupTask deletes the collections of rows that are gone.
// Deleting a row cleans up at once, but not a collection a profile still
// showed then, or one a restart left behind.
type SectionCollectionCleanupTask struct {
	collections leftoverCollectionCleaner
}

// NewSectionCollectionCleanupTask creates the maintenance step for the
// collections of deleted rows.
func NewSectionCollectionCleanupTask(collections leftoverCollectionCleaner) *SectionCollectionCleanupTask {
	return &SectionCollectionCleanupTask{collections: collections}
}

func (t *SectionCollectionCleanupTask) Key() string  { return "cleanup_section_collections" }
func (t *SectionCollectionCleanupTask) Name() string { return "Cleanup Unused Section Collections" }
func (t *SectionCollectionCleanupTask) Description() string {
	return "Deletes collections made for a section that no page shows anymore"
}
func (t *SectionCollectionCleanupTask) Category() taskmanager.TaskCategory {
	return taskmanager.TaskCategorySystem
}
func (t *SectionCollectionCleanupTask) IsHidden() bool { return false }

// DefaultTriggers is empty: the step runs with database maintenance.
func (t *SectionCollectionCleanupTask) DefaultTriggers() []taskmanager.TriggerConfig { return nil }

func (t *SectionCollectionCleanupTask) Execute(ctx context.Context, progress taskmanager.ProgressReporter) error {
	deleted, err := t.collections.CleanUpLeftovers(ctx)
	if data, marshalErr := json.Marshal(map[string]int{"deleted": deleted}); marshalErr == nil {
		progress.SetResultData(data)
	}
	if err != nil {
		return err
	}
	progress.Report(100, fmt.Sprintf("Deleted %d unused section collections", deleted))
	return nil
}

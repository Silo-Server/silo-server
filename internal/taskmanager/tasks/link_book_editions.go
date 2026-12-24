package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/bookworks"
	"github.com/Silo-Server/silo-server/internal/librarykind"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

// linkBookEditionsAdvisoryLock spells "SILOBOOK".
const linkBookEditionsAdvisoryLock int64 = 0x53494C4F424F4F4B

type bookUpgrade interface {
	Needed(ctx context.Context) (bool, error)
	Run(ctx context.Context, everything bool, report func(done, total int)) (bookworks.UpgradeResult, error)
}

// LinkBookEditionsTask gives every audiobook and ebook without a book its book.
// Scans do that for what they add. This covers the editions from before the
// update that introduced books, those of a restored older backup, and the rare
// one whose link failed.
//
// It runs shortly after a server starts and then hourly, and only when
// something is left to do. The hourly run takes over from a server that stopped
// halfway while others keep running. Every API process runs the task manager,
// so an advisory lock lets one server do the work. A manual run goes through
// the editions that have a book as well.
type LinkBookEditionsTask struct {
	upgrade bookUpgrade
	lock    advisoryClusterLock
}

func NewLinkBookEditionsTask(pool *pgxpool.Pool, upgrade bookUpgrade) *LinkBookEditionsTask {
	return &LinkBookEditionsTask{
		upgrade: upgrade,
		lock:    advisoryClusterLock{pool: pool, key: linkBookEditionsAdvisoryLock, name: "book edition links"},
	}
}

func (t *LinkBookEditionsTask) Key() string  { return "link_book_editions" }
func (t *LinkBookEditionsTask) Name() string { return "Group Book Editions" }
func (t *LinkBookEditionsTask) Description() string {
	return "Groups the audiobooks and ebooks of one title into one book. Runs after an update or a restored backup, and picks up where it stopped. Run it manually to check every book again."
}
func (t *LinkBookEditionsTask) Category() taskmanager.TaskCategory {
	return taskmanager.TaskCategoryLibrary
}
func (t *LinkBookEditionsTask) IsHidden() bool { return false }
func (t *LinkBookEditionsTask) ServesLibrary(libraryType string) bool {
	return librarykind.IsBooks(libraryType)
}
func (t *LinkBookEditionsTask) DefaultTriggers() []taskmanager.TriggerConfig {
	return []taskmanager.TriggerConfig{
		{Type: taskmanager.TriggerTypeStartup},
		{Type: taskmanager.TriggerTypeInterval, IntervalMs: int64(time.Hour / time.Millisecond)},
	}
}

func (t *LinkBookEditionsTask) ShouldRun(ctx context.Context) (bool, error) {
	return t.upgrade.Needed(ctx)
}

func (t *LinkBookEditionsTask) Execute(ctx context.Context, progress taskmanager.ProgressReporter) error {
	progress.Report(0, "Looking for audiobooks and ebooks without a book")
	var result bookworks.UpgradeResult
	held, err := t.lock.Run(ctx, func(ctx context.Context) (err error) {
		result, err = t.upgrade.Run(ctx, taskmanager.StartedManually(ctx), func(done, total int) {
			progress.Report(100*float64(done)/float64(max(total, 1)), fmt.Sprintf("Grouped %d of %d audiobooks and ebooks", done, total))
		})
		return err
	})
	data, _ := json.Marshal(result)
	progress.SetResultData(data)
	if !held && (err == nil || errors.Is(err, context.Canceled)) {
		progress.Report(100, "Another server is grouping book editions")
		return nil
	}
	if err != nil {
		return fmt.Errorf("grouping book editions: %w", err)
	}
	message := "All audiobooks and ebooks are grouped into books"
	if result.Failed > 0 {
		message = fmt.Sprintf("%d audiobooks and ebooks could not be grouped. Silo tries them again later", result.Failed)
	}
	progress.Report(100, message)
	return nil
}

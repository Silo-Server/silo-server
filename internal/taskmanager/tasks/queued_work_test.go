package tasks

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

// queuedWork stands in for the owner of any task's queue.
type queuedWork struct {
	due bool
	err error
}

func (q queuedWork) HasDueWebhookDeliveries(context.Context) (bool, error) { return q.due, q.err }
func (q queuedWork) HasWork(context.Context) (bool, error)                 { return q.due, q.err }
func (q queuedWork) HasDrainWork(context.Context) (bool, error)            { return q.due, q.err }

func (queuedWork) RetryPendingWebhookDeliveries(context.Context, int) (int, error) { return 0, nil }
func (queuedWork) ProcessBatch(context.Context) (int, error)                       { return 0, nil }
func (queuedWork) RunOnce(context.Context) error                                   { return nil }
func (queuedWork) Cleanup(context.Context) error                                   { return nil }
func (queuedWork) DrainUntilIdle(context.Context, string, int, int, time.Duration, metadata.ImageCacheRunProgressReporter) (metadata.ImageCacheRunStats, error) {
	return metadata.ImageCacheRunStats{}, nil
}

// The scheduler starts these tasks only when ShouldRun says so. One that
// ignored its queue would leave work waiting until an administrator runs it,
// and one that ignored an empty queue would fill the task history.
func TestQueueTasksRunForQueuedWork(t *testing.T) {
	broken := errors.New("the queue cannot be read")
	for _, queue := range []queuedWork{{due: true}, {due: false}, {err: broken}} {
		for _, task := range []taskmanager.Task{
			NewAutoscanWebhookRetryTask(queue),
			NewMatchMediaTask(queue),
			NewEncodeDownloadArtifactsTask(queue),
			NewCacheMetadataImagesTask(queue),
		} {
			conditional, ok := task.(taskmanager.ScheduledConditionalTask)
			if !ok {
				t.Errorf("%s: the scheduler does not ask whether it should run", task.Key())
				continue
			}
			if run, err := conditional.ShouldRun(t.Context()); run != queue.due || !errors.Is(err, queue.err) {
				t.Errorf("%s with queued work %v (%v): ShouldRun = %v, %v", task.Key(), queue.due, queue.err, run, err)
			}
		}
	}
}

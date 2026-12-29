package scanbench

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"
)

const (
	artworkTaskPath = "/api/v2/admin/tasks/cache_metadata_images"
	artworkTaskIdle = "idle"
)

type artworkTask struct {
	State         string    `json:"state"`
	StartedAt     time.Time `json:"started_at"`
	LastExecution struct {
		StartedAt   time.Time `json:"started_at"`
		CompletedAt time.Time `json:"completed_at"`
		Status      string    `json:"status"`
	} `json:"last_execution"`
}

func readArtworkTask(ctx context.Context, client *liveAPIClient) (artworkTask, error) {
	var task artworkTask
	if err := client.getJSON(ctx, artworkTaskPath, &task); err != nil {
		return artworkTask{}, fmt.Errorf("read artwork task: %w", err)
	}
	if task.State != artworkTaskIdle && task.StartedAt.IsZero() {
		return artworkTask{}, errors.New("missing artwork task start time")
	}
	return task, nil
}

func startArtworkTask(ctx context.Context, client *liveAPIClient, before artworkTask) (artworkTask, error) {
	var run artworkTask
	status, err := client.doJSON(ctx, http.MethodPost, artworkTaskPath+"/run", nil, &run)
	if status == http.StatusConflict {
		// A different run may have started since the initial read. Bind to
		// the first active reservation after the conflict, or require a new
		// result if it finished before the first poll.
		return artworkTask{LastExecution: before.LastExecution}, nil
	}
	if err != nil {
		return artworkTask{}, fmt.Errorf("trigger artwork cache: %w", err)
	}
	if run.StartedAt.IsZero() {
		return artworkTask{}, errors.New("missing artwork task reservation")
	}
	return run, nil
}

// The task drains once before starting ladder backfill. Wait for its result
// before looking for an empty queue. started_at is the worker reservation,
// while last_execution.started_at is recorded later, after leasing the run.
func waitArtworkTask(ctx context.Context, client *liveAPIClient, poll time.Duration, run artworkTask) error {
	for {
		task, err := readArtworkTask(ctx, client)
		if err != nil {
			return err
		}
		if run.StartedAt.IsZero() && task.State != artworkTaskIdle {
			// A competing start won between the initial read and our POST.
			run = task
		}
		if task.hasResultFor(run) {
			if task.LastExecution.Status != "completed" {
				return fmt.Errorf("artwork task ended with status %q", task.LastExecution.Status)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

func (task artworkTask) hasResultFor(run artworkTask) bool {
	// The worker publishes its result and returns to idle under the same
	// lock. While this reservation is active, the result belongs to an
	// earlier run. Once it ends, consecutive runs can share a millisecond
	// because the API truncates timestamps to that precision.
	if task.State != artworkTaskIdle && !task.StartedAt.After(run.StartedAt) {
		return false
	}
	last := task.LastExecution
	return !last.StartedAt.IsZero() && !last.StartedAt.Before(run.StartedAt) &&
		!last.StartedAt.Before(run.LastExecution.CompletedAt) && !last.CompletedAt.Before(last.StartedAt)
}

package historyimport

import (
	"context"
	"log/slog"
	"time"

	"github.com/Silo-Server/silo-server/internal/database/workpoll"
)

const StaleRunInterruptedMessage = "history import interrupted by deploy or app restart"

const (
	historyImportHeartbeatInterval     = 15 * time.Second
	historyImportStaleRunThreshold     = 1 * time.Minute
	historyImportStaleRunSweepInterval = 30 * time.Second
	staleRunInterruptedMessage         = StaleRunInterruptedMessage
)

func (s *Service) startStaleRunMonitor(queues *workpoll.Poller) {
	running := queues.Watch(workpoll.Queue{
		Name:    "history_imports_running",
		HasWork: `EXISTS (SELECT 1 FROM history_import_runs WHERE status = 'running')`,
		Every:   historyImportStaleRunSweepInterval,
	})
	go func() {
		for {
			if err := s.reconcileStaleRuns(s.bgContext, time.Now()); err != nil {
				slog.Warn("history import: failed to reconcile stale runs", "error", err)
			}
			select {
			case <-s.bgContext.Done():
				return
			case <-running.C:
			case <-time.After(running.Interval):
			}
		}
	}()
}

func (s *Service) reconcileStaleRuns(ctx context.Context, now time.Time) error {
	if err := s.repo.failStaleCancelledRuns(ctx, now.Add(historyImportStaleRunThreshold*-1)); err != nil {
		return err
	}
	// A run with a checkpoint continues where it stopped; the sweep below
	// fails only what cannot.
	requeued, err := s.repo.requeueStaleRuns(ctx, now.Add(-historyImportStaleRunThreshold))
	if err != nil {
		return err
	}
	if requeued > 0 {
		slog.WarnContext(ctx, "history import: requeued interrupted runs", "component", "historyimport", "count", requeued)
		s.wakeImportQueue()
	}
	return sweepStaleRunsOnce(ctx, now, historyImportStaleRunThreshold, func(ctx context.Context, staleBefore time.Time, message string) (int64, error) {
		count, err := s.repo.FailStaleRuns(ctx, staleBefore, message)
		if err == nil && count > 0 {
			slog.WarnContext(ctx, "history import: reconciled stale running runs", "component", "historyimport", "count", count, "stale_before", staleBefore)
		}
		return count, err
	})
}

func heartbeatLoop(ctx context.Context, interval time.Duration, touch func(context.Context) error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = touch(ctx)
		}
	}
}

func sweepStaleRunsOnce(ctx context.Context, now time.Time, threshold time.Duration, failStale func(context.Context, time.Time, string) (int64, error)) error {
	_, err := failStale(ctx, now.Add(-threshold), staleRunInterruptedMessage)
	return err
}

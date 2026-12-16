package issues

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// TrackerRunner runs due tracker work; *TrackerWorker implements it.
type TrackerRunner interface {
	HasWork(ctx context.Context) (bool, error)
	Run(ctx context.Context) (TrackerPassResult, error)
}

// TrackerPassResult counts what a tracker pass did.
type TrackerPassResult struct {
	Created  int `json:"created"`
	Pushed   int `json:"pushed"`
	Synced   int `json:"synced"`
	Detached int `json:"detached"`
	Failed   int `json:"failed"`
}

// WorkResult is one background pass.
type WorkResult struct {
	Notices int               `json:"notices"`
	Tracker TrackerPassResult `json:"tracker"`
}

// Worker is the background pass: reporter notices, then tracker work. Every
// API server runs it; claims keep them from doing the same work twice.
type Worker struct {
	svc     *Service
	sink    NotificationSink
	tracker TrackerRunner
}

// NewWorker creates the pass. sink and tracker may be nil.
func NewWorker(svc *Service, sink NotificationSink, tracker TrackerRunner) *Worker {
	return &Worker{svc: svc, sink: sink, tracker: tracker}
}

// HasWork reports whether a notice is due or tracker work is due.
func (w *Worker) HasWork(ctx context.Context) (bool, error) {
	if w.sink != nil {
		var pending bool
		if err := w.svc.store.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_issue_activity
			WHERE notify_state = 'pending' AND notify_after <= now())`).Scan(&pending); err != nil {
			return false, fmt.Errorf("issues: check notices: %w", err)
		}
		if pending {
			return true, nil
		}
	}
	if w.tracker != nil {
		return w.tracker.HasWork(ctx)
	}
	return false, nil
}

// noticeBudget bounds the notice half of a pass, so a backlog of notices
// never holds tracker work back for long; the rest goes next pass.
const noticeBudget = 20 * time.Second

// Run does one pass. A failure in one half doesn't stop the other.
func (w *Worker) Run(ctx context.Context) (WorkResult, error) {
	var out WorkResult
	var errs []error
	deliver := func() {
		if w.sink == nil {
			return
		}
		noticeCtx, cancel := context.WithTimeout(ctx, noticeBudget)
		defer cancel()
		n, err := w.svc.DeliverNotifications(noticeCtx, w.sink, 500)
		out.Notices += n
		if err != nil {
			errs = append(errs, err)
		}
	}
	deliver()
	if w.tracker != nil {
		res, err := w.tracker.Run(ctx)
		out.Tracker = res
		if err != nil {
			errs = append(errs, err)
		}
		// A status read from the tracker queues notices; send them in this
		// pass rather than the next.
		if res.Synced > 0 {
			deliver()
		}
	}
	return out, errors.Join(errs...)
}

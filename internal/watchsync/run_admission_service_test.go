package watchsync

import (
	"context"
	"testing"
	"time"
)

type terminalContextRepo struct {
	Repository
	contextErr error
	value      any
	deadline   time.Time
}

type terminalContextKey struct{}

func (r *terminalContextRepo) CompleteSyncRun(ctx context.Context, run SyncRun) (SyncRun, error) {
	r.contextErr = ctx.Err()
	r.value = ctx.Value(terminalContextKey{})
	r.deadline, _ = ctx.Deadline()
	return run, nil
}

func TestServiceSyncCompletionSurvivesCancellationWithBoundedContext(t *testing.T) {
	repo := &terminalContextRepo{}
	service := NewService(repo, NewRegistry())
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), terminalContextKey{}, "synthetic-request"))
	cancel()
	run, err := service.completeSyncRun(ctx, SyncRun{Status: string(SyncRunStatusFailed)})
	if err != nil || run.CompletedAt == nil {
		t.Fatalf("terminal result = %+v, %v", run, err)
	}
	if repo.contextErr != nil || repo.value != "synthetic-request" || repo.deadline.IsZero() || time.Until(repo.deadline) <= 0 || time.Until(repo.deadline) > signalsNotifyTimeout {
		t.Fatalf("terminal context: err=%v value=%v deadline=%v", repo.contextErr, repo.value, repo.deadline)
	}
	if ctx.Err() != context.Canceled {
		t.Fatal("provider context must remain canceled")
	}
}

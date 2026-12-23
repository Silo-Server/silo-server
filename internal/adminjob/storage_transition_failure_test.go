package adminjob

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

type refusedStorageTarget struct{ error }

func (refusedStorageTarget) StorageTransitionFailureReason() string { return StorageTargetNotWritable }

type refusingStorageTransition struct{}

func (refusingStorageTransition) ExecuteStorageTransition(_ context.Context, _ StorageTransitionRequest, progress func(StorageTransitionProgress)) (any, error) {
	progress(StorageTransitionProgress{Phase: "checking_target"})
	return nil, refusedStorageTarget{errors.New("mkdir /mnt/artwork: permission denied")}
}

// The admin sees only a fixed reason, so the server log has to hold the error.
func TestFailedStorageTransitionLogsErrorAndKeepsReasonDB(t *testing.T) {
	r := lifecycleRepo(t)
	job, err := r.Create(t.Context(), CreateJobInput{
		JobType:         JobTypeStorageTransition,
		CreatedByUserID: lifecycleUser(t, r, "storage-transition-failure"),
		RequestPayload:  StorageTransitionRequest{TransitionID: "refused", Policy: "start_fresh"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = r.pool.Exec(context.Background(), "DELETE FROM admin_jobs WHERE id=$1", job.ID) })
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	runner := NewRunner(NewRepository(r.pool), nil, nil, nil, nil, nil, nil, nil, nil)
	runner.storageTransition = refusingStorageTransition{}
	runner.runNext()

	failed, err := r.GetByID(t.Context(), job.ID)
	if err != nil {
		t.Fatal(err)
	}
	var receipt struct {
		FailureReason string `json:"failure_reason"`
	}
	if err := json.Unmarshal(failed.ResultPayload, &receipt); err != nil {
		t.Fatal(err)
	}
	if failed.Status != StatusFailed || receipt.FailureReason != StorageTargetNotWritable {
		t.Fatalf("status=%s result=%s, want failed with reason %s", failed.Status, failed.ResultPayload, StorageTargetNotWritable)
	}
	if !strings.Contains(logs.String(), "permission denied") {
		t.Fatalf("server log does not hold the error: %s", logs.String())
	}
}

package requests

import (
	"errors"
	"testing"
)

func TestCloseQueuedDatabase(t *testing.T) {
	ctx := t.Context()
	repo, _ := lifecycleTestRepository(t)
	svc := NewService(repo, nil, nil)
	admin := Viewer{UserID: 2, IsAdmin: true}
	insertLifecycleRequest(t, repo, "close", 1, 101, StatusQueued)
	target, err := repo.CreateTarget(ctx, Target{RequestID: "close", Quality: Quality1080p, ExternalID: "123", Status: StatusQueued, OperationKey: "job", Job: []byte("{}"), Dispatch: dispatchAccepted})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.CloseQueued(ctx, Viewer{UserID: 1}, "close", 0, 0); !errors.Is(err, ErrForbidden) {
		t.Fatalf("unprivileged close: %v", err)
	}
	got, err := svc.CloseQueued(ctx, admin, "close", 0, 0)
	if err != nil || got.Outcome != OutcomeCancelled || len(got.Targets) != 1 || !got.Targets[0].Closed || got.Targets[0].ExternalID != "123" {
		t.Fatalf("close: %+v %v", got, err)
	}
	if _, err = svc.CloseQueued(ctx, admin, "close", 0, 0); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("repeat close: %v", err)
	}
	events, err := repo.ListEvents(ctx, "close", 5)
	if err != nil || len(events) == 0 || events[0].EventType != "request_closed" || events[0].ActorUserID == nil || *events[0].ActorUserID != admin.UserID || events[0].CreatedAt.IsZero() {
		t.Fatalf("history: %v %v", events, err)
	}
	if err = repo.observeOperation(ctx, target, dispatchAccepted, StatusDownloading, "123", ""); err != nil {
		t.Fatal(err)
	}
	after, err := repo.GetRequestDetail(ctx, "close")
	if err != nil || !after.Targets[0].Closed || after.Targets[0].Status != StatusFailed {
		t.Fatalf("late observation resurrected order: %+v %v", after, err)
	}
	insertLifecycleRequest(t, repo, "new", 1, 101, StatusPending)
}

func TestCloseQueuedCopyDatabase(t *testing.T) {
	ctx := t.Context()
	repo, _ := lifecycleTestRepository(t)
	svc := NewService(repo, nil, nil)
	admin := Viewer{UserID: 2, IsAdmin: true}
	record := newSelectionRecord("pair", versionBoth, 1, 102)
	record.Status, record.Outcome = StatusQueued, OutcomeActive
	if _, err := repo.CreateRequest(ctx, record); err != nil {
		t.Fatal(err)
	}
	var orders []Target
	for _, quality := range []Quality{Quality1080p, Quality2160p} {
		order, err := repo.CreateTarget(ctx, Target{RequestID: "pair", Quality: quality, ExternalID: "123", Status: StatusQueued, OperationKey: "job" + string(quality), Job: []byte("{}"), Dispatch: dispatchAccepted})
		if err != nil {
			t.Fatal(err)
		}
		orders = append(orders, order)
	}
	hd, uhd := orders[0], orders[1]
	if _, err := svc.CloseQueued(ctx, admin, "pair", uhd.ID, 1); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("stale close: %v", err)
	}
	got, err := svc.CloseQueued(ctx, admin, "pair", uhd.ID, 0)
	if err != nil || got.Outcome != OutcomeActive || got.Status != StatusQueued || got.Targets[0].Closed || !got.Targets[1].Closed || got.CanRetryRequired() {
		t.Fatalf("partial close: %+v %v", got, err)
	}
	if _, err = repo.CreateRequest(ctx, newSelectionRecord("other-hd", legacyStandardSlot, 2, 102)); !errors.Is(err, ErrAlreadyRequested) {
		t.Fatalf("duplicate HD accepted: %v", err)
	}
	if _, err = repo.CreateRequest(ctx, newSelectionRecord("new-uhd", versionUHD, 2, 102)); err != nil {
		t.Fatalf("4K not released: %v", err)
	}
	if err = repo.observeOperation(ctx, hd, "verified", StatusCompleted, "123", ""); err != nil {
		t.Fatal(err)
	}
	got, err = repo.GetRequestDetail(ctx, "pair")
	if err != nil || got.Status != StatusCompleted || got.Outcome != OutcomeActive || got.requiredIntent().Selection != legacyStandardSlot {
		t.Fatalf("remaining HD not completed: %+v %v", got, err)
	}
	if _, err = svc.CloseQueued(ctx, admin, "pair", hd.ID, 0); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("closed available HD: %v", err)
	}
}

func TestCloseQueuedLegacyDatabase(t *testing.T) {
	ctx := t.Context()
	repo, _ := lifecycleTestRepository(t)
	svc := NewService(repo, nil, nil)
	admin := Viewer{UserID: 2, IsAdmin: true}
	insertLifecycleRequest(t, repo, "legacy", 1, 103, StatusQueued)
	hd, err := repo.CreateTarget(ctx, Target{RequestID: "legacy", Quality: Quality1080p, ExternalID: "123", Status: StatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	uhd, err := repo.CreateTarget(ctx, Target{RequestID: "legacy", Quality: Quality2160p, ExternalID: "234", Status: StatusCompleted})
	if err != nil {
		t.Fatal(err)
	}
	// The server imported 4K but Silo has no matching file.
	got, err := svc.CloseQueued(ctx, admin, "legacy", uhd.ID, 0)
	if err != nil || got.Status != StatusQueued || got.Outcome != OutcomeActive || !got.Targets[1].Closed {
		t.Fatalf("close legacy: %+v %v", got, err)
	}
	if _, err = repo.UpdateTargetStatus(ctx, uhd.ID, StatusCompleted, "234", "imported", "", admin); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("late completion: %v", err)
	}
	if _, err = repo.UpdateTargetStatus(ctx, hd.ID, StatusFailed, "123", "", "offline", admin); err != nil {
		t.Fatal(err)
	}
	retry, err := repo.ReopenFailed(ctx, "legacy", admin)
	if err != nil {
		t.Fatal(err)
	}
	plan, _, err := svc.planSubmission(ctx, *retry, admin, []Quality{Quality1080p, Quality2160p}, true)
	if err != nil || len(plan.want) != 1 || plan.want[0] != Quality1080p {
		t.Fatalf("resubmitting closed quality: %v %v", plan, err)
	}
	got.Targets[0].LibraryVerified = new(bool)
	*got.Targets[0].LibraryVerified = true
	if got.legacyDeliveryView() != AdminViewAvailable {
		t.Fatalf("closed quality is blocking delivery")
	}
}

func TestCloseQueuedRequiredDatabase(t *testing.T) {
	ctx := t.Context()
	repo, _ := lifecycleTestRepository(t)
	svc := NewService(repo, nil, nil)
	admin := Viewer{UserID: 2, IsAdmin: true}
	insertLifecycleRequest(t, repo, "auto", 1, 104, StatusQueued)
	hd, err := repo.CreateTarget(ctx, Target{RequestID: "auto", Quality: Quality1080p, ExternalID: "123", Status: StatusQueued, OperationKey: "job", Job: []byte("{}"), Dispatch: dispatchAccepted})
	if err != nil {
		t.Fatal(err)
	}
	_, err = repo.CreateTarget(ctx, Target{RequestID: "auto", Quality: Quality2160p, ExternalID: "234", Status: StatusQueued, OperationKey: "extra", Job: []byte(`{"optional":true}`), Dispatch: dispatchAccepted})
	if err != nil {
		t.Fatal(err)
	}
	got, err := svc.CloseQueued(ctx, admin, "auto", hd.ID, 0)
	if err != nil || got.Status != StatusQueued || got.Outcome != OutcomeActive || got.Targets[1].Optional || got.requiredIntent().Selection != versionUHD {
		t.Fatalf("sole surviving order disappeared: %+v %v", got, err)
	}
	if err = repo.observeOperation(ctx, got.Targets[1], "verified", StatusCompleted, "234", ""); err != nil {
		t.Fatal(err)
	}
	got, err = repo.GetRequestDetail(ctx, "auto")
	if err != nil || got.Status != StatusCompleted || got.Outcome != OutcomeActive {
		t.Fatalf("remaining 4K not completed: %+v %v", got, err)
	}
}

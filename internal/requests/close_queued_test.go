package requests

import (
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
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
	t.Run("language companions", testCloseLanguageCopy)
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

func testCloseLanguageCopy(t *testing.T) {
	ctx := t.Context()
	repo, _ := lifecycleTestRepository(t)
	original := languageSelection("primary", "ja", 1, 91)
	pair := languageSelection("pair", "ja", 1, 91)
	dub := languageSelection("dub", "fr", 2, 91)
	pair.RequesterChoices.RequiredResults = append(pair.RequesterChoices.RequiredResults, dub.RequesterChoices.RequiredResults...)
	pair.RequesterChoices.Intent.Includes = []string{dub.RequesterChoices.Intent.ResultLabel}
	pair.RequesterChoices.Intent.ResultRefs = append(pair.RequesterChoices.Intent.ResultRefs, dub.RequesterChoices.Intent.Selection)
	pair.Status = StatusQueued
	if _, err := repo.CreateRequest(ctx, pair); err != nil {
		t.Fatal(err)
	}
	var firstID int64
	for _, result := range pair.RequesterChoices.RequiredResults {
		order := languageOrder(t, pair.ID, result.ResultID, result, false)
		order.Dispatch = dispatchAccepted
		row, err := repo.CreateTarget(ctx, order)
		if err != nil {
			t.Fatal(err)
		}
		if firstID == 0 {
			firstID = row.ID
		}
	}
	svc := NewService(repo, nil, nil)
	got, err := svc.CloseQueued(ctx, Viewer{UserID: 3, IsAdmin: true}, pair.ID, firstID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !sameResults(got.RequesterChoices.RequiredResults, dub.RequesterChoices.RequiredResults) ||
		got.RequesterChoices.Intent.Selection != dub.RequesterChoices.Intent.Selection {
		t.Errorf("closing the original lost its surviving language: %+v", got.RequesterChoices)
	}
	if _, err := repo.CreateRequest(ctx, original); err != nil {
		t.Errorf("closed language still reserved: %v", err)
	}
	if _, err := repo.CreateRequest(ctx, dub); !errors.Is(err, ErrAlreadyRequested) {
		t.Errorf("live dub was released: %v", err)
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

func TestCloseQueuedReconcileDatabase(t *testing.T) {
	ctx := t.Context()
	repo, pool := lifecycleTestRepository(t)
	for _, table := range []string{"media_items", "media_item_libraries", "media_folders", "media_files", "media_item_provider_ids"} {
		if _, err := pool.Exec(ctx, "CREATE TABLE "+table+" (LIKE public."+table+" INCLUDING ALL)"); err != nil {
			t.Fatal(err)
		}
	}
	svc := NewService(repo, nil, NewCatalogPresence(catalog.NewItemRepository(pool)))
	admin := Viewer{UserID: 2, IsAdmin: true}
	insertLifecycleRequest(t, repo, "waiting", 1, 105, StatusQueued)
	hd, err := repo.CreateTarget(ctx, Target{RequestID: "waiting", Quality: Quality1080p, ExternalID: "123", Status: StatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	uhd, err := repo.CreateTarget(ctx, Target{RequestID: "waiting", Quality: Quality2160p, ExternalID: "234", Status: StatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.CloseQueued(ctx, admin, "waiting", hd.ID, 0); err != nil {
		t.Fatal(err)
	}
	// The HD provider completes after Silo stops tracking it.
	if _, err = pool.Exec(ctx, `INSERT INTO media_folders(id,type,name,enabled) VALUES (1,'movies','Main',true);
 INSERT INTO media_items(content_id,type,title,tmdb_id) VALUES ('movie','movie','Film','105');
 INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES ('movie',1);
 INSERT INTO media_files(id,media_folder_id,file_path,content_id,resolution) VALUES (1,1,'main','movie','1080p');
 UPDATE media_request_targets SET updated_at=now()-interval '2 days' WHERE quality='2160p'`); err != nil {
		t.Fatal(err)
	}
	check := func(status Status, outcome Outcome) {
		t.Helper()
		report, err := svc.ReconcileRequests(ctx, 10)
		if err != nil || report.Errors != 0 {
			t.Fatalf("reconcile: %+v %v", report, err)
		}
		req, err := repo.GetRequest(ctx, "waiting")
		if err != nil {
			t.Fatal(err)
		}
		if req.Status != status || req.Outcome != outcome {
			t.Fatalf("want %s/%s, got %s/%s", status, outcome, req.Status, req.Outcome)
		}
	}
	check(StatusQueued, OutcomeActive)
	if _, err = repo.UpdateTargetStatus(ctx, uhd.ID, StatusFailed, "234", "", "missing", admin); err != nil {
		t.Fatal(err)
	}
	check(StatusQueued, OutcomeFailed)
	if _, err = pool.Exec(ctx, `UPDATE media_files SET resolution='2160p'`); err != nil {
		t.Fatal(err)
	}
	check(StatusCompleted, OutcomeActive)
}

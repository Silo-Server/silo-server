package requests

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/grpc"
)

func TestOperationRetryDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	insertLifecycleRequest(t, repo, "retryable", 1, 101, StatusQueued)
	job, err := repo.CreateTarget(ctx, Target{RequestID: "retryable", Status: StatusQueued, OperationKey: "order", Job: []byte("{}"), Dispatch: "prepared"})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.beginDispatch(ctx, job); err != nil || !ok {
		t.Fatal(err)
	}
	job.Dispatch = "sending"
	job.Attempt = 1
	ops := []*v1.FulfillmentOperation{{TargetId: "example", OperationKey: job.OperationKey}}
	results := []*v1.FulfillmentResult{{TargetId: "example", Outcome: v1.FulfillmentOutcome_FULFILLMENT_OUTCOME_RETRYABLE, Diagnostic: &v1.FulfillmentDiagnostic{Code: "adding", Retryable: true, RetryAfterSeconds: 30}}}
	if err = recordOrderResults(ctx, repo, job, ops, results, true); err != nil {
		t.Fatal(err)
	}
	rows, err := repo.ListTargets(ctx, "retryable")
	if err != nil || len(rows) != 1 || rows[0].Dispatch != "prepared" || rows[0].Status != StatusQueued {
		t.Fatalf("transient problem became terminal: %+v %v", rows, err)
	}
	if ok, err := repo.beginDispatch(ctx, rows[0]); err != nil || ok {
		t.Fatal("ignored retry delay", err)
	}
	if _, err = pool.Exec(ctx, `UPDATE media_request_targets SET retry_after=now() WHERE operation_key='order'`); err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.beginDispatch(ctx, rows[0]); err != nil || !ok {
		t.Fatal("did not retry", err)
	}
	// An expired setting is a terminal rejection, not an outage. A provider
	// diagnostic is untrusted and may include a private folder path.
	job.Attempt++
	results[0].Outcome = v1.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED
	results[0].Diagnostic = &v1.FulfillmentDiagnostic{Code: "choices", Message: "/private/location"}
	if err = recordOrderResults(ctx, repo, job, ops, results, true); err != nil {
		t.Fatal(err)
	}
	rows, err = repo.ListTargets(ctx, "retryable")
	if err != nil || len(rows) != 1 || rows[0].Dispatch != dispatchRejected || strings.Contains(rows[0].LastError, "/private") || !strings.Contains(rows[0].LastError, "new request") {
		t.Fatalf("expired selection left a retry or unsafe recovery guidance: %v %v", rows, err)
	}
}

func TestPlanChangeBeforeDispatchDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	insertLifecycleRequest(t, repo, "stale", 1, 101, StatusQueued)
	_, err := pool.Exec(ctx, `INSERT INTO request_integrations(id,name,enabled,revision,capability_id,installation_id) VALUES('desk','desk',true,6,'desk',1)`)
	if err != nil {
		t.Fatal(err)
	}
	job, err := repo.CreateTarget(ctx, Target{RequestID: "stale", IntegrationID: "desk", Status: StatusQueued, OperationKey: "order", Job: []byte(`{"integration_revision":5}`), Dispatch: "prepared"})
	if err != nil {
		t.Fatal(err)
	}
	if won, err := repo.beginDispatch(ctx, job); won || err == nil {
		t.Fatal("stale destination was sent or silently dropped")
	}
}

func TestOrderProgressDatabase(t *testing.T) {
	repo, _ := lifecycleTestRepository(t)
	ctx := t.Context()
	for i, tc := range []struct {
		dispatch string
		status   Status
	}{{"verified", StatusCompleted}, {"rejected", StatusFailed}} {
		insertLifecycleRequest(t, repo, tc.dispatch, 1, 101+i, StatusDownloading)
		job, err := repo.CreateTarget(ctx, Target{RequestID: tc.dispatch, Status: StatusDownloading, OperationKey: tc.dispatch, Dispatch: "accepted", Job: []byte("{}")})
		if err != nil {
			t.Fatal(err)
		}
		if err = repo.UpdateTargetDownload(ctx, job.ID, &DownloadProgress{Phase: DownloadPhaseDownloading, BytesTotal: 100, BytesLeft: 50, Downloads: 1}); err != nil {
			t.Fatal(err)
		}
		if err = repo.observeOperation(ctx, job, tc.dispatch, tc.status, "ticket", ""); err != nil {
			t.Fatal(err)
		}
		rows, err := repo.ListTargets(ctx, job.RequestID)
		if err != nil || len(rows) != 1 || rows[0].Status != tc.status || rows[0].Download != nil {
			t.Errorf("%s order retained download: %+v %v", tc.dispatch, rows, err)
		}
	}
}

func TestStalePreparedOrderDatabase(t *testing.T) {
	t.Run("unknown requirement", func(t *testing.T) {
		_, repo, _, jobs := rejectedPlan(t)
		ctx := t.Context()
		_, err := repo.pool.Exec(ctx, `UPDATE media_request_targets SET job=jsonb_set(job,'{Job,attributes}','{"future_constraint":true}') WHERE id=$1`, jobs[1].ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := repo.ReopenFailed(ctx, jobs[1].RequestID, Viewer{}); !errors.Is(err, ErrInvalidState) {
			t.Fatalf("retry of an unreadable requirement: %v", err)
		}
	})
	for _, change := range []string{"address", "installation", "revision"} {
		t.Run(change, func(t *testing.T) {
			repo, pool := routerRebindRepository(t)
			ctx := t.Context()
			installRouterPlugin(t, pool, 1, "silo.requests.seerr", "seerr")
			installRouterPlugin(t, pool, 2, "silo.requests.new", "seerr")
			insertRouterServer(t, repo, "desk", "seerr", 1)
			in, err := repo.GetIntegration(ctx, "desk")
			if err != nil {
				t.Fatal(err)
			}
			req := insertLifecycleRequest(t, repo, "stale", 1, 101, StatusQueued)
			job, err := repo.CreateTarget(ctx, samplePreparedOrder(t, req, in))
			if err != nil {
				t.Fatal(err)
			}
			switch change {
			case "address":
				in.BaseURL = "https://replacement.invalid"
			case "installation":
				in.InstallationID = new(2)
			case "revision":
				if _, err = pool.Exec(ctx, `UPDATE request_integrations SET revision=revision+1 WHERE id='desk'`); err != nil {
					t.Fatal(err)
				}
			}
			in, err = repo.UpdateIntegration(ctx, *in)
			if err != nil {
				t.Fatal(err)
			}
			svc := NewService(repo, nil, nil)
			fc := &fulfillContext{integrations: []Integration{*in}}
			got, err := svc.processOrders(ctx, *req, fc, []Target{job})
			if err != nil || got.Outcome != OutcomeFailed {
				t.Fatalf("stale unsent order left active: %v %v", got, err)
			}
			if _, err = repo.ReopenFailed(ctx, req.ID, Viewer{}); !errors.Is(err, ErrInvalidState) {
				t.Fatalf("reopened stale plan: %v", err)
			}
			if err = repo.DeleteFailed(ctx, req.ID); err != nil {
				t.Fatalf("could not retire unsent plan: %v", err)
			}
		})
	}
}

func samplePreparedOrder(t *testing.T, req *Request, in *Integration) Target {
	t.Helper()
	planner := samplePlanner{variants: []*v1.FulfillmentVariant{{Id: "order", Label: "Order", IsDefault: true}}}
	orders, err := planDestination(t.Context(), planner, *req, *in, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	orders[0].RequestID = req.ID
	return orders[0]
}

func TestLiveOrderProgressDatabase(t *testing.T) {
	repo, _ := lifecycleTestRepository(t)
	ctx := t.Context()
	insertLifecycleRequest(t, repo, "movie", 1, 101, StatusQueued)
	job, err := repo.CreateTarget(ctx, Target{RequestID: "movie", Status: StatusQueued, OperationKey: "order", Job: []byte("{}"), Dispatch: "accepted"})
	if err != nil {
		t.Fatal(err)
	}
	ops := []*v1.FulfillmentOperation{{TargetId: "example", OperationKey: job.OperationKey}}
	progress := &v1.DownloadProgress{Phase: "downloading", BytesTotal: 100, BytesLeft: 30, Downloads: 1}
	report := func(snapshot Target, status string, p *v1.DownloadProgress) Target {
		t.Helper()
		var results []*v1.FulfillmentResult
		if status != "" {
			results = []*v1.FulfillmentResult{{TargetId: "example", ExternalId: "ticket", Outcome: v1.FulfillmentOutcome_FULFILLMENT_OUTCOME_ACCEPTED, Status: status, Progress: p}}
		}
		if err := recordOrderResults(ctx, repo, snapshot, ops, results, false); err != nil {
			t.Fatal(err)
		}
		rows, err := repo.ListTargets(ctx, "movie")
		if err != nil || len(rows) != 1 {
			t.Fatalf("order missing: %v", err)
		}
		return rows[0]
	}
	for _, phase := range []string{"paused", "stalled", "importing"} {
		job = report(job, "queued", &v1.DownloadProgress{Phase: phase, BytesTotal: 100, BytesLeft: 30, Downloads: 1})
		if job.Status != StatusQueued || job.Download == nil || string(job.Download.Phase) != phase || job.Download.BytesLeft != 30 {
			t.Errorf("missing queued %s progress: %v", phase, job.Download)
		}
	}
	active := report(job, "downloading", progress)
	silent := report(active, "", nil)
	if silent.Download == nil || silent.Download.BytesLeft != 30 {
		t.Fatal("missing response erased progress")
	}
	queued := report(silent, "queued", nil)
	if queued.Download != nil || queued.Status != StatusQueued {
		t.Error("queued order retained progress")
	}
	if late := report(active, "downloading", progress); late.Download != nil || late.Status != StatusQueued {
		t.Error("stale worker restored progress after queueing")
	}
	again := report(queued, "downloading", nil)
	if again.Download != nil || again.Status != StatusDownloading {
		t.Error("resumed without a percentage but stale progress returned")
	}
	withProgress := report(again, "downloading", progress)
	if withProgress.Download == nil {
		t.Fatal("missing new download progress")
	}
	fresh := report(withProgress, "downloading", nil)
	if fresh.Download != nil {
		t.Error("fresh status without progress retained old percentage")
	}
	if late := report(withProgress, "downloading", progress); late.Download != nil {
		t.Error("stale worker restored a superseded percentage")
	}
}

type missingOrderStatus struct {
	samplePlanner
	outage bool
}

func (p missingOrderStatus) GetStatus(context.Context, *v1.GetStatusRequest, ...grpc.CallOption) (*v1.GetStatusResponse, error) {
	if p.outage {
		return nil, context.DeadlineExceeded
	}
	return &v1.GetStatusResponse{}, nil
}

func TestUnansweredOrderDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	for i, tc := range []struct {
		id     string
		status Status
		outage bool
	}{{"missing", StatusQueued, false}, {"outage", StatusDownloading, true}} {
		req := insertLifecycleRequest(t, repo, tc.id, 1, 100+i, tc.status)
		in := routerInst("desk")
		svc := NewService(repo, nil, nil)
		svc.SetRouterProvider(groupingProvider{orderProvider{&fakeRouterProvider{}, samplePlanner{}}, missingOrderStatus{outage: tc.outage}})
		fc := &fulfillContext{integrations: []Integration{in}}
		initial := samplePreparedOrder(t, req, &in)
		initial.Dispatch, initial.Status = dispatchAccepted, tc.status
		job, err := repo.CreateTarget(ctx, initial)
		if err != nil {
			t.Fatal(err)
		}
		read := func() Target {
			t.Helper()
			jobs, err := repo.ListTargets(ctx, req.ID)
			if err != nil || len(jobs) != 1 {
				t.Fatalf("missing order: %v", err)
			}
			return jobs[0]
		}
		observe := func(snapshot Target) Target {
			t.Helper()
			if err := svc.processOrder(ctx, repo, *req, fc, snapshot); (err != nil) != tc.outage {
				t.Fatalf("status error: %v", err)
			}
			return read()
		}
		progress := &DownloadProgress{Phase: DownloadPhasePaused, BytesTotal: 100, BytesLeft: 30, Downloads: 1}
		if err = repo.UpdateTargetDownload(ctx, job.ID, progress); err != nil {
			t.Fatal(err)
		}
		if got := observe(read()); got.Download == nil {
			t.Fatalf("%s discarded fresh progress", tc.id)
		}
		if _, err = pool.Exec(ctx, `UPDATE media_request_targets SET download_updated_at=now()-interval '16 minutes' WHERE id=$1`, job.ID); err != nil {
			t.Fatal(err)
		}
		old := read()
		if got := observe(old); got.Download != nil || got.Status != tc.status || got.Dispatch != dispatchAccepted {
			t.Errorf("%s retained stale progress or changed status: %v", tc.id, got.Download)
		}
		progress.BytesLeft = 10
		if err = repo.UpdateTargetDownload(ctx, job.ID, progress); err != nil {
			t.Fatal(err)
		}
		if got := observe(old); got.Download == nil || got.Download.BytesLeft != 10 {
			t.Errorf("%s late worker erased new progress", tc.id)
		}
	}
}

func TestAbandonedDispatchDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	for i, scenario := range []string{"offline", "missing", "disabled"} {
		req := insertLifecycleRequest(t, repo, scenario, 1, 100+i, StatusQueued)
		in := routerInst("desk")
		svc := NewService(repo, nil, nil)
		svc.SetRouterProvider(groupingProvider{orderProvider{&fakeRouterProvider{}, samplePlanner{}}, missingOrderStatus{outage: scenario == "offline"}})
		job, err := repo.CreateTarget(ctx, samplePreparedOrder(t, req, &in))
		if err != nil {
			t.Fatal(err)
		}
		if won, err := repo.beginDispatch(ctx, job); err != nil || !won {
			t.Fatalf("claim: %v %v", won, err)
		}
		in.Enabled = scenario != "disabled"
		fc := &fulfillContext{integrations: []Integration{in}}
		check := func(want string) Target {
			t.Helper()
			if _, err := svc.reconcileRequest(ctx, *req, fc, false); (err != nil) != (scenario != "missing") {
				t.Fatalf("%s: %v", scenario, err)
			}
			jobs, err := repo.ListTargets(ctx, req.ID)
			if err != nil || len(jobs) != 1 || jobs[0].Dispatch != want || jobs[0].Attempt != 1 {
				t.Fatalf("%s wanted %s got %v %v", scenario, want, jobs, err)
			}
			return jobs[0]
		}
		stale := check(dispatchSending)
		if _, err := pool.Exec(ctx, `UPDATE media_request_targets SET updated_at=now()-interval '3 minutes' WHERE id=$1`, job.ID); err != nil {
			t.Fatal(err)
		}
		check(dispatchUncertain)
		if err := repo.observeOperation(ctx, stale, dispatchRejected, StatusFailed, "", "late"); err != nil {
			t.Fatal(err)
		}
		check(dispatchUncertain)
		events, err := repo.ListEvents(ctx, req.ID, 100)
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, e := range events {
			if e.EventType == "order_unconfirmed" {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("expiry events: %d", count)
		}
		in.Enabled = true
		fc.integrations = []Integration{in}
		lookup := &lostReply{}
		svc.SetRouterProvider(recoverProvider{orderProvider{&fakeRouterProvider{}, samplePlanner{}}, lookup})
		if _, err := svc.reconcileRequest(ctx, *req, fc, false); err != nil {
			t.Fatal(err)
		}
		jobs, err := repo.ListTargets(ctx, req.ID)
		if err != nil || lookup.sends != 0 || jobs[0].ExternalID != "ticket" || jobs[0].Dispatch != dispatchAccepted {
			t.Fatalf("recovery: %v %v", jobs, err)
		}
	}
}

func TestReusedEntryDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	if _, err := pool.Exec(ctx, "INSERT INTO request_integrations(id,name,capability_id,installation_id) VALUES ('movies','Movie shelf','library',1)"); err != nil {
		t.Fatal(err)
	}
	checkHistory := func(id string, unconfirmed bool) {
		t.Helper()
		events, err := repo.ListEvents(ctx, id, 10)
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, e := range events {
			if e.EventType == "order_reused" {
				count++
				if !strings.Contains(e.Message, "Movie shelf") || strings.Contains(e.Message, "/private") || strings.Contains(e.Message, "Search could not be confirmed") != unconfirmed {
					t.Fatalf("unsafe or inaccurate reuse event: %+v", e)
				}
			}
		}
		if count != 1 {
			t.Fatalf("want one reuse event: %+v", events)
		}
	}

	for i, id := range []string{"reuse", "uncertain-search"} {
		insertLifecycleRequest(t, repo, id, 1, 103+i, StatusQueued)
		job, err := repo.CreateTarget(ctx, Target{RequestID: id, IntegrationID: "movies", Status: StatusQueued, OperationKey: id, Job: []byte("{}"), Dispatch: dispatchSending})
		if err != nil {
			t.Fatal(err)
		}
		ops := []*v1.FulfillmentOperation{{TargetId: "order", OperationKey: job.OperationKey}}
		results := []*v1.FulfillmentResult{{TargetId: "order", ExternalId: "123", Status: "queued", Outcome: v1.FulfillmentOutcome_FULFILLMENT_OUTCOME_ALREADY_PRESENT}}
		if i == 1 {
			results[0].Diagnostic = &v1.FulfillmentDiagnostic{Code: "search_unconfirmed", Message: "/private/location"}
		}
		// Replaying a submission response and later polling the same ID cannot
		// create additional events or imply a file is already available in Silo.
		for range 2 {
			if err = recordOrderResults(ctx, repo, job, ops, results, true); err != nil {
				t.Fatal(err)
			}
		}
		rows, err := repo.ListTargets(ctx, id)
		if err != nil || len(rows) != 1 || rows[0].ExternalID != "123" || rows[0].Status != StatusQueued || rows[0].Dispatch != dispatchAccepted {
			t.Fatalf("reused target: %+v %v", rows, err)
		}
		if err = recordOrderResults(ctx, repo, rows[0], ops, results, false); err != nil {
			t.Fatal(err)
		}
		checkHistory(id, i == 1)
	}

	// A legacy router can report reuse with an unconfirmed search for
	// one copy while another copy is a fresh submission.
	insertLifecycleRequest(t, repo, "legacy", 1, 102, StatusApproved)
	claim, ok, err := repo.ClaimSubmission(ctx, "legacy", time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	_, err = repo.RecordSubmission(ctx, "legacy", *claim.SubmitLeaseUntil, []Target{
		{IntegrationID: "movies", Quality: Quality1080p, ExternalID: "321", Status: StatusQueued, ExternalStatus: "existing_search_unconfirmed"},
		{Quality: Quality2160p, ExternalID: "432", Status: StatusQueued, ExternalStatus: "queued"},
	}, Viewer{})
	if err != nil {
		t.Fatal(err)
	}
	checkHistory("legacy", true)
}

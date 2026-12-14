package requests

import (
	"errors"
	"testing"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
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

package requests

import (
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

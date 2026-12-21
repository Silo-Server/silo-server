package requests

import (
	"context"
	"errors"
	"testing"
	"time"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/structpb"
)

type retryPlanner struct {
	samplePlanner
	deferFirst bool
	plans      int
	sends      []*v1.FulfillmentOperation
}

func (p *retryPlanner) Plan(ctx context.Context, r *v1.PlanRequest, opts ...grpc.CallOption) (*v1.PlanResponse, error) {
	p.plans++
	plan, err := p.samplePlanner.Plan(ctx, r, opts...)
	for i, job := range plan.Jobs {
		path := r.Connections[0].Config.AsMap()["root_folder"]
		if override := r.Actions[i].Overrides.AsMap()["root_folder"]; override != nil {
			path = override
		}
		job.Settings, _ = structpb.NewStruct(map[string]any{"root_folder": path})
	}
	return plan, err
}

func (p *retryPlanner) Submit(_ context.Context, r *v1.SubmitRequest, _ ...grpc.CallOption) (*v1.SubmitResponse, error) {
	op := r.Operations[0]
	p.sends = append(p.sends, op)
	if p.deferFirst && len(p.sends) == 1 {
		return &v1.SubmitResponse{Results: []*v1.FulfillmentResult{{TargetId: op.TargetId, Outcome: v1.FulfillmentOutcome_FULFILLMENT_OUTCOME_RETRYABLE, Diagnostic: &v1.FulfillmentDiagnostic{Code: "busy", Retryable: true, RetryAfterSeconds: 30}}}}, nil
	}
	return &v1.SubmitResponse{Results: []*v1.FulfillmentResult{{TargetId: op.TargetId, ExternalId: "new", Status: "queued", Outcome: v1.FulfillmentOutcome_FULFILLMENT_OUTCOME_ACCEPTED}}}, nil
}

func rejectedPlan(t *testing.T) (*Service, *Repository, *retryPlanner, []Target) {
	t.Helper()
	ctx := t.Context()
	repo, pool := routerRebindRepository(t)
	installRouterPlugin(t, pool, 1, "sample.desk", "desk")
	_, err := pool.Exec(ctx, `
 CREATE TABLE request_settings (LIKE public.request_settings INCLUDING ALL);
 CREATE TABLE request_user_limits (LIKE public.request_user_limits INCLUDING ALL);
 CREATE TRIGGER request_integrations_revision BEFORE INSERT OR UPDATE ON request_integrations FOR EACH ROW EXECUTE FUNCTION public.advance_request_editor_revision();
 CREATE TRIGGER request_routing_revision BEFORE INSERT OR UPDATE ON request_routing FOR EACH ROW EXECUTE FUNCTION public.advance_request_editor_revision();
 CREATE TRIGGER request_routes_revision BEFORE INSERT OR UPDATE ON request_routes FOR EACH ROW EXECUTE FUNCTION public.advance_request_editor_revision();
 INSERT INTO request_settings(id,requests_enabled) VALUES(true,true);
 INSERT INTO request_routing(mode,plan_movies) VALUES ('advanced',true);
 INSERT INTO request_integrations(id,name,enabled,base_url,capability_id,installation_id,plugin_config)
 VALUES ('desk','Desk',true,'https://desk.invalid','desk',1,'{"root_folder":"old"}');
 INSERT INTO request_routes(id,name,media_type,position,is_fallback,actions)
 VALUES('both','Both','movie',1,true,'[{"slot":"first","integration_id":"desk","variant_id":"original","required":true},{"slot":"second","integration_id":"desk","variant_id":"dub","required":true}]')`)
	if err != nil {
		t.Fatal(err)
	}
	planner := &retryPlanner{samplePlanner: samplePlanner{variants: []*v1.FulfillmentVariant{{Id: "original", Label: "Original"}, {Id: "dub", Label: "Dub"}}}}
	svc := NewService(repo, nil, nil)
	svc.SetUserRepository(requestUserRepo{})
	svc.SetRouterProvider(groupingProvider{orderProvider{&fakeRouterProvider{}, planner.samplePlanner}, planner})
	fc, err := svc.newFulfillContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	insertLifecycleRequest(t, repo, "retry", 1, 101, StatusApproved)
	req, _, err := repo.ClaimSubmission(ctx, "retry", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	jobs, _, err := svc.planOrders(ctx, *req, fc)
	if err != nil || len(jobs) != 2 {
		t.Fatalf("initial plan: %v %v", jobs, err)
	}
	jobs[0].Status, jobs[0].Dispatch, jobs[0].ExternalID = StatusCompleted, "verified", "healthy"
	jobs[1].Status, jobs[1].Dispatch, jobs[1].ExternalID = StatusFailed, "rejected", "old-ticket"
	if _, err = repo.RecordSubmission(ctx, "retry", *req.SubmitLeaseUntil, jobs, Viewer{}); err != nil {
		t.Fatal(err)
	}
	jobs, err = repo.ListTargets(ctx, "retry")
	if err != nil {
		t.Fatal(err)
	}
	return svc, repo, planner, jobs
}

func TestReplanRetainsResultAndRecovery(t *testing.T) {
	// The same route and variant can now refer to a different result or
	// provider account. A new operation must keep the original selection.
	const original = `{"Job":{"result_id":"dub","recovery":{"owner_binding":"AQ=="}}}`
	old := Target{Status: StatusFailed, Dispatch: dispatchRejected, OperationKey: "old", Job: []byte(original)}
	next := Target{OperationKey: "new", Job: []byte(original)}
	if changes, err := matchRejectedOrders([]Target{old}, []Target{next}); err != nil || len(changes) != 1 || changes[0].next.OperationKey != next.OperationKey {
		t.Fatalf("retry did not start a new operation for the rejected result: %v", err)
	}
	for name, saved := range map[string]string{
		"different result":   `{"Job":{"result_id":"other","recovery":{"owner_binding":"AQ=="}}}`,
		"different owner":    `{"Job":{"result_id":"dub","recovery":{"owner_binding":"Ag=="}}}`,
		"changed replay":     `{"Job":{"result_id":"dub","recovery":{"owner_binding":"AQ==","replay_safe":true}}}`,
		"unknown constraint": `{"Job":{"result_id":"dub","recovery":{"owner_binding":"AQ==","future":true}}}`,
	} {
		old.Job = []byte(saved)
		if _, err := matchRejectedOrders([]Target{old}, []Target{next}); !errors.Is(err, errOrderPlanChanged) {
			t.Errorf("%s: expected order change, got %v", name, err)
		}
	}
}

func TestAdminReplanDatabase(t *testing.T) {
	for _, tc := range []struct {
		name, edit, path string
		plans            int
	}{
		{"unchanged", `SELECT 1`, "old", 1},
		{"connection", `UPDATE request_integrations SET plugin_config='{"root_folder":"corrected"}' WHERE id='desk'`, "corrected", 2},
		{"credentials", `UPDATE request_integrations SET api_key_ref='rotated-key' WHERE id='desk'`, "old", 2},
		{"route", `UPDATE request_routes SET actions=jsonb_set(actions,'{1,overrides}','{"root_folder":"selected"}')`, "selected", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, repo, planner, before := rejectedPlan(t)
			ctx := t.Context()
			if _, err := repo.pool.Exec(ctx, tc.edit); err != nil {
				t.Fatal(err)
			}
			got, err := svc.Retry(ctx, Viewer{IsAdmin: true, UserID: 1}, "retry")
			if err != nil || got.Outcome != OutcomeActive {
				t.Fatalf("corrected retry failed: %v %v", got, err)
			}
			if planner.plans != tc.plans || len(planner.sends) != 1 || planner.sends[0].Job.VariantId != "dub" || planner.sends[0].Job.Settings.AsMap()["root_folder"] != tc.path {
				t.Fatalf("unexpected sends: %v", planner.sends)
			}
			after, err := repo.ListTargets(ctx, "retry")
			if err != nil || len(after) != 2 || after[0].ID != before[0].ID || after[0].ExternalID != "healthy" || after[0].Dispatch != "verified" || after[1].ID != before[1].ID || (after[1].OperationKey == before[1].OperationKey) != (tc.path == "old") || after[1].Dispatch != "accepted" {
				t.Fatalf("wrong retry identity: %+v %v", after, err)
			}
			var archived bool
			err = repo.pool.QueryRow(ctx, `SELECT previous_attempts @> jsonb_build_array(jsonb_build_object('external_id','old-ticket','operation_key',$1::text)) FROM media_request_targets WHERE id=$2`, before[1].OperationKey, before[1].ID).Scan(&archived)
			if err != nil || !archived {
				t.Fatalf("lost attempt: %v", err)
			}
		})
	}
}

func TestUnsafeRetryPlansDatabase(t *testing.T) {
	for _, tc := range []struct{ name, edit string }{
		{"different endpoint", `UPDATE request_integrations SET base_url='https://other.invalid'`},
		{"different installation", `UPDATE request_integrations SET installation_id=2`},
		{"removed selection", `UPDATE request_routes SET actions=actions - 1`},
		{"new priority rule", `INSERT INTO request_routes(id,name,media_type,position,actions) VALUES('new','New','movie',0,'[{"slot":"second","skip":true}]')`},
		{"revoked access", `UPDATE request_settings SET requests_enabled=false; UPDATE request_integrations SET name='Corrected'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, repo, planner, before := rejectedPlan(t)
			ctx := t.Context()
			if _, err := repo.pool.Exec(ctx, tc.edit); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.Retry(ctx, Viewer{IsAdmin: true, UserID: 1}, "retry"); err == nil || len(planner.sends) != 0 {
				t.Errorf("unsafe retry: %v, sends %v", err, planner.sends)
			}
			if (tc.name == "different endpoint" || tc.name == "different installation") && planner.plans != 1 {
				t.Error("replacement provider received existing request")
			}
			after, err := repo.ListTargets(ctx, "retry")
			if err != nil || len(after) != 2 || after[1].OperationKey != before[1].OperationKey || after[1].Dispatch != "rejected" {
				t.Fatalf("rejected work changed: %v", err)
			}
		})
	}
}

func TestAutomaticRetryRoutingDatabase(t *testing.T) {
	for _, tc := range []struct {
		name, edit string
		stale      bool
	}{
		{"higher priority rule", `INSERT INTO request_routes(id,name,media_type,position,actions)
 VALUES('new','New','movie',0,'[{"slot":"second","skip":true}]')`, true},
		{"mode changed", `UPDATE request_routing SET mode='standard'`, true},
		{"movies paused", `UPDATE request_routing SET plan_movies=false`, false},
		{"series enabled", `UPDATE request_routing SET plan_series=true`, false},
		{"requester profile removed", `SELECT 1`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, repo, planner, _ := rejectedPlan(t)
			ctx := t.Context()
			planner.deferFirst = true
			req, err := svc.Retry(ctx, Viewer{IsAdmin: true, UserID: 1}, "retry")
			if err != nil {
				t.Fatal(err)
			}
			jobs, err := repo.ListTargets(ctx, req.ID)
			if err != nil || len(jobs) != 2 || jobs[1].Dispatch != dispatchPrepared || len(planner.sends) != 1 {
				t.Fatalf("expected deferred order: %v %v", jobs, err)
			}
			fc, err := svc.newFulfillContext(ctx)
			if err != nil {
				t.Fatal(err)
			}
			// Simulate an edit after the worker read its routing snapshot.
			if tc.name == "requester profile removed" {
				svc.SetProfileStores(profileBlockStores{})
			}
			if _, err = repo.pool.Exec(ctx, tc.edit+`; UPDATE media_request_targets SET retry_after=now() WHERE dispatch='prepared'`); err != nil {
				t.Fatal(err)
			}
			if _, err = svc.reconcileRequest(ctx, *req, fc, false); err != nil {
				t.Fatal(err)
			}
			jobs, err = repo.ListTargets(ctx, req.ID)
			wantSends, wantDispatch := 2, dispatchAccepted
			if tc.stale {
				wantSends, wantDispatch = 1, dispatchRejected
			}
			if err != nil || len(planner.sends) != wantSends || len(jobs) != 2 || jobs[1].Dispatch != wantDispatch || jobs[1].Attempt != wantSends {
				t.Fatalf("automatic retry: sends=%d orders=%+v err=%v", len(planner.sends), jobs, err)
			}
		})
	}
}

func TestRetryWithLiveOptionalDatabase(t *testing.T) {
	for _, changed := range []bool{false, true} {
		svc, repo, planner, before := rejectedPlan(t)
		ctx := t.Context()
		_, err := repo.pool.Exec(ctx, `
			UPDATE media_requests SET outcome='active',status='downloading';
			UPDATE media_request_targets SET status='downloading',dispatch='accepted',job=job||'{"optional":true}' WHERE external_id='healthy';
			INSERT INTO media_request_targets(request_id, integration_id, integration_kind, quality, job, operation_key, status, dispatch)
			  SELECT request_id,integration_id,integration_kind,quality,job||'{"optional":true}','failed-extra','failed','rejected'
			  FROM media_request_targets WHERE external_id='old-ticket'`)
		if err != nil {
			t.Fatal(err)
		}
		if changed {
			if _, err := repo.pool.Exec(ctx, `UPDATE request_integrations SET plugin_config='{"root_folder":"corrected"}'`); err != nil {
				t.Fatal(err)
			}
		}
		admin := Viewer{IsAdmin: true, UserID: 1}
		var got *Request
		if changed {
			got, err = svc.Retry(ctx, admin, "retry")
		} else {
			// Two admins may retry the same partial failure concurrently.
			type result struct {
				req *Request
				err error
			}
			results := make(chan result, 2)
			for range 2 {
				go func() {
					reopened, e := svc.Retry(ctx, admin, "retry")
					results <- result{reopened, e}
				}()
			}
			first, second := <-results, <-results
			if first.err != nil {
				first, second = second, first
			}
			if !errors.Is(second.err, ErrInvalidState) {
				t.Fatalf("concurrent retry: %v", second.err)
			}
			got, err = first.req, first.err
		}
		if err != nil || got.Outcome != OutcomeActive || len(planner.sends) != 1 || planner.sends[0].Job.VariantId != "dub" {
			t.Fatalf("required retry: %v %v sends %v", got, err, planner.sends)
		}
		if _, err := svc.Retry(ctx, admin, "retry"); err == nil || len(planner.sends) != 1 {
			t.Fatalf("repeated retry: %v", err)
		}
		if err := repo.observeOperation(ctx, before[1], dispatchAccepted, StatusQueued, "late", ""); err != nil {
			t.Fatal(err)
		}
		after, err := repo.ListTargets(ctx, "retry")
		if err != nil || len(after) != 3 || after[0].ExternalID != "healthy" || after[0].Status != StatusDownloading || after[1].ExternalID != "new" || after[2].Dispatch != dispatchRejected {
			t.Fatalf("unexpected targets: %+v %v", after, err)
		}
	}
}

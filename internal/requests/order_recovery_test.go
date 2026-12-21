package requests

import (
	"errors"
	"testing"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

func TestAdminOrderRecoveryDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	enableOrderRequests(t, repo)
	ctx := t.Context()
	client := &lostReply{samplePlanner: samplePlanner{variants: []*v1.FulfillmentVariant{{Id: "order", Label: "Manual order", IsDefault: true}}}}
	svc := NewService(repo, nil, nil)
	svc.SetUserRepository(requestUserRepo{})
	svc.SetRouterProvider(recoverProvider{orderProvider{&fakeRouterProvider{}, client.samplePlanner}, client})
	svc.SetEntitlementResolver(fixedCeiling{q: "1080p"})
	desk := routerInst("desk")
	desk.APIKeyRef = ""
	if _, err := repo.CreateIntegration(ctx, desk); err != nil {
		t.Fatal(err)
	}
	fc := &fulfillContext{integrations: []Integration{desk}, activation: RoutingSettings{PlanMovies: true}}
	lost := func(id string, tmdb int) Target {
		req := insertLifecycleRequest(t, repo, id, 1, tmdb, StatusApproved)
		_, err := svc.submitApprovedRequest(ctx, *req, Viewer{}, fc)
		if err != nil {
			t.Fatal(err)
		}
		targets, err := repo.ListTargets(ctx, id)
		if err != nil || len(targets) != 1 || targets[0].Dispatch != "uncertain" {
			t.Fatalf("expected one uncertain target, %v, %v", targets, err)
		}
		return targets[0]
	}
	admin := Viewer{IsAdmin: true, UserID: 1}
	checkRecoveryDecisions(t, svc, repo, client, admin, lost)
	var err error
	crashed := lost("crashed", 103)
	if _, err = pool.Exec(ctx, `UPDATE media_request_targets SET dispatch='sending' WHERE id=$1`, crashed.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.ConfirmOrderRejection(ctx, admin, crashed.RequestID, crashed.ID, crashed.Attempt); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("in-flight order was rejected: %v", err)
	}
	blocked := lost("blocked", 104)
	if _, err = pool.Exec(ctx, `UPDATE media_request_targets SET dispatch='prepared', job=jsonb_set(job,'{UHD}','true'::jsonb) WHERE id=$1`, blocked.ID); err != nil {
		t.Fatal(err)
	}
	req, err := repo.GetRequest(ctx, blocked.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	targets, err := repo.ListTargets(ctx, blocked.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	gotReq, err := svc.processOrders(ctx, *req, fc, targets)
	if err != nil || gotReq.Outcome != OutcomeFailed || client.sends != 4 {
		t.Fatalf("revoked 4K permission: %v %v", gotReq, err)
	}
	desk.Enabled = false
	if _, err = repo.UpdateIntegration(ctx, desk); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.RecheckOrder(ctx, admin, crashed.RequestID, crashed.ID); !errors.Is(err, ErrIntegrationUnreachable) {
		t.Fatalf("disabled provider %v", err)
	}
	jobs, err := repo.ListTargets(ctx, crashed.RequestID)
	if err == nil && jobs[0].LastError != "The original request destination is disabled or has changed." {
		t.Fatalf("missing destination hold reason: %q", jobs[0].LastError)
	}
	if err != nil || jobs[0].Dispatch != "sending" {
		t.Fatalf("in-flight target changed: %v", err)
	}
	if _, err = pool.Exec(ctx, `UPDATE media_request_targets SET updated_at=now()-interval '10 minutes' WHERE id=$1`, crashed.ID); err != nil {
		t.Fatal(err)
	}
	got, err := svc.RecheckOrder(ctx, admin, crashed.RequestID, crashed.ID)
	if err != nil || got.Dispatch != "uncertain" || client.sends != 4 {
		t.Fatalf("lost worker outcome %v %v", got, err)
	}
}

func checkRecoveryDecisions(t *testing.T, svc *Service, repo *Repository, client *lostReply, admin Viewer, lost func(string, int) Target) {
	t.Helper()
	ctx := t.Context()
	order := lost("recover", 101)
	if _, err := svc.RecheckOrder(ctx, Viewer{}, order.RequestID, order.ID); !errors.Is(err, ErrForbidden) {
		t.Fatal(err)
	}
	if _, err := svc.RecheckOrder(ctx, admin, "other", order.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	got, err := svc.RecheckOrder(ctx, admin, order.RequestID, order.ID)
	if err != nil || got.Dispatch != "accepted" || got.ExternalID != "ticket" || client.sends != 1 {
		t.Fatalf("recheck %v sends %d: %v", got, client.sends, err)
	}
	checkEvent := func(order Target, kind string) {
		t.Helper()
		events, err := repo.ListEvents(ctx, order.RequestID, 12)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range events {
			if e.EventType == kind && e.ActorUserID != nil && *e.ActorUserID == admin.UserID {
				return
			}
		}
		t.Fatalf("no administrator audit event: %v", events)
	}
	checkEvent(order, "order_rechecked")
	if _, err = svc.ConfirmOrderRejection(ctx, admin, order.RequestID, order.ID, order.Attempt); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("accepted order was rejected: %v", err)
	}
	unconfirmed := lost("confirm", 102)
	if _, err = svc.ConfirmOrderRejection(ctx, Viewer{}, unconfirmed.RequestID, unconfirmed.ID, unconfirmed.Attempt); !errors.Is(err, ErrForbidden) {
		t.Fatal(err)
	}
	if _, err = svc.ConfirmOrderRejection(ctx, admin, unconfirmed.RequestID, unconfirmed.ID, unconfirmed.Attempt+1); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("wrong attempt rejected: %v", err)
	}
	got, err = svc.ConfirmOrderRejection(ctx, admin, unconfirmed.RequestID, unconfirmed.ID, unconfirmed.Attempt)
	if err != nil || got.Dispatch != "rejected" || got.Status != StatusFailed || client.sends != 2 {
		t.Fatalf("confirm %v sends %d: %v", got, client.sends, err)
	}
	if _, err = svc.ConfirmOrderRejection(ctx, admin, unconfirmed.RequestID, unconfirmed.ID, unconfirmed.Attempt); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("repeated confirmation: %v", err)
	}
	checkEvent(unconfirmed, "order_rejection_confirmed")
	parent, err := repo.GetRequest(ctx, unconfirmed.RequestID)
	if err != nil || parent.Outcome != OutcomeFailed {
		t.Fatalf("not available for retry %v %v", parent, err)
	}

}

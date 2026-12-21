package requests

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestRetireOrderDatabase(t *testing.T) {
	for _, mode := range []string{"disabled", "uninstalled"} {
		t.Run(mode, func(t *testing.T) {
			svc, repo, planner, _ := rejectedPlan(t)
			ctx := t.Context()
			admin := Viewer{IsAdmin: true, UserID: 1}
			if _, err := svc.Retry(ctx, admin, "retry"); err != nil {
				t.Fatal(err)
			}
			jobs, err := repo.ListTargets(ctx, "retry")
			if err != nil || len(jobs) != 2 || jobs[1].Dispatch != dispatchAccepted {
				t.Fatalf("missing accepted job: %v", err)
			}
			job := jobs[1]
			args := OrderRetirement{RequestID: job.RequestID, TargetID: job.ID, Attempt: job.Attempt, ConnectionID: job.IntegrationID, ConfirmStopped: true}
			refuse := func(input OrderRetirement) {
				t.Helper()
				if err := repo.RetireOrder(ctx, input); !errors.Is(err, ErrInvalidState) && !errors.Is(err, ErrInvalidInput) {
					t.Fatalf("unsafe retirement %+v: %v", input, err)
				}
			}
			refuse(args)
			if mode == "uninstalled" {
				uninstallRouterPlugin(t, repo.pool, 1)
			} else if _, err = repo.pool.Exec(ctx, `UPDATE request_integrations SET enabled=false`); err != nil {
				t.Fatal(err)
			}
			checkRetirementGuards(t, repo, args, jobs[0].ID, refuse)
			if err = repo.RetireOrder(ctx, args); err != nil {
				t.Fatal(err)
			}
			refuse(args)
			checkRetiredOrder(t, repo, job)
			if _, err = repo.pool.Exec(ctx, `UPDATE request_routes SET actions='[]'`); err != nil {
				t.Fatal(err)
			}
			if err = repo.DeleteIntegrationConditional(ctx, job.IntegrationID, -1); err != nil {
				t.Fatal(err)
			}
			installRouterPlugin(t, repo.pool, 2, "replacement.desk", "desk")
			insertRouterServer(t, repo, job.IntegrationID, "desk", 2)
			if _, err = svc.Retry(ctx, admin, job.RequestID); err == nil || len(planner.sends) != 1 {
				t.Fatalf("redirected order: %v", err)
			}
		})
	}
}

func checkRetirementGuards(t *testing.T, repo *Repository, args OrderRetirement, other int64, refuse func(OrderRetirement)) {
	t.Helper()
	for _, change := range []func(*OrderRetirement){
		func(o *OrderRetirement) { o.ConfirmStopped = false },
		func(o *OrderRetirement) { o.TargetID = other },
		func(o *OrderRetirement) { o.Attempt++ },
		func(o *OrderRetirement) { o.ConnectionID = "other" },
		func(o *OrderRetirement) { o.RequestID = "other" },
	} {
		invalid := args
		change(&invalid)
		refuse(invalid)
	}

	ctx := t.Context()
	if _, err := repo.pool.Exec(ctx, `UPDATE request_integrations SET base_url='https://other.invalid'`); err != nil {
		t.Fatal(err)
	}
	refuse(args)
	if _, err := repo.pool.Exec(ctx, `UPDATE request_integrations SET base_url='https://desk.invalid'`); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"prepared", "sending", "uncertain"} {
		if _, err := repo.pool.Exec(ctx, `UPDATE media_request_targets SET dispatch=$1 WHERE id=$2`, state, args.TargetID); err != nil {
			t.Fatal(err)
		}
		refuse(args)
	}
	if _, err := repo.pool.Exec(ctx, `UPDATE media_request_targets SET dispatch='accepted',status='downloading',download_phase='downloading' WHERE id=$1`, args.TargetID); err != nil {
		t.Fatal(err)
	}
}

func checkRetiredOrder(t *testing.T, repo *Repository, job Target) {
	t.Helper()
	ctx := t.Context()
	after, err := repo.ListTargets(ctx, job.RequestID)
	if err != nil || len(after) != 2 || after[0].Dispatch != "verified" || after[1].Dispatch != dispatchRejected || after[1].Status != StatusFailed || after[1].ExternalID != job.ExternalID || after[1].Attempt != job.Attempt || after[1].Download != nil {
		t.Fatalf("lost order identity: %v", err)
	}
	parent, err := repo.GetRequest(ctx, job.RequestID)
	if err != nil || parent.Outcome != OutcomeFailed {
		t.Fatalf("did not settle: %v", err)
	}
	events, err := repo.ListEvents(ctx, job.RequestID, 50)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, e := range events {
		if e.EventType == "order_retired" && e.ActorUserID == nil && strings.Contains(e.Message, "local CLI") && strings.Contains(e.Message, fmt.Sprintf("order %d, attempt %d", job.ID, job.Attempt)) {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("audit: %v", events)
	}

	var history bool
	err = repo.pool.QueryRow(ctx, `SELECT previous_attempts @> '[{"external_id":"old-ticket","outcome":"rejected"},{"external_id":"new","outcome":"stopped","attempt":1}]'::jsonb FROM media_request_targets WHERE id=$1`, job.ID).Scan(&history)
	if err != nil || !history {
		t.Fatalf("missing attempt history: %v", err)
	}
}

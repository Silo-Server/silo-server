package requests

import (
	"context"
	"errors"
	"testing"
)

func TestAdminQueueNeedsAnAdmin(t *testing.T) {
	svc := newTestService(newFakeStore())
	member := testViewer(1)
	if _, err := svc.CountAdminViews(context.Background(), member, false); !errors.Is(err, ErrForbidden) {
		t.Fatalf("counts: err = %v, want ErrForbidden", err)
	}
	if _, err := svc.ListRequestEvents(context.Background(), member, "r1"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("events: err = %v, want ErrForbidden", err)
	}
}

func TestAdminFulfillmentQueueDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	admin := Viewer{IsAdmin: true}
	svc := NewService(repo, nil, nil)
	for i, dispatch := range []string{"prepared", "sending", "uncertain", "accepted", "verified", "rejected"} {
		status := StatusQueued
		if dispatch == "verified" {
			status = StatusCompleted
		}
		insertLifecycleRequest(t, repo, dispatch, 1, 100+i, status)
		if dispatch == "rejected" {
			if _, err := pool.Exec(ctx, "UPDATE media_requests SET outcome='failed' WHERE id='rejected'"); err != nil {
				t.Fatal(err)
			}
			status = StatusFailed
		}
		if _, err := repo.CreateTarget(ctx, Target{RequestID: dispatch, Status: status, Dispatch: dispatch, OperationKey: dispatch, Job: []byte("{}")}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ id, dispatch string }{{"accepted", "verified"}, {"verified", "accepted"}} {
		target := Target{RequestID: tc.id, Status: StatusCompleted, Dispatch: tc.dispatch, OperationKey: "extra-" + tc.id, Job: []byte("{}")}
		if tc.id == "verified" {
			target.Job = []byte(`{"optional":true}`)
			target.Status = StatusQueued
		}
		if _, err := repo.CreateTarget(ctx, target); err != nil {
			t.Fatal(err)
		}
	}
	counts, err := svc.CountAdminViews(ctx, admin, true)
	if err != nil || counts.All != 6 || counts.Queued != 1 || counts.Available != 1 {
		t.Fatalf("delivery totals: %+v, %v", counts, err)
	}
	for view, want := range map[AdminView]string{"queued": "accepted", "available": "verified"} {
		rows, err := svc.ListAdmin(ctx, admin, ListFilter{View: view})
		if err != nil || len(rows) != 1 || rows[0].ID != want {
			t.Fatalf("%s: got %+v, %v; want only %s", view, rows, err, want)
		}
		if view == "available" && !rows[0].Targets[1].Optional {
			t.Fatal("pending extra must be marked optional")
		}
	}
}

func TestAdminLegacyDeliveryDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	admin := Viewer{IsAdmin: true}
	svc := NewService(repo, nil, &fakePresence{available: map[MediaType]map[int]bool{MediaTypeMovie: {100: true}}})
	for i, id := range []string{"scanned", "provider-only", "unsent"} {
		insertLifecycleRequest(t, repo, id, 1, 100+i, StatusCompleted)
		if id != "unsent" {
			if _, err := repo.CreateTarget(ctx, Target{RequestID: id, Quality: Quality1080p, ExternalID: "provider-id", Status: StatusCompleted}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// More than a page of newer provider completions without library
	// matches must not hide an older delivery or truncate the total.
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_requests(id,media_type,tmdb_id,title,status,requested_by_user_id,requested_by_profile_id)
		SELECT 'unscanned-'||i,'movie',1000+i,'Unscanned','completed',1,'profile'
		FROM generate_series(1,600) i`); err != nil {
		t.Fatal(err)
	}
	// The catalog is stubbed. Count only the request and target reads,
	// allowing three batches for this sparse history plus the aggregate.
	before := pool.Stat().AcquireCount()
	counts, err := svc.CountAdminViews(ctx, admin, true)
	if reads := pool.Stat().AcquireCount() - before; reads > 7 {
		t.Errorf("delivery totals took %d reads, want at most 7", reads)
	}
	if err != nil || counts.Queued != 1 || counts.Available != 1 {
		t.Fatalf("delivery totals: %+v, %v", counts, err)
	}
	for view, want := range map[AdminView]string{"queued": "provider-only", "available": "scanned"} {
		before := pool.Stat().AcquireCount()
		rows, err := svc.ListAdmin(ctx, admin, ListFilter{View: view, Limit: 1})
		if reads := pool.Stat().AcquireCount() - before; reads > 6 {
			t.Errorf("%s took %d reads, want at most 6", view, reads)
		}
		if err != nil || len(rows) != 1 || rows[0].ID != want {
			t.Fatalf("%s: got %+v, %v; want only %s", view, rows, err, want)
		}
	}
}

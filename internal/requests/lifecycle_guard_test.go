package requests

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// lifecycleTestRepository gives each test its own schema holding copies of the
// migrated request tables, so the guarded writes run against the real columns
// and constraints without touching shared rows.
func lifecycleTestRepository(t *testing.T) (*Repository, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	admin, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("request_lifecycle_%d", time.Now().UnixNano())
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err = admin.Exec(t.Context(), `CREATE SCHEMA `+quoted); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), `DROP SCHEMA `+quoted+` CASCADE`) })
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	for _, table := range []string{"media_request_titles", "media_requests", "media_request_events", "media_request_targets", "request_integrations", "request_routing", "request_routes", "media_request_follows"} {
		if _, err = pool.Exec(t.Context(), `CREATE TABLE `+table+` (LIKE public.`+table+` INCLUDING ALL)`); err != nil {
			t.Fatalf("copy %s: %v", table, err)
		}
	}
	return NewRepository(pool, nil), pool
}

func insertLifecycleRequest(t *testing.T, repo *Repository, id string, userID, tmdbID int, status Status) *Request {
	t.Helper()
	req, err := repo.CreateRequest(t.Context(), CreateRequestRecord{
		ID:        id,
		Input:     CreateRequestInput{MediaType: MediaTypeMovie, TMDBID: tmdbID, Title: "Title " + id},
		Status:    status,
		Outcome:   OutcomeActive,
		Requester: Viewer{UserID: userID, ProfileID: "profile"},
	})
	if err != nil {
		t.Fatalf("create %s: %v", id, err)
	}
	return req
}

func TestReplaceFailedIsScopedToRequesterDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	insertLifecycleRequest(t, repo, "mine-failed", 1, 303, StatusApproved)
	insertLifecycleRequest(t, repo, "theirs-failed", 2, 404, StatusApproved)
	// Two accounts' failed requests for one title can coexist; the active-title
	// unique index only covers active rows.
	if _, err := pool.Exec(ctx, `UPDATE media_requests SET outcome = 'failed', tmdb_id = 303`); err != nil {
		t.Fatal(err)
	}
	insertLifecycleRequest(t, repo, "mine-other-title", 1, 505, StatusApproved)
	if _, err := pool.Exec(ctx, `UPDATE media_requests SET outcome = 'failed' WHERE id = 'mine-other-title'`); err != nil {
		t.Fatal(err)
	}

	if _, err := repo.CreateRequest(ctx, CreateRequestRecord{
		ID:            "mine-again",
		Input:         CreateRequestInput{MediaType: MediaTypeMovie, TMDBID: 303, Title: "Again"},
		Status:        StatusPending,
		Outcome:       OutcomeActive,
		Requester:     Viewer{UserID: 1, ProfileID: "profile"},
		ReplaceFailed: true,
		Quota:         &QuotaCheck{UserID: 1, WindowStart: time.Now().Add(-time.Hour), MaxRequests: 1},
	}); err != nil {
		t.Fatalf("re-request: %v", err)
	}
	if _, err := repo.GetRequest(ctx, "mine-failed"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("requester's failed row: err = %v, want deleted", err)
	}
	if _, err := repo.GetRequest(ctx, "theirs-failed"); err != nil {
		t.Fatalf("other account's failed row: %v, want kept", err)
	}
	if _, err := repo.GetRequest(ctx, "mine-other-title"); err != nil {
		t.Fatalf("other title's failed row: %v, want kept", err)
	}
}

func TestDeleteFailedRequestDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	insertLifecycleRequest(t, repo, "failed", 1, 101, StatusApproved)
	insertLifecycleRequest(t, repo, "partly-delivered", 1, 102, StatusApproved)
	insertLifecycleRequest(t, repo, "active", 1, 103, StatusApproved)
	if _, err := pool.Exec(ctx, `UPDATE media_requests SET outcome = 'failed' WHERE id <> 'active'`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_request_targets (request_id, quality, status)
		VALUES ('partly-delivered', '1080p', 'completed'), ('partly-delivered', '2160p', 'failed')`); err != nil {
		t.Fatal(err)
	}

	if err := repo.DeleteFailed(ctx, "failed"); err != nil {
		t.Fatalf("delete failed request: %v", err)
	}
	if _, err := repo.GetRequest(ctx, "failed"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("failed request after delete: err = %v, want ErrNotFound", err)
	}
	for _, id := range []string{"partly-delivered", "active"} {
		if err := repo.DeleteFailed(ctx, id); !errors.Is(err, ErrInvalidState) {
			t.Fatalf("delete %s: err = %v, want ErrInvalidState", id, err)
		}
		if _, err := repo.GetRequest(ctx, id); err != nil {
			t.Fatalf("%s after refused delete: %v, want kept", id, err)
		}
	}
	if err := repo.DeleteFailed(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete missing: err = %v, want ErrNotFound", err)
	}
}

// The library completes an approved request only when it delivered nothing:
// one that delivered a quality is a retry resending the rest.
func TestMarkAvailableLeavesARetryResendingATierDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	insertLifecycleRequest(t, repo, "retrying", 1, 101, StatusApproved)
	insertLifecycleRequest(t, repo, "fresh", 1, 102, StatusApproved)
	if _, err := pool.Exec(ctx, `INSERT INTO media_request_targets (request_id, quality, status)
		VALUES ('retrying', '1080p', 'completed')`); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.MarkAvailable(ctx, "retrying", Viewer{}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("retrying: err = %v, want ErrInvalidState", err)
	}
	if req, err := repo.MarkAvailable(ctx, "fresh", Viewer{}); err != nil || req.Status != StatusCompleted {
		t.Fatalf("fresh: request = %+v, err = %v, want completed", req, err)
	}
}

func TestApproveTwiceSubmitsOnce(t *testing.T) {
	store := newFakeStore()
	store.integrations = []Integration{routerInst("router-1")}
	store.requests["r1"] = &Request{ID: "r1", MediaType: MediaTypeMovie, TMDBID: 550, Status: StatusPending, Outcome: OutcomeActive}
	svc, router := newRoutedService(store)
	admin := Viewer{UserID: 1, IsAdmin: true}

	if _, err := svc.Approve(context.Background(), admin, "r1"); err != nil {
		t.Fatalf("first approve: %v", err)
	}
	if _, err := svc.Approve(context.Background(), admin, "r1"); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("second approve: err = %v, want ErrInvalidState", err)
	}
	if router.fulfillCalls != 1 {
		t.Fatalf("fulfill calls = %d, want 1", router.fulfillCalls)
	}
}

func TestApproveKeepsApprovalWhenSubmissionFails(t *testing.T) {
	store := newFakeStore()
	store.integrations = []Integration{routerInst("router-1")}
	store.requests["r1"] = &Request{ID: "r1", MediaType: MediaTypeMovie, TMDBID: 550, Status: StatusPending, Outcome: OutcomeActive}
	router := &fakeRouterProvider{fulfillErr: ErrIntegrationUnreachable}
	svc := newTestService(store)
	svc.SetRouterProvider(router)

	req, err := svc.Approve(context.Background(), Viewer{UserID: 1, IsAdmin: true}, "r1")
	if err != nil {
		t.Fatalf("Approve returned error: %v", err)
	}
	if req.Status != StatusApproved || req.Outcome != OutcomeActive {
		t.Fatalf("request = %s/%s, want approved/active", req.Status, req.Outcome)
	}
	if req.LastError == "" || req.NextSubmitAt == nil {
		t.Fatalf("request = %+v, want the failure recorded and a retry scheduled", req)
	}

	// A reconcile pass during the backoff does not call the router again.
	if _, err := svc.submitApprovedRequest(context.Background(), *req, Viewer{}, nil); err != nil {
		t.Fatalf("resubmit during backoff: %v", err)
	}
	if router.fulfillCalls != 1 {
		t.Fatalf("fulfill calls = %d, want 1 (backoff not elapsed)", router.fulfillCalls)
	}
}

// lapsingRouter succeeds, but while the call is in flight its claim lapses and
// meanwhile changes the request as another actor would.
type lapsingRouter struct {
	*fakeRouterProvider
	store     *fakeStore
	meanwhile func(req *Request)
}

func (r lapsingRouter) Fulfill(ctx context.Context, installationID int, capabilityID string, req Request, qualities []Quality, conns []ResolvedRouterConnection) ([]RouterTarget, string, error) {
	r.store.mu.Lock()
	r.meanwhile(r.store.requests[req.ID])
	r.store.mu.Unlock()
	return r.fakeRouterProvider.Fulfill(ctx, installationID, capabilityID, req, qualities, conns)
}

func TestSubmitSuccessWithExpiredLeaseIsDropped(t *testing.T) {
	for _, tc := range []struct {
		name      string
		meanwhile func(req *Request)
		want      func(req *Request) bool
	}{
		{
			name: "withdrawn",
			meanwhile: func(req *Request) {
				req.SubmitLeaseUntil = nil
				req.Outcome = OutcomeCancelled
			},
			want: func(req *Request) bool { return req.Outcome == OutcomeCancelled },
		},
		{
			name: "claimed again",
			meanwhile: func(req *Request) {
				newer := time.Now().Add(time.Hour)
				req.SubmitLeaseUntil = &newer
			},
			want: func(req *Request) bool {
				return req.Status == StatusApproved && req.Outcome == OutcomeActive && req.SubmitLeaseUntil != nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			store.integrations = []Integration{routerInst("router-1")}
			store.requests["r1"] = &Request{ID: "r1", MediaType: MediaTypeMovie, TMDBID: 550, Status: StatusApproved, Outcome: OutcomeActive}
			svc := newTestService(store)
			svc.SetRouterProvider(lapsingRouter{&fakeRouterProvider{}, store, tc.meanwhile})

			req, err := svc.submitApprovedRequest(context.Background(), *store.requests["r1"], Viewer{}, nil)
			if err != nil {
				t.Fatalf("submit: %v", err)
			}
			if !tc.want(req) {
				t.Fatalf("request = %+v, want the state the other actor left", req)
			}
			if targets := store.targets["r1"]; len(targets) != 0 {
				t.Fatalf("targets = %+v, want none recorded by the stale attempt", targets)
			}
		})
	}
}

func TestSubmitKeepsFailedTargetWhenEntitlementLookupFails(t *testing.T) {
	store := newFakeStore()
	store.integrations = []Integration{routerInst("router-1")}
	store.requests["r1"] = &Request{ID: "r1", MediaType: MediaTypeMovie, TMDBID: 550, Status: StatusQueued, Outcome: OutcomeFailed}
	store.targets = map[string][]Target{"r1": {
		{ID: 1, RequestID: "r1", IntegrationID: "router-1", Quality: Quality1080p, Status: StatusCompleted},
		{ID: 2, RequestID: "r1", Quality: Quality2160p, Status: StatusFailed, LastError: "radarr 4k unreachable"},
	}}
	store.targetSeq = 2
	svc := newTestService(store)
	svc.SetRouterProvider(&fakeRouterProvider{})
	svc.SetEntitlementResolver(failingCeiling{})

	if _, err := svc.Retry(context.Background(), Viewer{UserID: 1, IsAdmin: true}, "r1"); err != nil {
		t.Fatalf("Retry returned error: %v", err)
	}
	targets, _ := store.ListTargets(context.Background(), "r1")
	if len(targets) != 2 {
		t.Fatalf("targets = %+v, want the failed 4K target kept after a failed entitlement lookup", targets)
	}
}

// A Retry whose resend errors keeps the failed tier's target through the
// backoff, so the failure stays visible and the next attempt still resends
// that tier; a resend that reaches the router replaces it.
func TestRetryKeepsFailedTargetUntilResendRecorded(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	store.integrations = []Integration{routerInst("router-1")}
	store.requests["r1"] = &Request{ID: "r1", MediaType: MediaTypeMovie, TMDBID: 550, Status: StatusQueued, Outcome: OutcomeFailed}
	store.targets = map[string][]Target{"r1": {
		{ID: 1, RequestID: "r1", IntegrationID: "router-1", Quality: Quality1080p, Status: StatusCompleted},
		{ID: 2, RequestID: "r1", Quality: Quality2160p, Status: StatusFailed, LastError: "radarr 4k unreachable"},
	}}
	store.targetSeq = 2
	svc, router := newRoutedService(store)
	router.fulfillErr = errors.New("router unreachable")

	req, err := svc.Retry(ctx, Viewer{UserID: 1, IsAdmin: true}, "r1")
	if err != nil {
		t.Fatalf("Retry returned error: %v", err)
	}
	if req.Status != StatusApproved || req.Outcome != OutcomeActive {
		t.Fatalf("request = %s/%s, want approved/active in backoff", req.Status, req.Outcome)
	}
	targets, _ := store.ListTargets(ctx, "r1")
	if len(targets) != 2 {
		t.Fatalf("targets = %+v, want the failed 4K target kept while the resend backs off", targets)
	}

	store.requests["r1"].NextSubmitAt = nil
	router.fulfillErr = nil
	router.gotQualities = nil
	req, err = svc.submitApprovedRequest(ctx, *store.requests["r1"], Viewer{}, nil)
	if err != nil {
		t.Fatalf("second attempt: %v", err)
	}
	if !slices.Equal(router.gotQualities, []Quality{Quality2160p}) {
		t.Fatalf("resent qualities = %v, want 2160p", router.gotQualities)
	}
	if req.Status != StatusQueued || req.Outcome != OutcomeActive {
		t.Fatalf("request = %s/%s, want queued/active", req.Status, req.Outcome)
	}
	targets, _ = store.ListTargets(ctx, "r1")
	if len(targets) != 2 || !slices.ContainsFunc(targets, func(t Target) bool { return t.Quality == Quality2160p && t.Status == StatusQueued }) {
		t.Fatalf("targets = %+v, want the completed 1080p and the queued 2160p resend", targets)
	}
}

// pollingRouter runs during before each Fulfill call, to interleave another
// API server's work with a submission's router call.
type pollingRouter struct {
	*fakeRouterProvider
	during func()
}

func (p *pollingRouter) Fulfill(ctx context.Context, installationID int, capabilityID string, req Request, qualities []Quality, conns []ResolvedRouterConnection) ([]RouterTarget, string, error) {
	p.during()
	return p.fakeRouterProvider.Fulfill(ctx, installationID, capabilityID, req, qualities, conns)
}

// A status poll that read a target as queued before it failed, and lands
// while a Retry is resending that failed tier, leaves the target and the
// request alone, so the resend is recorded.
func TestStalePollDoesNotFailRetryInFlight(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	store.integrations = []Integration{routerInst("router-1")}
	store.requests["r1"] = &Request{ID: "r1", MediaType: MediaTypeMovie, TMDBID: 550, Status: StatusQueued, Outcome: OutcomeFailed}
	store.targets = map[string][]Target{"r1": {
		{ID: 1, RequestID: "r1", IntegrationID: "router-1", Quality: Quality1080p, Status: StatusCompleted},
		{ID: 2, RequestID: "r1", IntegrationID: "router-1", Quality: Quality2160p, Status: StatusFailed, ExternalID: "4k"},
	}}
	store.targetSeq = 2
	svc := newTestService(store)
	stale := []Target{store.targets["r1"][0], store.targets["r1"][1]}
	stale[1].Status = StatusQueued
	svc.SetRouterProvider(&pollingRouter{fakeRouterProvider: &fakeRouterProvider{}, during: func() {
		req := *store.requests["r1"]
		if _, err := svc.applyTargetStatuses(ctx, newCompletionCheck(req, nil), stale,
			[]RouterTargetStatus{{Quality: Quality2160p, ConnectionID: "router-1", Status: StatusFailed}}); err != nil {
			t.Errorf("stale poll: %v", err)
		}
	}})

	req, err := svc.Retry(ctx, Viewer{UserID: 1, IsAdmin: true}, "r1")
	if err != nil {
		t.Fatalf("Retry returned error: %v", err)
	}
	if req.Status != StatusQueued || req.Outcome != OutcomeActive {
		t.Fatalf("request = %s/%s, want queued/active with the resend recorded", req.Status, req.Outcome)
	}
}

// RecordSubmission replaces a resent quality's failed target in the same
// transaction that records the resend, and a write it refuses or rolls back
// leaves the failure in place.
func TestRecordSubmissionReplacesFailedTargetDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	insertLifecycleRequest(t, repo, "r1", 1, 101, StatusApproved)
	if _, err := pool.Exec(ctx, `INSERT INTO media_request_targets (request_id, quality, status, last_error)
		VALUES ('r1', '1080p', 'completed', ''), ('r1', '2160p', 'failed', 'radarr 4k unreachable')`); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := repo.ClaimSubmission(ctx, "r1", time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}
	lease := *claimed.SubmitLeaseUntil
	statuses := func() map[Quality]Status {
		t.Helper()
		targets, err := repo.ListTargets(ctx, "r1")
		if err != nil {
			t.Fatal(err)
		}
		out := map[Quality]Status{}
		for _, target := range targets {
			out[target.Quality] = target.Status
		}
		return out
	}
	kept := map[Quality]Status{Quality1080p: StatusCompleted, Quality2160p: StatusFailed}
	resend := []Target{{Quality: Quality2160p, Status: StatusQueued, ExternalID: "4k"}}

	if _, err := repo.RecordSubmission(ctx, "r1", lease.Add(-time.Second), resend, Viewer{}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("stale lease: err = %v, want ErrInvalidState", err)
	}
	if got := statuses(); !maps.Equal(got, kept) {
		t.Fatalf("after stale record: targets = %v, want %v", got, kept)
	}
	if _, err := repo.RecordSubmission(ctx, "r1", lease, []Target{{Quality: Quality2160p, Status: "bogus"}}, Viewer{}); err == nil {
		t.Fatal("invalid target recorded, want an error")
	}
	if got := statuses(); !maps.Equal(got, kept) {
		t.Fatalf("after rolled-back record: targets = %v, want %v", got, kept)
	}

	req, err := repo.RecordSubmission(ctx, "r1", lease, resend, Viewer{})
	if err != nil {
		t.Fatalf("record resend: %v", err)
	}
	if want := (map[Quality]Status{Quality1080p: StatusCompleted, Quality2160p: StatusQueued}); !maps.Equal(statuses(), want) {
		t.Fatalf("after resend: targets = %v, want %v", statuses(), want)
	}
	if req.Status != StatusQueued || req.Outcome != OutcomeActive {
		t.Fatalf("request = %s/%s, want queued/active", req.Status, req.Outcome)
	}
}

// A status report for a target another pass already finished leaves the
// target and its request alone.
func TestUpdateTargetStatusLeavesFinishedTargetDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	insertLifecycleRequest(t, repo, "r1", 1, 101, StatusApproved)
	var failedID int64
	if err := pool.QueryRow(ctx, `INSERT INTO media_request_targets (request_id, quality, status, last_error)
		VALUES ('r1', '2160p', 'failed', 'radarr 4k unreachable') RETURNING id`).Scan(&failedID); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.UpdateTargetStatus(ctx, failedID, StatusFailed, "", "", "late report", Viewer{}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("update a failed target: err = %v, want ErrInvalidState", err)
	}
	req, err := repo.GetRequest(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if req.Status != StatusApproved || req.Outcome != OutcomeActive {
		t.Fatalf("request = %s/%s, want approved/active left alone", req.Status, req.Outcome)
	}
	targets, err := repo.ListTargets(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].LastError != "radarr 4k unreachable" {
		t.Fatalf("targets = %+v, want the failed target unchanged", targets)
	}
	if _, err := repo.UpdateTargetStatus(ctx, failedID+1000, StatusFailed, "", "", "", Viewer{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update a missing target: err = %v, want ErrNotFound", err)
	}
}

// A retry backing off holds only failed targets until it resends, so it can
// still be withdrawn; a target that went anywhere keeps it in the pipeline.
func TestWithdrawIgnoresFailedTargetsDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	insertLifecycleRequest(t, repo, "only-failed", 1, 101, StatusApproved)
	insertLifecycleRequest(t, repo, "delivered", 1, 102, StatusApproved)
	if _, err := pool.Exec(ctx, `INSERT INTO media_request_targets (request_id, quality, status)
		VALUES ('only-failed', '1080p', 'failed'), ('delivered', '1080p', 'completed'), ('delivered', '2160p', 'failed')`); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SetOutcome(ctx, "only-failed", guardWithdrawable, OutcomeCancelled, Viewer{UserID: 1}, ""); err != nil {
		t.Fatalf("cancel a retry holding only failed targets: %v", err)
	}
	if _, err := repo.SetOutcome(ctx, "delivered", guardWithdrawable, OutcomeCancelled, Viewer{UserID: 1}, ""); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("cancel a request that delivered a quality: err = %v, want ErrInvalidState", err)
	}
}

// Issue #582: after the 4K tier is turned off, Retry must drop the failed 4K
// target instead of leaving the request failed next to a finished 1080p copy.
func TestRetryDropsFailedTargetForUnwantedQuality(t *testing.T) {
	store := newFakeStore()
	store.integrations = []Integration{routerInst("router-1")}
	store.requests["r1"] = &Request{ID: "r1", MediaType: MediaTypeMovie, TMDBID: 550, Status: StatusQueued, Outcome: OutcomeFailed}
	store.targets = map[string][]Target{"r1": {
		{ID: 1, RequestID: "r1", IntegrationID: "router-1", Quality: Quality1080p, Status: StatusCompleted},
		{ID: 2, RequestID: "r1", Quality: Quality2160p, Status: StatusFailed, LastError: msgNoTargetForQuality},
	}}
	store.targetSeq = 2
	svc, router := newRoutedService(store)
	svc.SetEntitlementResolver(fixedCeiling{q: "1080p"})

	req, err := svc.Retry(context.Background(), Viewer{UserID: 1, IsAdmin: true}, "r1")
	if err != nil {
		t.Fatalf("Retry returned error: %v", err)
	}
	if router.fulfillCalls != 0 {
		t.Fatalf("fulfill calls = %d, want 0 (nothing left to send)", router.fulfillCalls)
	}
	if req.Status != StatusCompleted || req.Outcome != OutcomeActive {
		t.Fatalf("request = %s/%s, want completed/active", req.Status, req.Outcome)
	}
	targets, _ := store.ListTargets(context.Background(), "r1")
	if len(targets) != 1 || targets[0].Quality != Quality1080p {
		t.Fatalf("targets = %+v, want only the 1080p target", targets)
	}
}

// reclaimingRouter fails every submission and, while the call is in flight,
// lets the claim lapse and another server claim the request again.
type reclaimingRouter struct {
	*fakeRouterProvider
	store *fakeStore
}

func (r reclaimingRouter) Fulfill(ctx context.Context, installationID int, capabilityID string, req Request, qualities []Quality, conns []ResolvedRouterConnection) ([]RouterTarget, string, error) {
	r.store.mu.Lock()
	newer := time.Now().Add(time.Hour)
	r.store.requests[req.ID].SubmitLeaseUntil = &newer
	r.store.mu.Unlock()
	return r.fakeRouterProvider.Fulfill(ctx, installationID, capabilityID, req, qualities, conns)
}

func TestSubmitLastAttemptWithExpiredLeaseLeavesNewerClaim(t *testing.T) {
	store := newFakeStore()
	store.integrations = []Integration{routerInst("router-1")}
	store.requests["r1"] = &Request{
		ID: "r1", MediaType: MediaTypeMovie, TMDBID: 550, Status: StatusApproved, Outcome: OutcomeActive,
		SubmitAttempts: maxSubmitAttempts - 1,
	}
	svc := newTestService(store)
	svc.SetRouterProvider(reclaimingRouter{&fakeRouterProvider{fulfillErr: errors.New("radarr: connection refused")}, store})

	req, err := svc.submitApprovedRequest(context.Background(), *store.requests["r1"], Viewer{}, nil)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if req.Outcome != OutcomeActive || req.Status != StatusApproved || req.LastError != "" {
		t.Fatalf("request = %+v, want the newer claim's request left approved/active", req)
	}
}

// retryingMovie stores movie request r1, failed after delivering 1080p but not
// 2160p, with its title in the library from the 1080p copy.
func retryingMovie(store *fakeStore, svc *Service) {
	store.requests["r1"] = &Request{ID: "r1", MediaType: MediaTypeMovie, TMDBID: 550, Status: StatusQueued, Outcome: OutcomeFailed}
	store.candidates = []*Request{store.requests["r1"]}
	store.targets = map[string][]Target{"r1": {
		{ID: 1, RequestID: "r1", IntegrationID: "router-1", Quality: Quality1080p, Status: StatusCompleted},
		{ID: 2, RequestID: "r1", Quality: Quality2160p, Status: StatusFailed, LastError: msgNoTargetForQuality},
	}}
	store.targetSeq = 2
	svc.SetEntitlementResolver(fixedCeiling{q: "2160p"})
	svc.presence = &fakePresence{available: map[MediaType]map[int]bool{MediaTypeMovie: {550: true}}}
}

// A Retry resending a failed tier is not completed by the library, which only
// holds the tier that arrived: not while the resend waits out its backoff, and
// not ahead of the resend once the backoff is over.
func TestRetryOfAFailedTierIsNotCompletedByTheLibrary(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	store.integrations = []Integration{routerInst("router-1")}
	svc, router := newRoutedService(store)
	retryingMovie(store, svc)
	router.fulfillErr = errors.New("radarr unreachable")
	if _, err := svc.Retry(ctx, Viewer{UserID: 1, IsAdmin: true}, "r1"); err != nil {
		t.Fatalf("Retry: %v", err)
	}
	if _, err := svc.ReconcileRequests(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if got := store.requests["r1"]; got.Status != StatusApproved || got.Outcome != OutcomeActive {
		t.Fatalf("in backoff: request = %s/%s, want approved/active, waiting to resend the 4K tier", got.Status, got.Outcome)
	}

	router.fulfillErr = nil
	due := svc.now().Add(-time.Second) // past on the service's and the store's clocks
	store.requests["r1"].NextSubmitAt = &due
	if _, err := svc.ReconcileRequests(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if got := store.requests["r1"]; got.Status != StatusQueued {
		t.Fatalf("after backoff: request = %s/%s, want queued with the 4K tier resent", got.Status, got.Outcome)
	}
	if !slices.ContainsFunc(store.targets["r1"], func(tg Target) bool { return tg.Quality == Quality2160p && tg.Status == StatusQueued }) {
		t.Fatalf("targets = %+v, want a queued 2160p target", store.targets["r1"])
	}
}

// A submission attempt that outlived its claim neither drops a failed target
// nor settles the request while a newer claim is submitting it (#4184).
func TestStaleSubmissionLeavesTheNewerClaimsRequest(t *testing.T) {
	for _, tc := range []struct {
		name    string
		targets []Target
	}{
		{name: "failed target for an unwanted quality", targets: []Target{
			{ID: 1, RequestID: "r1", Quality: Quality1080p, Status: StatusCompleted},
			{ID: 2, RequestID: "r1", Quality: Quality2160p, Status: StatusFailed, LastError: msgNoTargetForQuality},
		}},
		{name: "nothing left to send", targets: []Target{
			{ID: 1, RequestID: "r1", Quality: Quality1080p, Status: StatusCompleted},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			newer := time.Now().Add(time.Hour)
			store.requests["r1"] = &Request{ID: "r1", MediaType: MediaTypeMovie, TMDBID: 550, Status: StatusApproved, Outcome: OutcomeActive, SubmitLeaseUntil: &newer}
			store.targets = map[string][]Target{"r1": slices.Clone(tc.targets)}
			store.targetSeq = 2
			svc := newTestService(store)

			stale := newer.Add(-time.Minute)
			_, current, err := svc.planSubmission(context.Background(), Request{ID: "r1", SubmitLeaseUntil: &stale}, Viewer{}, []Quality{Quality1080p}, true)
			if err != nil {
				t.Fatalf("plan: %v", err)
			}
			if current == nil || current.Status != StatusApproved {
				t.Fatalf("plan returned %+v, want the request as the newer claim holds it", current)
			}
			if got := store.requests["r1"]; got.Status != StatusApproved || got.Outcome != OutcomeActive || !got.SubmitLeaseUntil.Equal(newer) {
				t.Fatalf("request = %s/%s lease %v, want approved/active with the newer lease", got.Status, got.Outcome, got.SubmitLeaseUntil)
			}
			if got := store.targets["r1"]; len(got) != len(tc.targets) {
				t.Fatalf("targets = %+v, want all %d kept", got, len(tc.targets))
			}
		})
	}
}

// DeleteTarget and RecomputeStatus write only while the caller's claim holds
// the request, as RecordSubmission does (#4184).
func TestClaimedTargetWritesNeedTheClaimDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	insertLifecycleRequest(t, repo, "r1", 1, 101, StatusApproved)
	if _, err := pool.Exec(ctx, `INSERT INTO media_request_targets (request_id, quality, status, last_error)
		VALUES ('r1', '1080p', 'completed', ''), ('r1', '2160p', 'failed', 'radarr 4k unreachable')`); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := repo.ClaimSubmission(ctx, "r1", time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}
	lease, stale := *claimed.SubmitLeaseUntil, claimed.SubmitLeaseUntil.Add(-time.Second)
	targets, err := repo.ListTargets(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	var failedID int64
	for _, target := range targets {
		if target.Status == StatusFailed {
			failedID = target.ID
		}
	}

	if err := repo.DeleteTarget(ctx, "r1", failedID, stale); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("delete with a stale lease: err = %v, want ErrInvalidState", err)
	}
	if _, err := repo.RecomputeStatus(ctx, "r1", stale, Viewer{}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("recompute with a stale lease: err = %v, want ErrInvalidState", err)
	}
	if got, err := repo.ListTargets(ctx, "r1"); err != nil || len(got) != 2 {
		t.Fatalf("after stale writes: targets = %+v err = %v, want both kept", got, err)
	}
	if got, err := repo.GetRequest(ctx, "r1"); err != nil || got.Status != StatusApproved {
		t.Fatalf("after stale writes: request = %+v err = %v, want approved", got, err)
	}

	if err := repo.DeleteTarget(ctx, "r1", failedID, lease); err != nil {
		t.Fatalf("delete with the lease: %v", err)
	}
	if err := repo.DeleteTarget(ctx, "r1", failedID, lease); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete again: err = %v, want ErrNotFound", err)
	}
	req, err := repo.RecomputeStatus(ctx, "r1", lease, Viewer{})
	if err != nil {
		t.Fatalf("recompute with the lease: %v", err)
	}
	if req.Status != StatusCompleted || req.Outcome != OutcomeActive {
		t.Fatalf("request = %s/%s, want completed/active", req.Status, req.Outcome)
	}
}

// A reclaim that commits while DeleteTarget runs stops the stale attempt's
// delete: the request row is locked before its lease is checked, so the
// delete waits for the reclaim and then sees the newer lease.
func TestDeleteTargetWaitsForAConcurrentReclaimDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	insertLifecycleRequest(t, repo, "r1", 1, 101, StatusApproved)
	if _, err := pool.Exec(ctx, `INSERT INTO media_request_targets (request_id, quality, status, last_error)
		VALUES ('r1', '2160p', 'failed', 'radarr 4k unreachable')`); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := repo.ClaimSubmission(ctx, "r1", time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}
	targets, err := repo.ListTargets(ctx, "r1")
	if err != nil || len(targets) != 1 {
		t.Fatalf("targets = %+v err = %v", targets, err)
	}

	reclaim, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reclaim.Rollback(ctx) }()
	if _, err := reclaim.Exec(ctx, `UPDATE media_requests SET submit_lease_until = now() + interval '1 hour' WHERE id = 'r1'`); err != nil {
		t.Fatal(err)
	}
	deleted := make(chan error, 1)
	go func() { deleted <- repo.DeleteTarget(ctx, "r1", targets[0].ID, *claimed.SubmitLeaseUntil) }()
	// Wait until the delete is blocked on the reclaim's row lock, which
	// Postgres reports as an ungranted lock; a delete that reads past the
	// open reclaim finishes first instead.
	for blocked := false; !blocked; {
		select {
		case err := <-deleted:
			t.Fatalf("delete finished while the reclaim was open (err = %v); want it to wait for the request lock", err)
		default:
		}
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE NOT granted)`).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		runtime.Gosched()
	}
	if err := reclaim.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-deleted; !errors.Is(err, ErrInvalidState) {
		t.Fatalf("delete after the reclaim: err = %v, want ErrInvalidState", err)
	}
	if got, err := repo.ListTargets(ctx, "r1"); err != nil || len(got) != 1 {
		t.Fatalf("targets after the stale delete = %+v err = %v, want the target kept", got, err)
	}
}

// Issue #5496: a disabled server is never asked about its targets again, so
// refusing its delete while targets are queued or downloading left no way out.
// Deleting a disabled server fails those targets instead, so their requests
// can be retried elsewhere; an enabled server still refuses, and says why.
func TestDeleteServerWithLiveTargetsDatabase(t *testing.T) {
	repo, pool := routerRebindRepository(t)
	ctx := t.Context()
	installRouterPlugin(t, pool, 1, "silo.requests.seerr", "seerr")
	if _, err := pool.Exec(ctx, `INSERT INTO request_integrations (id, name, capability_id, installation_id, enabled)
		VALUES ('off', 'Off', 'seerr', 1, false), ('on', 'On', 'seerr', 1, true)`); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"downloading", "queued", "mixed", "done", "elsewhere"} {
		insertLifecycleRequest(t, repo, id, 1, 101+i, StatusApproved)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_request_targets (request_id, integration_id, quality, status) VALUES
		('downloading', 'off', '1080p', 'downloading'),
		('queued', 'off', '1080p', 'queued'),
		('mixed', 'off', '1080p', 'downloading'),
		('mixed', 'on', '2160p', 'completed'),
		('done', 'off', '1080p', 'completed'),
		('elsewhere', 'on', '1080p', 'downloading')`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE media_requests SET status = CASE id
		WHEN 'queued' THEN 'queued' WHEN 'done' THEN 'completed' ELSE 'downloading' END`); err != nil {
		t.Fatal(err)
	}

	// While a route still sends to the enabled server, the route is what the
	// admin must change: disabling the server would not let the delete through.
	if _, err := pool.Exec(ctx, `INSERT INTO request_routes (id, media_type, position, name, hd_integration_id)
		VALUES ('to-on', 'movie', 1, 'Movies', 'on')`); err != nil {
		t.Fatal(err)
	}
	err := repo.DeleteIntegrationConditional(ctx, "on", -1)
	if refused, ok := errors.AsType[*ValidationError](err); !ok || !strings.Contains(refused.FormError, "Routing still sends") {
		t.Fatalf("delete routed enabled server: err = %v, want the routing refusal", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM request_routes`); err != nil {
		t.Fatal(err)
	}

	// The enabled server can still finish its download, so it is kept, with
	// a reason the admin can act on.
	err = repo.DeleteIntegrationConditional(ctx, "on", -1)
	blocked, ok := errors.AsType[*InvalidStateError](err)
	if !ok || !errors.Is(err, ErrInvalidState) || !strings.Contains(blocked.Detail, "1 request is still in progress") {
		t.Fatalf("delete enabled server: err = %v, want an invalid state naming 1 request in progress", err)
	}

	if err := repo.DeleteIntegrationConditional(ctx, "off", -1); err != nil {
		t.Fatalf("delete disabled server with live targets: %v", err)
	}
	if _, err := repo.GetIntegration(ctx, "off"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("disabled server after delete: err = %v, want ErrNotFound", err)
	}
	want := map[string]struct {
		status  Status
		outcome Outcome
	}{
		"downloading": {StatusQueued, OutcomeFailed},
		"queued":      {StatusQueued, OutcomeFailed},
		"mixed":       {StatusQueued, OutcomeFailed},
		"done":        {StatusCompleted, OutcomeActive},
		"elsewhere":   {StatusDownloading, OutcomeActive},
	}
	for id, w := range want {
		req, err := repo.GetRequest(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if req.Status != w.status || req.Outcome != w.outcome {
			t.Errorf("%s = %s/%s, want %s/%s", id, req.Status, req.Outcome, w.status, w.outcome)
		}
	}
	targets, err := repo.ListTargets(ctx, "downloading")
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].Status != StatusFailed || targets[0].LastError == "" {
		t.Fatalf("downloading's target = %+v, want failed with a reason", targets)
	}
}

func TestPlannedTargetsDatabase(t *testing.T) {
	repo, _ := lifecycleTestRepository(t)
	ctx := t.Context()
	insertLifecycleRequest(t, repo, "r1", 1, 101, StatusApproved)
	claim, ok, err := repo.ClaimSubmission(ctx, "r1", time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim: %v", err)
	}
	var jobs []Target
	for i, q := range []Quality{Quality1080p, Quality1080p, ""} {
		jobs = append(jobs, Target{Quality: q, Status: StatusQueued, OperationKey: fmt.Sprintf("op-%d", i), Job: []byte(`{"key":"example"}`), Dispatch: "prepared", Variant: fmt.Sprintf("version %d", i)})
	}
	if _, err = repo.RecordSubmission(ctx, "r1", *claim.SubmitLeaseUntil, jobs, Viewer{}); err != nil {
		t.Fatal(err)
	}
	targets, err := repo.ListTargets(ctx, "r1")
	if err != nil || len(targets) != 3 {
		t.Fatalf("jobs: %v %v", targets, err)
	}
	for i, v := range targets {
		if v.OperationKey != jobs[i].OperationKey {
			t.Fatal("plan dispatch order changed")
		}
		if v.OperationKey == "" || v.Dispatch != "prepared" || len(v.Job) == 0 || v.Variant == "" {
			t.Fatalf("lost metadata: %+v", v)
		}
		if _, err = repo.CreateTarget(ctx, v); err == nil {
			t.Fatal("duplicate operation accepted")
		}
	}
}

func TestPlanRecoveryDatabase(t *testing.T) {
	repo, _ := lifecycleTestRepository(t)
	ctx := t.Context()
	insertLifecycleRequest(t, repo, "recovery", 1, 101, StatusQueued)
	job, err := repo.CreateTarget(ctx, Target{RequestID: "recovery", Status: StatusQueued, OperationKey: "order", Job: []byte("{}"), Dispatch: "prepared"})
	if err != nil {
		t.Fatal(err)
	}
	var wins atomic.Int32
	var workers sync.WaitGroup
	for range 2 {
		workers.Go(func() {
			ok, err := repo.beginDispatch(ctx, job)
			if err != nil {
				t.Error(err)
			}
			if ok {
				wins.Add(1)
			}
		})
	}
	workers.Wait()
	if wins.Load() != 1 {
		t.Fatalf("dispatch owners %d", wins.Load())
	}
	jobs, err := repo.ListTargets(ctx, "recovery")
	if err != nil || jobs[0].Dispatch != "sending" {
		t.Fatalf("missing dispatch %v %v", jobs, err)
	}
	if ok, err := repo.beginDispatch(ctx, jobs[0]); err != nil || ok {
		t.Fatal("replayed after lost reply")
	}
	if err := repo.observeOperation(ctx, jobs[0], "accepted", StatusQueued, "ref", ""); err != nil {
		t.Fatal(err)
	}
	if err := repo.observeOperation(ctx, jobs[0], "rejected", StatusFailed, "", "late"); err != nil {
		t.Fatal(err)
	}
	jobs, err = repo.ListTargets(ctx, "recovery")
	if err != nil || jobs[0].ExternalID != "ref" || jobs[0].Status != StatusQueued {
		t.Fatalf("stale result overwrote acknowledgement %v %v", jobs, err)
	}
}

func TestPlanActivationDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	_, err := pool.Exec(t.Context(), `INSERT INTO request_routing(id,mode) VALUES(true,'standard')`)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		cfg, err := repo.GetRoutingSettings(t.Context())
		if err != nil || cfg.PlanMovies != (i == 1) || cfg.PlanSeries {
			t.Fatalf("activation: %+v %v", cfg, err)
		}
		if i == 0 {
			if _, err = pool.Exec(t.Context(), `UPDATE request_routing SET plan_movies=true`); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestRetryPlannedSiblingDatabase(t *testing.T) {
	repo, pool := routerRebindRepository(t)
	ctx := t.Context()
	installRouterPlugin(t, pool, 1, "silo.requests.seerr", "seerr")
	insertRouterServer(t, repo, "desk", "seerr", 1)
	in, err := repo.GetIntegration(ctx, "desk")
	if err != nil {
		t.Fatal(err)
	}
	insertLifecycleRequest(t, repo, "retry", 1, 101, StatusApproved)
	req, _, err := repo.ClaimSubmission(ctx, "retry", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	failed := samplePreparedOrder(t, req, in)
	failed.Status, failed.Dispatch, failed.Quality = StatusFailed, "rejected", Quality1080p
	_, err = repo.RecordSubmission(ctx, "retry", *req.SubmitLeaseUntil, []Target{
		{Status: StatusCompleted, Dispatch: "verified", Job: []byte("{}"), OperationKey: "success", Quality: Quality1080p},
		failed,
	}, Viewer{})
	if err != nil {
		t.Fatal(err)
	}
	req, err = repo.ReopenFailed(ctx, "retry", Viewer{})
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := repo.ListTargets(ctx, "retry")
	if err != nil || len(jobs) != 2 || jobs[0].Dispatch != "verified" || jobs[1].Dispatch != "prepared" || req.Status != StatusQueued {
		t.Fatalf("retry %v %v %v", req.Status, jobs, err)
	}
}

func TestOptionalPlanDeliveryDatabase(t *testing.T) {
	repo, _ := lifecycleTestRepository(t)
	ctx := t.Context()
	insertLifecycleRequest(t, repo, "extras", 1, 101, StatusApproved)
	req, _, err := repo.ClaimSubmission(ctx, "extras", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	req, err = repo.RecordSubmission(ctx, "extras", *req.SubmitLeaseUntil, []Target{
		{Status: StatusCompleted, Dispatch: "verified", Job: []byte("{}"), OperationKey: "success"},
		{Status: StatusQueued, Dispatch: "accepted", Job: []byte(`{"optional":true}`), OperationKey: "extra"},
	}, Viewer{})
	if err != nil || req.Status != StatusCompleted {
		t.Fatalf("optional held back delivery: %+v %v", req, err)
	}
	rows, err := repo.ListReconciliationCandidates(ctx, 10)
	if err != nil || len(rows) != 1 {
		t.Fatal("optional work was lost", err)
	}
	targets, err := repo.ListTargets(ctx, "extras")
	if err != nil {
		t.Fatal(err)
	}
	if err = repo.observeOperation(ctx, targets[1], "rejected", StatusFailed, "", "failed"); err != nil {
		t.Fatal(err)
	}
	req, err = repo.GetRequest(ctx, "extras")
	if err != nil || req.Status != StatusCompleted || req.Outcome != OutcomeActive {
		t.Fatal("optional failure revoked delivery")
	}
	rows, err = repo.ListReconciliationCandidates(ctx, 10)
	if err != nil || len(rows) != 0 {
		t.Fatal("finished optional work still polling", err)
	}
}

func TestOptionalOrderAfterRequiredFailureDatabase(t *testing.T) {
	repo, _ := lifecycleTestRepository(t)
	ctx := t.Context()
	insertLifecycleRequest(t, repo, "primary", 1, 101, StatusApproved)
	req, _, err := repo.ClaimSubmission(ctx, "primary", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	_, err = repo.RecordSubmission(ctx, "primary", *req.SubmitLeaseUntil, []Target{
		{Status: StatusQueued, Dispatch: "accepted", Job: []byte(`{"optional":true}`), OperationKey: "extra"},
		{Status: StatusQueued, Dispatch: "sending", Job: []byte("{}"), OperationKey: "required"},
	}, Viewer{})
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := repo.ListTargets(ctx, "primary")
	if err != nil {
		t.Fatal(err)
	}
	if err = repo.observeOperation(ctx, jobs[1], "rejected", StatusFailed, "", "failed"); err != nil {
		t.Fatal(err)
	}
	rows, err := repo.ListReconciliationCandidates(ctx, 10)
	if err != nil || len(rows) != 1 || rows[0].ID != "primary" {
		t.Errorf("accepted optional order fell out of polling: %v %v", rows, err)
	}
	if err = repo.DeleteFailed(ctx, "primary"); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("removed live order: %v", err)
	}
	_, err = repo.CreateRequest(ctx, CreateRequestRecord{
		ID: "duplicate", Input: CreateRequestInput{MediaType: MediaTypeMovie, TMDBID: 101, Title: "Again"},
		Status: StatusApproved, Requester: Viewer{UserID: 1}, ReplaceFailed: true,
	})
	if !errors.Is(err, ErrAlreadyRequested) {
		t.Fatalf("allowed duplicate: %v", err)
	}
	if err = repo.observeOperation(ctx, jobs[0], "verified", StatusCompleted, "ticket", ""); err != nil {
		t.Fatal(err)
	}
	req, err = repo.GetRequest(ctx, "primary")
	if err != nil || req.Outcome != OutcomeFailed {
		t.Fatalf("optional success hid required failure: %+v %v", req, err)
	}
}

func TestDeleteServerWithLiveOrdersDatabase(t *testing.T) {
	repo, pool := routerRebindRepository(t)
	ctx := t.Context()
	installRouterPlugin(t, pool, 1, "silo.requests.seerr", "seerr")
	insertRouterServer(t, repo, "unbound", "seerr", 10)
	insertRouterServer(t, repo, "disabled", "seerr", 1)
	if _, err := pool.Exec(ctx, `UPDATE request_integrations SET enabled=false WHERE id='disabled'`); err != nil {
		t.Fatal(err)
	}
	for i, tc := range []struct{ server, dispatch string }{{"unbound", "uncertain"}, {"disabled", "accepted"}} {
		insertLifecycleRequest(t, repo, tc.server, 1, 100+i, StatusQueued)
		order, err := repo.CreateTarget(ctx, Target{RequestID: tc.server, IntegrationID: tc.server, Status: StatusQueued, OperationKey: tc.server, Job: []byte("{}"), Dispatch: tc.dispatch})
		if err != nil {
			t.Fatal(err)
		}
		if err = repo.DeleteIntegrationConditional(ctx, tc.server, -1); !errors.Is(err, ErrInvalidState) {
			t.Errorf("deleting %s with %s order: %v", tc.server, tc.dispatch, err)
			continue
		}
		jobs, err := repo.ListTargets(ctx, tc.server)
		if err != nil || len(jobs) != 1 || jobs[0].Status != StatusQueued || jobs[0].Dispatch != tc.dispatch {
			t.Fatalf("lost live order: %v %v", jobs, err)
		}
		if err = repo.observeOperation(ctx, order, "verified", StatusCompleted, "ticket", ""); err != nil {
			t.Fatal(err)
		}
		if err = repo.DeleteIntegrationConditional(ctx, tc.server, -1); err != nil {
			t.Fatalf("deleting after completion: %v", err)
		}
	}
}

func TestWithdrawPreparedDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	if _, err := pool.Exec(ctx, `CREATE TABLE request_settings (LIKE public.request_settings INCLUDING ALL);
 INSERT INTO request_settings(id,requests_enabled) VALUES(true,true)`); err != nil {
		t.Fatal(err)
	}
	svc := NewService(repo, nil, nil)
	admin := Viewer{UserID: 2, IsAdmin: true}
	owner := Viewer{UserID: 1, ProfileID: "profile"}
	prepare := func(id string, tmdb int) Target {
		insertLifecycleRequest(t, repo, id, 1, tmdb, StatusQueued)
		job, err := repo.CreateTarget(ctx, Target{RequestID: id, Status: StatusQueued, OperationKey: "job-" + id, Job: []byte("{}"), Dispatch: dispatchPrepared})
		if err != nil {
			t.Fatal(err)
		}
		return job
	}
	job := prepare("withdraw", 101)
	if _, err := svc.Cancel(ctx, Viewer{UserID: 3}, "withdraw", ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("unrelated viewer: %v", err)
	}
	if _, err := svc.Decline(ctx, admin, "withdraw", ""); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("decline expanded to queued orders: %v", err)
	}
	if got, err := svc.Cancel(ctx, owner, "withdraw", "changed my mind"); err != nil || got.Outcome != OutcomeCancelled || got.OutcomeReason != "changed my mind" {
		t.Fatalf("owner withdrawal: %v %v", got, err)
	}
	if won, err := repo.beginDispatch(ctx, job); won || err != nil {
		t.Fatalf("sent after withdrawal: %t %v", won, err)
	}
	if jobs, err := repo.ListTargets(ctx, "withdraw"); err != nil || len(jobs) != 0 {
		t.Fatalf("left live orders: %v %v", jobs, err)
	}
	for i, dispatch := range []string{"prepared", "sending", "uncertain", "accepted", "verified"} {
		id := "mixed-" + dispatch
		prepare(id, 102+i)
		if _, err := pool.Exec(ctx, `INSERT INTO media_request_targets(request_id, integration_kind, quality, job, operation_key, status, dispatch,attempt)
 SELECT request_id,integration_kind,quality,'{"optional":true}',operation_key||'-extra','queued',$2,1
 FROM media_request_targets WHERE request_id=$1`, id, dispatch); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.AdminCancel(ctx, admin, id, ""); !errors.Is(err, ErrInvalidState) {
			t.Fatalf("withdrew after %s: %v", dispatch, err)
		}
	}
	for i := range 10 {
		job := prepare(fmt.Sprintf("race-%d", i), 200+i)
		sent := make(chan bool, 1)
		go func() {
			won, err := repo.beginDispatch(ctx, job)
			if err != nil {
				t.Error(err)
			}
			sent <- won
		}()
		_, err := svc.AdminCancel(ctx, admin, job.RequestID, "")
		if won := <-sent; won != errors.Is(err, ErrInvalidState) || !won && err != nil {
			t.Fatalf("claim=%t cancellation=%v", won, err)
		}
	}
}

// Hold the target read while a worker commits the last accepted copy and
// the parent status together. A detail response must see one side of that
// transaction, even if a worker finishes between the two SELECTs.
func TestRequestDetailSnapshotDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req := insertLifecycleRequest(t, repo, "snapshot", 1, 101, StatusQueued)
	for i, q := range []Quality{Quality1080p, Quality2160p} {
		_, err := repo.CreateTarget(ctx, Target{RequestID: req.ID, Quality: q, Status: StatusQueued, OperationKey: fmt.Sprintf("op-%d", i), Job: []byte("{}"), Dispatch: "accepted"})
		if err != nil {
			t.Fatal(err)
		}
	}
	svc := NewService(requestsOnStore{repo}, nil, nil)
	owner := Viewer{UserID: 1, ProfileID: "profile"}
	if _, err := svc.GetRequest(ctx, Viewer{UserID: 2, ProfileID: "other"}, req.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("unrelated account: %v", err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, `LOCK TABLE media_request_targets IN ACCESS EXCLUSIVE MODE;
 UPDATE media_request_targets SET status='completed',dispatch='verified';
 UPDATE media_requests SET status='completed',completed_at=now()`); err != nil {
		t.Fatal(err)
	}
	type result struct {
		req *Request
		err error
	}
	done := make(chan result, 1)
	go func() { r, err := svc.GetRequest(ctx, owner, req.ID); done <- result{r, err} }()
	for blocked := false; !blocked; {
		select {
		case early := <-done:
			t.Fatalf("target read did not block: %v", early.err)
		default:
		}
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE relation='media_request_targets'::regclass AND NOT granted)`).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		runtime.Gosched()
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	read := <-done
	if read.err != nil || len(read.req.Targets) != 2 {
		t.Fatalf("detail: %+v", read)
	}
	for _, target := range read.req.Targets {
		if read.req.Status != target.Status {
			t.Fatalf("request %s, target %s", read.req.Status, target.Status)
		}
	}
	latest, err := svc.GetRequest(ctx, owner, req.ID)
	if err != nil || latest.Status != StatusCompleted {
		t.Fatalf("after commit: %+v %v", latest, err)
	}
}

func TestGrantedAppRequestOwnershipDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	viewer := Viewer{UserID: 1, ProfileID: "one", GrantedAppKeyID: "first", GrantedAppName: "Example Player"}
	record := CreateRequestRecord{ID: "original", Input: CreateRequestInput{MediaType: MediaTypeMovie, TMDBID: 17, Title: "A movie"}, Status: StatusPending, Outcome: OutcomeActive, Requester: viewer}
	if _, err := repo.CreateRequest(ctx, record); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE media_requests SET outcome='failed' WHERE id='original'"); err != nil {
		t.Fatal(err)
	}
	record.ID, record.Requester.GrantedAppKeyID, record.ReplaceFailed = "replacement", "second", true
	if _, err := repo.CreateRequest(ctx, record); err != nil {
		t.Fatal(err)
	}
	original, err := repo.GetRequest(ctx, "original")
	if err != nil || original.GrantedAppKeyID != "first" || original.GrantedAppName != "Example Player" {
		t.Fatalf("request history lost: %+v %v", original, err)
	}
}

func TestCatalogSeasonChangedDuringCreateDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	// The catalog can change after the card is rechecked, while the request
	// service waits for provider details. Exercise the last check at insertion.
	for _, sql := range []string{
		"CREATE TABLE media_items (LIKE public.media_items INCLUDING ALL)",
		"CREATE TABLE seasons (LIKE public.seasons INCLUDING ALL)",
		"CREATE TABLE media_item_libraries (LIKE public.media_item_libraries INCLUDING ALL)",
		"CREATE TABLE media_folders (LIKE public.media_folders INCLUDING ALL)",
		"CREATE TABLE library_provider_chains (LIKE public.library_provider_chains INCLUDING ALL)",
		"CREATE TABLE plugin_installations (LIKE public.plugin_installations INCLUDING ALL)",
		"CREATE TABLE plugin_capabilities (LIKE public.plugin_capabilities INCLUDING ALL)",
		"CREATE TABLE series_episode_orders (LIKE public.series_episode_orders INCLUDING ALL)",
		"CREATE TABLE episodes (LIKE public.episodes INCLUDING ALL)",
		"CREATE TABLE episode_libraries (LIKE public.episode_libraries INCLUDING ALL)",
		"INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ('ep', 'series', 1, 1, 'Pilot')",
		"INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ('ep', 1)",
		"INSERT INTO media_items (content_id, type, title, tmdb_id) VALUES ('series', 'series', 'Harbor', '42-harbor')",
		"INSERT INTO seasons (content_id, series_id, season_number, title) VALUES ('season', 'series', 2, 'Winter')",
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	record := CreateRequestRecord{
		ID: "card", Requester: Viewer{UserID: 1, ProfileID: "viewer"},
		Input: CreateRequestInput{MediaType: MediaTypeSeries, TMDBID: 42, Seasons: []int{1}, Title: "Harbor",
			CatalogSeason: &SeasonRequestTitle{SeriesContentID: "series", SeasonContentID: "season", Season: 1, TMDBID: 42}},
	}
	if _, err := repo.CreateRequest(ctx, record); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("renumbered season: got %v, want conflict", err)
	}
	if _, err := pool.Exec(ctx, "UPDATE seasons SET season_number=1; UPDATE media_items SET tmdb_id='43'"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateRequest(ctx, record); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("rematched series: got %v, want conflict", err)
	}
	if _, err := pool.Exec(ctx, "UPDATE media_items SET tmdb_id='42-harbor'"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE media_items SET tvdb_id='123'"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateRequest(ctx, record); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("replaced TVDB match: got %v, want conflict", err)
	}
	if _, err := pool.Exec(ctx, "UPDATE media_items SET tvdb_id=''"); err != nil {
		t.Fatal(err)
	}
	// The order save precedes the refresh, so neither the season row nor
	// the provider IDs have changed yet.
	if _, err := pool.Exec(ctx, "INSERT INTO series_episode_orders (series_id, provider) VALUES ('series', 'tvdb')"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"season", ""} {
		record.Input.CatalogSeason.SeasonContentID = id
		if _, err := repo.CreateRequest(ctx, record); !errors.Is(err, ErrInvalidState) {
			t.Errorf("order changed for season %q: got %v, want conflict", id, err)
		}
	}
	if _, err := pool.Exec(ctx, "DELETE FROM series_episode_orders"); err != nil {
		t.Fatal(err)
	}
	record.Input.CatalogSeason.SeasonContentID = "season"
	// A change to the default chain does not touch series_episode_orders.
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_folders (id, type, name, enabled) VALUES (1, 'series', 'Library', true);
		INSERT INTO media_item_libraries (media_folder_id, content_id) VALUES (1, 'series');
		INSERT INTO plugin_installations (id, plugin_id, version, install_path, enabled)
			VALUES (1, 'fixture.metadata', '1.0.0', '/plugins/fixture', true);
		INSERT INTO library_provider_chains (media_folder_id, plugin_installation_id, capability_id, capability_type, content_level, priority, enabled)
			VALUES (1, 1, 'tmdb', 'metadata_provider.v1', 'episode', 1, true)`); err != nil {
		t.Fatal(err)
	}
	order, err := catalog.ReadSeasonRequestOrder(ctx, pool, "series")
	if err != nil {
		t.Fatal(err)
	}
	record.Input.CatalogSeason.Order = order
	if _, err := pool.Exec(ctx, "UPDATE library_provider_chains SET capability_id='tvdb'"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateRequest(ctx, record); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("default chain changed: got %v, want conflict", err)
	}
	if _, err := pool.Exec(ctx, "UPDATE library_provider_chains SET capability_id='tmdb'"); err != nil {
		t.Fatal(err)
	}
	assertLibraryOrderLocked(t, pool, record.Input)
	checkFallbackChange(t, repo, pool, &record)
	assertLibraryOrderLocked(t, pool, record.Input)
	if _, err := repo.CreateRequest(ctx, record); err != nil {
		t.Fatalf("current offer: %v", err)
	}
}

// After the final check, an order edit must wait for the insert.
func assertLibraryOrderLocked(t *testing.T, pool *pgxpool.Pool, input CreateRequestInput) {
	t.Helper()
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockCatalogSeason(ctx, tx, input); err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, "SELECT id FROM media_folders WHERE id=1 FOR NO KEY UPDATE NOWAIT")
	var conflict *pgconn.PgError
	if !errors.As(err, &conflict) || conflict.Code != "55P03" {
		t.Fatalf("library order was not locked: %v", err)
	}
	_, err = pool.Exec(ctx, "SELECT id FROM plugin_installations WHERE id=1 FOR NO KEY UPDATE NOWAIT")
	if !errors.As(err, &conflict) || conflict.Code != "55P03" {
		t.Errorf("numbering provider was not locked: %v", err)
	}
	if input.CatalogSeason.Order.UsesFallback {
		placement, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = placement.Rollback(ctx) }()
		_, err = placement.Exec(ctx, "LOCK TABLE library_provider_chains IN ROW EXCLUSIVE MODE NOWAIT")
		if !errors.As(err, &conflict) || conflict.Code != "55P03" {
			t.Errorf("provider placement could replace fallback: %v", err)
		}
	}
}

func checkFallbackChange(t *testing.T, repo *Repository, pool *pgxpool.Pool, record *CreateRequestRecord) {
	t.Helper()
	ctx := t.Context()
	if _, err := pool.Exec(ctx, `
		DELETE FROM library_provider_chains;
		INSERT INTO plugin_installations (id, plugin_id, version, install_path, enabled)
			VALUES (2, 'fixture.alternate', '1.0.0', '/plugins/alternate', false);
		INSERT INTO plugin_capabilities (plugin_installation_id, capability_type, capability_id, metadata)
			VALUES (1, 'metadata_provider.v1', 'tmdb', '{"default_priority":{"episode":2}}'),
			       (2, 'metadata_provider.v1', 'tvdb', '{"default_priority":{"episode":1}}')`); err != nil {
		t.Fatal(err)
	}
	order, err := catalog.ReadSeasonRequestOrder(ctx, pool, "series")
	if err != nil {
		t.Fatal(err)
	}
	record.Input.CatalogSeason.Order = order
	if _, err := pool.Exec(ctx, "UPDATE plugin_installations SET enabled=true WHERE id=2"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateRequest(ctx, *record); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("fallback provider changed: got %v, want conflict", err)
	}
	if _, err := pool.Exec(ctx, "UPDATE plugin_installations SET enabled=false WHERE id=2"); err != nil {
		t.Fatal(err)
	}
}

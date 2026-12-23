package requests

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/models"
)

func intPtr(v int) *int { return &v }

// groupedService is a service whose test account belongs to access group 1.
func groupedService(store *fakeStore, user *models.User) *Service {
	svc := newTestService(store)
	if user != nil {
		svc.SetUserRepository(requestUserRepo{user: user})
	}
	svc.SetGroupPolicyProvider(requestGroupProvider{group: &access.GroupPolicy{RequestsAllowed: true}})
	return svc
}

func TestEffectivePolicyLayersAccountGroupServer(t *testing.T) {
	store := newFakeStore()
	store.settings.GlobalAutoApprovalEnabled = true
	store.groupLimits = map[int64]*GroupLimit{1: {GroupID: 1, LimitMode: LimitModeCustom, MaxRequests: intPtr(10), WindowDays: intPtr(30), ApprovalMode: ApprovalModeManual}}
	svc := groupedService(store, nil)

	policy, err := svc.EffectivePolicy(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if policy.MaxRequests != 10 || policy.WindowDays != 30 || policy.AutoApprove || policy.Blocked {
		t.Fatalf("group layer: %+v, want 10 per 30 days, manual", policy)
	}

	// The account's own settings win where they are set, and only there.
	store.limit = &UserLimit{UserID: 1, LimitMode: LimitModeInherit, ApprovalMode: ApprovalModeAuto}
	if policy, _ = svc.EffectivePolicy(context.Background(), 1); policy.MaxRequests != 10 || !policy.AutoApprove {
		t.Fatalf("account approval: %+v, want the group's limit and automatic approval", policy)
	}
	store.limit = &UserLimit{UserID: 1, LimitMode: LimitModeUnlimited, ApprovalMode: ApprovalModeInherit}
	if policy, _ = svc.EffectivePolicy(context.Background(), 1); !policy.Unlimited || policy.AutoApprove {
		t.Fatalf("account limit: %+v, want unlimited with the group's manual approval", policy)
	}

	// A group that inherits leaves the server's settings in place.
	store.limit = nil
	store.groupLimits[1] = &GroupLimit{GroupID: 1, LimitMode: LimitModeInherit, ApprovalMode: ApprovalModeInherit}
	if policy, _ = svc.EffectivePolicy(context.Background(), 1); policy.MaxRequests != 5 || policy.WindowDays != 7 || !policy.AutoApprove {
		t.Fatalf("inheriting group: %+v, want the server's 5 per 7 days, automatic", policy)
	}
}

// While another system takes the requests, what an account used here no longer
// keeps it from asking. That system has limits per media type, so whether one
// is reached is not decided here.
func TestLimitFollowsTheSystemThatTakesRequests(t *testing.T) {
	store := newFakeStore()
	store.settings.RequestsEnabled, store.settings.GlobalMaxRequests, store.count = true, 5, 5
	svc := newTestService(store)
	title := WatchlistTitle{MediaType: MediaTypeMovie, TMDBID: 550}
	for _, tc := range []struct {
		name            string
		elsewhere       bool
		reported        int // by the other system
		used, remaining int
		reason          string
	}{
		{name: "used up here", used: 5, reason: "quota_exceeded"},
		{name: "room there", elsewhere: true, reported: 1, used: 1, remaining: 4},
		{name: "used up there, which that system says itself", elsewhere: true, reported: 6, used: 6},
	} {
		svc.SetUsageElsewhere(func(context.Context, int, int) (int, bool, error) { return tc.reported, tc.elsewhere, nil })
		policy, err := svc.EffectivePolicy(t.Context(), 1)
		if err != nil || policy.Used != tc.used || policy.Remaining != tc.remaining {
			t.Errorf("%s: used %d with %d left, %v; want %d with %d", tc.name, policy.Used, policy.Remaining, err, tc.used, tc.remaining)
		}
		states, err := svc.WatchlistRequestStates(t.Context(), testViewer(1), []WatchlistTitle{title})
		if got := states[WatchlistKey{MediaType: title.MediaType, TMDBID: title.TMDBID}]; err != nil || got.Requestable != (tc.reason == "") || got.Reason != tc.reason {
			t.Errorf("%s: state %+v, %v; want reason %q", tc.name, got, err, tc.reason)
		}
	}
}

// Admins are never capped by a request quota, wherever the quota comes from,
// but an account-level block still applies to them.
func TestAdminsHaveUnlimitedRequests(t *testing.T) {
	groupID := int64(1)
	cases := []struct {
		name        string
		limit       *UserLimit
		wantBlocked bool
	}{
		{name: "server and group quota"},
		{name: "account quota", limit: &UserLimit{UserID: 1, LimitMode: LimitModeCustom, MaxRequests: intPtr(1), WindowDays: intPtr(1)}},
		{name: "account block", limit: &UserLimit{UserID: 1, LimitMode: LimitModeBlocked}, wantBlocked: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			store.settings.GlobalMaxRequests = 0
			store.groupLimits = map[int64]*GroupLimit{1: {GroupID: 1, LimitMode: LimitModeCustom, MaxRequests: intPtr(1), WindowDays: intPtr(1)}}
			store.limit = tc.limit
			svc := groupedService(store, &models.User{ID: 1, Role: models.RoleAdmin, AccessGroupID: &groupID})

			policy, err := svc.EffectivePolicy(context.Background(), 1)
			if err != nil {
				t.Fatal(err)
			}
			if !policy.Unlimited || policy.Blocked != tc.wantBlocked {
				t.Fatalf("admin policy = %+v, want unlimited, blocked=%v", policy, tc.wantBlocked)
			}
		})
	}
}

package historyimport

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
)

// childProfileRepository is the personal queue fixture with account 1's
// profile "kid" a child profile and "p" not.
func childProfileRepository(t *testing.T) *Repository {
	t.Helper()
	repo := personalQueueRepository(t)
	if _, err := repo.pool.Exec(t.Context(), `INSERT INTO user_profiles(user_id,id,is_child) VALUES(1,'kid',true)`); err != nil {
		t.Fatal(err)
	}
	return repo
}

// A child profile never imports on its own, whatever the policy allows: a
// run written into one is refused before the named server is contacted.
func TestCreateRunRefusesChildProfileDB(t *testing.T) {
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.NotFound(w, nil)
	}))
	defer upstream.Close()
	svc := policyService(PersonalImportsOwnServers)
	svc.repo = childProfileRepository(t)
	svc.jellyfin = NewJellyfinClient()
	svc.localNetwork = allowLocalNetworkForEveryone()
	_, err := svc.CreateRun(t.Context(), 1, CreateRunInput{ProfileID: "kid", Source: SourceTypeJellyfin,
		JellyfinBaseURL: upstream.URL, JellyfinUsername: "u", JellyfinPassword: "p"})
	if !errors.Is(err, ErrChildProfileImport) {
		t.Fatalf("run into a child profile: err = %v, want ErrChildProfileImport", err)
	}
	if message, refused := PersonalPolicyMessage(err); !refused || message != ChildProfileImportMessage {
		t.Fatalf("refusal message = %q, %v; want the child profile message", message, refused)
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("a refused run sent %d requests to the named server", n)
	}
}

// The account-level paths (source listing, plex.tv and Emby Connect) act as
// the request's profile: only a child profile is refused, an unknown one is
// left to the operation, and a failed read refuses with the policy's
// unavailable error rather than guess.
func TestAdmitPersonalProfileDB(t *testing.T) {
	svc := &Service{repo: childProfileRepository(t)}
	ctx := t.Context()
	if err := svc.AdmitPersonalProfile(ctx, 1, "kid"); !errors.Is(err, ErrChildProfileImport) {
		t.Errorf("child profile: err = %v, want ErrChildProfileImport", err)
	}
	for _, id := range []string{"p", "", "missing"} {
		if err := svc.AdmitPersonalProfile(ctx, 1, id); err != nil {
			t.Errorf("profile %q: err = %v, want nil", id, err)
		}
	}
	// Another account's child profile is not this account's.
	if err := svc.AdmitPersonalProfile(ctx, 2, "kid"); err != nil {
		t.Errorf("another account's profile ID: err = %v, want nil", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := svc.AdmitPersonalProfile(canceled, 1, "kid"); !errors.Is(err, ErrPersonalPolicyUnavailable) {
		t.Errorf("failed read: err = %v, want ErrPersonalPolicyUnavailable", err)
	}
}

// The introduction offers "Bring your watch history" only when the policy
// is on and something is left to import from.
func TestWatchHistoryOffer(t *testing.T) {
	providers := []string{"simkl", "mdblist"}
	cases := []struct {
		name     string
		policy   PersonalPolicy
		sources  int
		provided []string
		want     WatchHistoryOffer
	}{
		{"default policy", DefaultPersonalPolicy(), 0, providers,
			WatchHistoryOffer{Offered: true, OwnServers: true, WatchProviders: providers}},
		{"off", ParsePersonalPolicy(PersonalImportsOff, ""), 2, providers, WatchHistoryOffer{}},
		{"admin sources, none enabled, no providers", ParsePersonalPolicy(PersonalImportsAdminSources, ""), 0, nil, WatchHistoryOffer{}},
		{"admin sources, one enabled", ParsePersonalPolicy(PersonalImportsAdminSources, ""), 1, nil,
			WatchHistoryOffer{Offered: true, AdminSources: true}},
		{"admin sources, a provider blocked", ParsePersonalPolicy(PersonalImportsAdminSources, `["simkl"]`), 0, providers,
			WatchHistoryOffer{Offered: true, WatchProviders: []string{"mdblist"}}},
		{"admin sources, every provider blocked", ParsePersonalPolicy(PersonalImportsAdminSources, `["simkl","mdblist"]`), 0, providers, WatchHistoryOffer{}},
		{"unreadable provider list", ParsePersonalPolicy(PersonalImportsAdminSources, `not json`), 0, providers, WatchHistoryOffer{}},
	}
	for _, c := range cases {
		got := watchHistoryOffer(c.policy, c.sources, c.provided)
		if got.Offered != c.want.Offered || got.AdminSources != c.want.AdminSources || got.OwnServers != c.want.OwnServers ||
			!slices.Equal(got.WatchProviders, c.want.WatchProviders) {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

// A child profile gets no offer and a policy that's off gets none either;
// any other profile is offered what the policy and the sources leave.
func TestWatchHistoryOfferForDB(t *testing.T) {
	repo := childProfileRepository(t)
	ctx := t.Context()
	svc := policyService(PersonalImportsOwnServers)
	svc.repo = repo
	if offer, err := svc.WatchHistoryOfferFor(ctx, 1, "kid", []string{"simkl"}); err != nil || offer.Offered {
		t.Fatalf("child profile: offer = %+v, err = %v; want no offer", offer, err)
	}
	if offer, err := svc.WatchHistoryOfferFor(ctx, 1, "p", nil); err != nil || !offer.Offered || !offer.OwnServers {
		t.Fatalf("own servers allowed: offer = %+v, err = %v; want an offer", offer, err)
	}
	off := policyService(PersonalImportsOff)
	off.repo = repo
	if offer, err := off.WatchHistoryOfferFor(ctx, 1, "p", []string{"simkl"}); err != nil || offer.Offered {
		t.Fatalf("policy off: offer = %+v, err = %v; want no offer", offer, err)
	}
}

// A profile made a child profile after its personal run was queued gets no
// import: the run's start reads the profile again, before any credential is
// used.
func TestQueuedPersonalRunRefusedForChildProfileDB(t *testing.T) {
	repo := personalQueueRepository(t)
	ctx := t.Context()
	if _, err := repo.enqueuePersonalRun(ctx, personalRunAdmission{
		UserID: 1, ProfileID: "p", SourceType: SourceTypeJellyfin, ConnectionMode: ConnectionModeCustom,
		Credentials: personalRunCredentials{BaseURL: "http://jellyfin.example", ExternalUserID: "external", ServerToken: "token"},
	}); err != nil {
		t.Fatalf("queueing the run: %v", err)
	}
	if _, err := repo.pool.Exec(ctx, `UPDATE user_profiles SET is_child = true WHERE user_id = 1 AND id = 'p'`); err != nil {
		t.Fatal(err)
	}
	run, claim, err := repo.claimQueuedRun(ctx)
	if err != nil || run == nil {
		t.Fatalf("claiming the run: run = %v, err = %v", run, err)
	}
	svc := &Service{repo: repo}
	if _, err := svc.providerForClaim(ctx, run, claim); !errors.Is(err, ErrChildProfileImport) {
		t.Fatalf("starting a child profile's queued run: err = %v, want ErrChildProfileImport", err)
	}
	if got := userFacingRunError(ExecutionSummary{}, ErrChildProfileImport); got != ChildProfileImportMessage {
		t.Fatalf("the failed run reads %q, want the child profile message", got)
	}
}

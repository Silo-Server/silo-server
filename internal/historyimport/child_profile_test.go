package historyimport

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// childProfileStores answers GetProfile from profiles; every other store
// method is unused here.
type childProfileStores struct {
	profiles map[string]*userstore.Profile
	err      error
}

type childProfileStore struct {
	userstore.UserStore
	stores *childProfileStores
}

func (p *childProfileStores) ForUser(context.Context, int) (userstore.UserStore, error) {
	return childProfileStore{stores: p}, nil
}

func (p *childProfileStores) Close() error { return nil }

func (s childProfileStore) GetProfile(_ context.Context, id string) (*userstore.Profile, error) {
	if s.stores.err != nil {
		return nil, s.stores.err
	}
	return s.stores.profiles[id], nil
}

func childProfileService() *Service {
	svc := policyService(PersonalImportsOwnServers)
	svc.stores = &childProfileStores{profiles: map[string]*userstore.Profile{
		"kid":   {ID: "kid", IsChild: true},
		"adult": {ID: "adult"},
	}}
	return svc
}

// A child profile never imports on its own, whatever the policy allows: a
// run written into one is refused before the named server is contacted.
func TestCreateRunRefusesChildProfile(t *testing.T) {
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.NotFound(w, nil)
	}))
	defer upstream.Close()
	svc := childProfileService()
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
// left to the operation, and a failed profile read refuses with the policy's
// unavailable error rather than guess.
func TestAdmitPersonalProfile(t *testing.T) {
	svc := childProfileService()
	ctx := t.Context()
	if err := svc.AdmitPersonalProfile(ctx, 1, "kid"); !errors.Is(err, ErrChildProfileImport) {
		t.Errorf("child profile: err = %v, want ErrChildProfileImport", err)
	}
	for _, id := range []string{"adult", "", "missing"} {
		if err := svc.AdmitPersonalProfile(ctx, 1, id); err != nil {
			t.Errorf("profile %q: err = %v, want nil", id, err)
		}
	}
	svc.stores.(*childProfileStores).err = errors.New("store down")
	if err := svc.AdmitPersonalProfile(ctx, 1, "kid"); !errors.Is(err, ErrPersonalPolicyUnavailable) {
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

// A child profile gets no offer, and reading the sources is not needed to
// say so.
func TestWatchHistoryOfferForChildProfile(t *testing.T) {
	svc := childProfileService() // no repository: a source read would panic
	offer, err := svc.WatchHistoryOfferFor(t.Context(), 1, "kid", []string{"simkl"})
	if err != nil || offer.Offered {
		t.Fatalf("child profile: offer = %+v, err = %v; want no offer", offer, err)
	}
	off := policyService(PersonalImportsOff)
	off.stores = svc.stores
	if offer, err := off.WatchHistoryOfferFor(t.Context(), 1, "adult", []string{"simkl"}); err != nil || offer.Offered {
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
	run, claim, err := repo.claimQueuedRun(ctx)
	if err != nil || run == nil {
		t.Fatalf("claiming the run: run = %v, err = %v", run, err)
	}
	svc := &Service{repo: repo, stores: &childProfileStores{profiles: map[string]*userstore.Profile{"p": {ID: "p", IsChild: true}}}}
	if _, err := svc.providerForClaim(ctx, run, claim); !errors.Is(err, ErrChildProfileImport) {
		t.Fatalf("starting a child profile's queued run: err = %v, want ErrChildProfileImport", err)
	}
	if got := userFacingRunError(ExecutionSummary{}, ErrChildProfileImport); got != ChildProfileImportMessage {
		t.Fatalf("the failed run reads %q, want the child profile message", got)
	}
}

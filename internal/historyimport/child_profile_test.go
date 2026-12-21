package historyimport

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// sqliteStores serves one account's SQLite user store, the backend
// userdb.backend=sqlite selects.
type sqliteStores struct {
	store userstore.UserStore
	err   error
}

func (p *sqliteStores) ForUser(context.Context, int) (userstore.UserStore, error) {
	if p.err != nil {
		return nil, p.err
	}
	return p.store, nil
}

func (p *sqliteStores) Close() error { return nil }

// childProfileStores is a SQLite user store with a grown-up profile "p" and
// a child profile "kid".
func childProfileStores(t *testing.T) *sqliteStores {
	t.Helper()
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := userdb.InitSchema(db); err != nil {
		t.Fatal(err)
	}
	store := userdb.NewSQLiteUserStore(db)
	for _, profile := range []userstore.Profile{{ID: "p", Name: "Grown-up", IsPrimary: true}, {ID: "kid", Name: "Kid", IsChild: true}} {
		if err := store.CreateProfile(t.Context(), profile); err != nil {
			t.Fatal(err)
		}
	}
	return &sqliteStores{store: store}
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
	svc := policyService(PersonalImportsOwnServers)
	svc.stores = childProfileStores(t)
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

// The rule reads profiles through the user store provider, so it holds on
// the SQLite backend too: a child profile is refused, an unknown one is left
// to the operation, a request with no profile is refused on an account that
// has a child profile, and a failed read refuses rather than guess.
func TestAdmitPersonalProfileOnSQLite(t *testing.T) {
	stores := childProfileStores(t)
	rules := NewProfileRules(stores)
	ctx := t.Context()
	if err := rules.AdmitPersonalProfile(ctx, 1, "kid"); !errors.Is(err, ErrChildProfileImport) {
		t.Errorf("child profile: err = %v, want ErrChildProfileImport", err)
	}
	for _, id := range []string{"p", "missing"} {
		if err := rules.AdmitPersonalProfile(ctx, 1, id); err != nil {
			t.Errorf("profile %q: err = %v, want nil", id, err)
		}
	}
	if err := rules.AdmitPersonalProfile(ctx, 1, ""); !errors.Is(err, ErrProfileRequired) {
		t.Errorf("no profile on an account with a child profile: err = %v, want ErrProfileRequired", err)
	}
	stores.err = errors.New("store down")
	if err := rules.AdmitPersonalProfile(ctx, 1, "kid"); !errors.Is(err, ErrPersonalPolicyUnavailable) {
		t.Errorf("failed read: err = %v, want ErrPersonalPolicyUnavailable", err)
	}
}

// An account with no child profile may act without naming one.
func TestAdmitPersonalProfileWithoutChildren(t *testing.T) {
	stores := childProfileStores(t)
	if _, err := stores.store.DeleteProfile(t.Context(), "kid"); err != nil {
		t.Fatal(err)
	}
	if err := NewProfileRules(stores).AdmitPersonalProfile(t.Context(), 1, ""); err != nil {
		t.Fatalf("no profile, no child profile: err = %v, want nil", err)
	}
}

// Starting an import answers the profile's "Bring your watch history" task,
// and never weakens an answer already stored.
func TestRecordWatchHistoryStarted(t *testing.T) {
	stores := childProfileStores(t)
	ctx := t.Context()
	NewProfileRules(stores).RecordWatchHistoryStarted(ctx, 1, "p")
	list, err := stores.store.(*userdb.SQLiteUserStore).ListOnboardingTasks(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].TaskID != TaskWatchHistory || list[0].State != "answered" {
		t.Fatalf("tasks = %+v, want watch_history answered", list)
	}
	// A profile that no longer exists records nothing and doesn't fail.
	NewProfileRules(stores).RecordWatchHistoryStarted(ctx, 1, "gone")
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

// Only the admin sources a person can use on their own count toward the
// offer: Emby and Plex, not Jellyfin.
func TestPersonallyUsableSources(t *testing.T) {
	sources := []Source{{SourceType: SourceTypeEmby}, {SourceType: SourceTypePlex}, {SourceType: SourceTypeJellyfin}}
	if got := PersonallyUsableSources(sources); got != 2 {
		t.Fatalf("usable sources = %d, want 2 (Emby and Plex)", got)
	}
	if got := PersonallyUsableSources(sources[2:]); got != 0 {
		t.Fatalf("a Jellyfin source alone counts %d, want 0", got)
	}
}

// A child profile gets no offer and a policy that's off gets none either;
// any other profile is offered what the policy and the sources leave.
func TestWatchHistoryOfferForDB(t *testing.T) {
	repo := personalQueueRepository(t)
	stores := childProfileStores(t)
	ctx := t.Context()
	svc := policyService(PersonalImportsOwnServers)
	svc.repo, svc.stores = repo, stores
	if offer, err := svc.WatchHistoryOfferFor(ctx, 1, "kid", []string{"simkl"}); err != nil || offer.Offered {
		t.Fatalf("child profile: offer = %+v, err = %v; want no offer", offer, err)
	}
	if offer, err := svc.WatchHistoryOfferFor(ctx, 1, "p", nil); err != nil || !offer.Offered || !offer.OwnServers {
		t.Fatalf("own servers allowed: offer = %+v, err = %v; want an offer", offer, err)
	}
	off := policyService(PersonalImportsOff)
	off.repo, off.stores = repo, stores
	if offer, err := off.WatchHistoryOfferFor(ctx, 1, "p", []string{"simkl"}); err != nil || offer.Offered {
		t.Fatalf("policy off: offer = %+v, err = %v; want no offer", offer, err)
	}
}

// A profile made a child profile after its personal run was queued gets no
// import: the run's start reads the profile again, before any credential is
// used.
func TestPersonalRunRefusedAtStartForChildProfileDB(t *testing.T) {
	repo := personalQueueRepository(t)
	ctx := t.Context()
	if _, err := repo.pool.Exec(ctx, `INSERT INTO user_profiles(user_id,id) VALUES(1,'kid')`); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.enqueuePersonalRun(ctx, personalRunAdmission{
		UserID: 1, ProfileID: "kid", SourceType: SourceTypeJellyfin, ConnectionMode: ConnectionModeCustom,
		Credentials: personalRunCredentials{BaseURL: "http://jellyfin.example", ExternalUserID: "external", ServerToken: "token"},
	}); err != nil {
		t.Fatalf("queueing the run: %v", err)
	}
	run, claim, err := repo.claimQueuedRun(ctx)
	if err != nil || run == nil {
		t.Fatalf("claiming the run: run = %v, err = %v", run, err)
	}
	svc := &Service{repo: repo, stores: childProfileStores(t)}
	if _, err := svc.providerForClaim(ctx, run, claim); !errors.Is(err, ErrChildProfileImport) {
		t.Fatalf("starting a child profile's queued run: err = %v, want ErrChildProfileImport", err)
	}
	if got := userFacingRunError(ExecutionSummary{}, ErrChildProfileImport); got != ChildProfileImportMessage {
		t.Fatalf("the failed run reads %q, want the child profile message", got)
	}
	// The run monitor shows the same text, not the generic failure.
	if got := PublicRun(Run{ErrorMessage: ChildProfileImportMessage}).ErrorMessage; got != ChildProfileImportMessage {
		t.Fatalf("PublicRun shows %q, want the child profile message", got)
	}
}

// A personal run queued before the admin turned personal imports off fails
// when it starts.
func TestPersonalRunRefusedAtStartAfterPolicyTightenedDB(t *testing.T) {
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
	svc := policyService(PersonalImportsOff)
	svc.repo = repo
	if _, err := svc.providerForClaim(ctx, run, claim); !errors.Is(err, ErrPersonalImportsOff) {
		t.Fatalf("starting a queued run after personal imports were turned off: err = %v, want ErrPersonalImportsOff", err)
	}
}

package sections

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type demandAdminLister struct{ sections []*PageSection }

func (l demandAdminLister) ReadServerPages(context.Context) (*ServerPages, error) {
	return &ServerPages{stored: map[string][]*PageSection{scopeHome: l.sections}}, nil
}

type demandUserLister struct{ users []*models.User }

func (l demandUserLister) List(context.Context) ([]*models.User, error) { return l.users, nil }

type demandStore struct {
	userstore.UserStore
	overrides []userstore.SectionOverride
	freezes   map[string]string
}

func (s demandStore) ListSectionFreezes(context.Context) (map[string]string, error) {
	return s.freezes, nil
}

func (s demandStore) ListAllSectionOverrides(context.Context) ([]userstore.SectionOverride, error) {
	return s.overrides, nil
}

type demandProvider struct {
	stores map[int]userstore.UserStore
	errs   map[int]error
}

func (p demandProvider) ForUser(_ context.Context, userID int) (userstore.UserStore, error) {
	if err := p.errs[userID]; err != nil {
		return nil, err
	}
	return p.stores[userID], nil
}

func TestTrendingDemandSkipsBrokenAccountAndKeepsOtherDemand(t *testing.T) {
	provider := demandProvider{
		stores: map[int]userstore.UserStore{
			2: demandStore{overrides: []userstore.SectionOverride{{
				ID: "day", IsUserAdded: true, UserSectionType: "trending_discover", UserConfig: `{"source":"tmdb","window":"day"}`,
			}}},
		},
		errs: map[int]error{1: errors.New("broken user database")},
	}
	lister := NewSectionDemandLister(
		demandAdminLister{sections: []*PageSection{{ID: "admin", Enabled: true, SectionType: SectionTrendingDiscover, Config: json.RawMessage(`{"source":"tmdb","window":"week"}`)}}},
		demandUserLister{users: []*models.User{{ID: 1}, {ID: 2}}},
		provider,
	)

	configs, err := lister.ListTrendingDiscoverConfigs(context.Background())
	if err != nil {
		t.Fatalf("ListTrendingDiscoverConfigs: %v", err)
	}
	if combos := distinctTrendingCombos(configs); len(combos) != 2 {
		t.Fatalf("combos = %v, want admin week and healthy profile day", combos)
	}
}
func (demandProvider) Close() error { return nil }

// A row a profile still sees is refreshed after the server changed or dropped
// it: one it froze without customizing anything, and one it locked by its title
// alone. A hidden row and an unreadable freeze ask for nothing.
func TestDemandCoversFrozenAndLockedRows(t *testing.T) {
	trending := func(id, window string) *PageSection {
		return &PageSection{ID: id, Scope: scopeHome, Enabled: true, SectionType: SectionTrendingDiscover, ItemLimit: 20,
			Config: json.RawMessage(`{"source":"tmdb","window":"` + window + `"}`)}
	}
	freeze, err := (&ServerPages{stored: map[string][]*PageSection{scopeHome: {trending("dropped", "frozen"), trending("hidden", "hidden")}}}).Freeze(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	retyped := trending("retyped", "")
	retyped.SectionType = SectionRecentlyAdded
	lister := NewSectionDemandLister(
		demandAdminLister{sections: []*PageSection{retyped}},
		demandUserLister{users: []*models.User{{ID: 1}}},
		demandProvider{stores: map[int]userstore.UserStore{1: demandStore{
			overrides: []userstore.SectionOverride{
				{ID: "a", ProfileID: "locks", Scope: scopeHome, SectionID: "retyped", Title: "Mine", Lock: &userstore.SectionLock{Version: 1, Base: definitionOf(trending("retyped", "locked"))}},
				{ID: "b", ProfileID: "frozen", Scope: scopeHome, SectionID: "hidden", Hidden: true},
			},
			freezes: map[string]string{"frozen": freeze, "broken": "{"},
		}}},
	)
	configs, err := lister.ListTrendingDiscoverConfigs(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, config := range configs {
		got = append(got, string(config))
	}
	slices.Sort(got)
	if want := []string{`{"source":"tmdb","window":"frozen"}`, `{"source":"tmdb","window":"locked"}`}; !slices.Equal(got, want) {
		t.Errorf("configs = %v, want %v", got, want)
	}
}

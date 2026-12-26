package handlers

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// fakeHomeRowsStore holds the rows in memory, as the repository answers them.
type fakeHomeRowsStore struct {
	admin   []tv.HomeRow
	own     []tv.HomeRow
	choices []tv.HomeRowChoice
	// saved is the last profile write.
	saved struct {
		own     []tv.HomeRow
		choices []tv.HomeRowChoice
	}
}

func (s *fakeHomeRowsStore) AdminHomeRows(context.Context) ([]tv.HomeRow, error) { return s.admin, nil }
func (s *fakeHomeRowsStore) ProfileHomeRows(context.Context, int, string) ([]tv.HomeRow, []tv.HomeRowChoice, error) {
	return s.own, s.choices, nil
}
func (s *fakeHomeRowsStore) ReplaceAdminHomeRows(context.Context, string, []tv.HomeRow) error {
	return nil
}
func (s *fakeHomeRowsStore) HasHomeRows(context.Context, int, string) (bool, error) {
	return len(s.admin)+len(s.own) > 0, nil
}
func (s *fakeHomeRowsStore) ReplaceProfileHomeRows(_ context.Context, _ int, _, _ string, own []tv.HomeRow, choices []tv.HomeRowChoice) error {
	s.saved.own, s.saved.choices = own, choices
	return nil
}

// fakeSectionOrder is a profile's Home: a, b (hidden), c.
type fakeSectionOrder []HomeSectionPlace

func (o fakeSectionOrder) HomeSectionOrder(context.Context, access.Scope) ([]HomeSectionPlace, error) {
	return o, nil
}

// seesAllButHidden shows every source but the group "Hidden".
type seesAllButHidden struct{}

func (seesAllButHidden) LiveTVAllowed(context.Context, access.Scope) (bool, error) { return true, nil }

func (seesAllButHidden) OnNowSourceVisible(_ context.Context, _ access.Scope, s tv.HomeRowSource) (bool, error) {
	return s.Group != "Hidden", nil
}

func homeRow(id string, after *string, sort int, group string) tv.HomeRow {
	source := tv.HomeRowSource{Source: tv.HomeRowFavorites}
	if group != "" {
		source = tv.HomeRowSource{Source: tv.HomeRowGroup, Group: group}
	}
	return tv.HomeRow{ID: id, Title: id, Source: source, ItemLimit: 10, After: after, SortOrder: sort, Enabled: true}
}

func newHomeRowsTest() (*TVHomeRowsHandler, *fakeHomeRowsStore, context.Context) {
	store := &fakeHomeRowsStore{
		admin: []tv.HomeRow{
			homeRow("after-a", new("a"), 0, ""),
			homeRow("after-b", new("b"), 1, ""),
			homeRow("after-gone", new("gone"), 2, ""),
			homeRow("top", nil, 3, ""),
			homeRow("unseen", new("a"), 4, "Hidden"),
			{ID: "off", Title: "off", Source: tv.HomeRowSource{Source: tv.HomeRowFavorites}, ItemLimit: 10, After: new("c"), Enabled: false},
			homeRow("hidden-by-me", new("c"), 6, ""),
		},
		own: []tv.HomeRow{
			{ID: "mine", Title: "mine", Source: tv.HomeRowSource{Source: tv.HomeRowFavorites}, ItemLimit: 5, After: new("c"), SortOrder: 9, Enabled: true},
			{ID: "mine-unseen", Title: "mine-unseen", Source: tv.HomeRowSource{Source: tv.HomeRowGroup, Group: "Hidden"}, ItemLimit: 5, After: new("a"), SortOrder: 10, Enabled: true},
			{ID: "mine-hidden", Title: "mine-hidden", Source: tv.HomeRowSource{Source: tv.HomeRowFavorites}, ItemLimit: 5, After: new("a"), SortOrder: 11},
		},
		choices: []tv.HomeRowChoice{{RowID: "hidden-by-me", Hidden: true}},
	}
	h := &TVHomeRowsHandler{Store: store, Sources: seesAllButHidden{},
		Sections: fakeSectionOrder{{ID: "a", Shown: true}, {ID: "b", Shown: false}, {ID: "c", Shown: true}}}
	ctx := access.SetScope(context.Background(), access.Scope{UserID: 7, ProfileID: "p"})
	return h, store, ctx
}

func describeRows(rows []TVHomeRowView) []string {
	out := make([]string, len(rows))
	for i, row := range rows {
		after := "top"
		if row.After != nil {
			after = *row.After
		}
		out[i] = fmt.Sprintf("%s@%s", row.ID, after)
		if row.Hidden {
			out[i] += "/hidden"
		}
		if !row.Available {
			out[i] += "/unavailable"
		}
	}
	return out
}

// On Home a row stands after its section when the profile is shown it,
// after the nearest shown section before it when the profile hid it, and at
// the top when the section is gone; rows the profile hid, rows of channels it
// is not shown and the administrator's disabled rows are not there. The
// editor sees each row after its own section, the ones it hid (its own or the
// administrator's) marked, and its own rows it no longer sees marked
// unavailable; never the administrator's rows it is not shown.
func TestTheOnNowRowsStandAfterTheirSections(t *testing.T) {
	h, _, ctx := newHomeRowsTest()
	home, _, err := h.ProfileHomeRows(ctx, 7, "p", false)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"after-gone@top", "top@top", "after-a@a", "after-b@a", "mine@c"}
	if got := describeRows(home); !slices.Equal(got, want) {
		t.Errorf("Home: %v\nwant  %v", got, want)
	}
	editing, _, err := h.ProfileHomeRows(ctx, 7, "p", true)
	if err != nil {
		t.Fatal(err)
	}
	want = []string{"after-gone@top", "top@top", "after-a@a", "mine-unseen@a/unavailable", "mine-hidden@a/hidden", "after-b@b", "hidden-by-me@c/hidden", "mine@c"}
	if got := describeRows(editing); !slices.Equal(got, want) {
		t.Errorf("editor: %v\nwant    %v", got, want)
	}
}

// A profile's save stores its own rows in the order it sent them and its
// choices about the administrator's rows it is shown; nothing about a row it
// is not shown, or one that is gone.
func TestASaveStoresNothingAboutARowTheProfileIsNotShown(t *testing.T) {
	h, store, ctx := newHomeRowsTest()
	err := h.SaveProfileHomeRows(ctx, 7, "p", "", []TVHomeRowWrite{
		{ID: "top", After: new("c")},
		{ID: "unseen", Hidden: true},
		{ID: "deleted-meanwhile", Hidden: true},
		{Own: true, Title: "new", Source: tv.HomeRowSource{Source: tv.HomeRowFavorites}, ItemLimit: 7, After: new("a")},
		{ID: "mine", Own: true, Title: "mine", Source: tv.HomeRowSource{Source: tv.HomeRowFavorites}, ItemLimit: 5},
	})
	if err != nil {
		t.Fatal(err)
	}
	var chose []string
	for _, c := range store.saved.choices {
		chose = append(chose, fmt.Sprintf("%s:%d", c.RowID, c.SortOrder))
	}
	if !slices.Equal(chose, []string{"top:0"}) {
		t.Errorf("choices stored: %v, want the shown row's alone", chose)
	}
	if len(store.saved.own) != 2 || store.saved.own[0].SortOrder != 3 || store.saved.own[1].SortOrder != 4 || store.saved.own[1].ID != "mine" {
		t.Errorf("own rows stored: %+v", store.saved.own)
	}
}

// Without the profile's scope, or without a way to know what it is shown, no
// row's channels count as seen.
func TestAProfileWhoseScopeIsUnknownSeesNoRow(t *testing.T) {
	h, _, _ := newHomeRowsTest()
	rows, _, err := h.ProfileHomeRows(context.Background(), 7, "p", false)
	if err != nil || len(rows) != 0 {
		t.Errorf("rows with no scope: %v (%v), want none", describeRows(rows), err)
	}
	seen, err := h.HomeRowsAccess(context.Background(), 7, "p")
	if err != nil || len(seen.Shown) != 0 || seen.LiveTV {
		t.Errorf("access with no scope: %+v (%v), want none", seen, err)
	}
}

// askedOrder records the scope a profile's Home order was asked for.
type askedOrder struct{ asked *access.Scope }

func (o askedOrder) HomeSectionOrder(_ context.Context, scope access.Scope) ([]HomeSectionPlace, error) {
	*o.asked = scope
	return nil, nil
}

// resolvesWithLibraries resolves a profile to its ids and the libraries it may see.
type resolvesWithLibraries struct{}

func (resolvesWithLibraries) Resolve(_ context.Context, in access.ResolveInput) (access.Scope, error) {
	return access.Scope{UserID: in.UserID, ProfileID: in.ProfileID, AllowedLibraryIDs: []int{3}}, nil
}

// A profile's Home order is read for that profile's own scope, not for the
// request's, when the two are not the same profile.
func TestTheSectionsAreReadForTheProfileAsked(t *testing.T) {
	h, _, ctx := newHomeRowsTest()
	var asked access.Scope
	h.Sections, h.Scopes = askedOrder{asked: &asked}, resolvesWithLibraries{}
	if _, _, err := h.ProfileHomeRows(ctx, 7, "q", false); err != nil {
		t.Fatal(err)
	}
	if asked.ProfileID != "q" || len(asked.AllowedLibraryIDs) != 1 {
		t.Errorf("the Home order was asked for %+v, want profile q's own scope", asked)
	}
}

// countingSources counts how often each question is asked.
type countingSources struct {
	seesAllButHidden
	allowed bool
	asked   int
	sources map[tv.HomeRowSource]int
}

func (s *countingSources) LiveTVAllowed(context.Context, access.Scope) (bool, error) {
	s.asked++
	return s.allowed, nil
}

func (s *countingSources) OnNowSourceVisible(ctx context.Context, scope access.Scope, source tv.HomeRowSource) (bool, error) {
	s.sources[source]++
	return s.seesAllButHidden.OnNowSourceVisible(ctx, scope, source)
}

// Whether a profile may watch live TV, which costs a read of its lineup, is
// asked once however many rows there are, and each source once. A profile
// that may not watch it is shown no row, and is told nothing of a source.
func TestOnNowRowsAskForLiveTVOnce(t *testing.T) {
	for _, allowed := range []bool{true, false} {
		h, _, ctx := newHomeRowsTest()
		reads := map[string]func() error{
			"the rows":           func() error { _, _, err := h.ProfileHomeRows(ctx, 7, "p", false); return err },
			"their revision":     func() error { _, _, err := h.ProfileHomeRowsRevision(ctx, 7, "p"); return err },
			"whether any exist":  func() error { _, err := h.HasHomeRows(ctx, 7, "p"); return err },
			"what an import may": func() error { _, err := h.HomeRowsAccess(ctx, 7, "p"); return err },
		}
		for name, read := range reads {
			sources := &countingSources{allowed: allowed, sources: map[tv.HomeRowSource]int{}}
			h.Sources = sources
			if err := read(); err != nil {
				t.Fatal(err)
			}
			if sources.asked != 1 || (len(sources.sources) > 0) != allowed {
				t.Errorf("%s, allowed %t: live TV asked for %d times, sources %v", name, allowed, sources.asked, sources.sources)
			}
			for source, n := range sources.sources {
				if n != 1 {
					t.Errorf("%s: %+v asked for %d times", name, source, n)
				}
			}
		}
		rows, _, err := h.ProfileHomeRows(ctx, 7, "p", false)
		if err != nil || (len(rows) > 0) != allowed {
			t.Errorf("allowed %t: %d rows, %v", allowed, len(rows), err)
		}
	}
}

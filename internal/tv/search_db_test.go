package tv

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
)

// TestChannelSearchFollowsTheProfileDB pins, through the stored rows and the
// projector, that a search and a position see what the profile lists and
// nothing else: a channel its rating ceiling withholds, or one outside a
// child's grants, is in no result and no count, and a page cannot be opened
// around it, the same answer as for a channel that does not exist.
func TestChannelSearchFollowsTheProfileDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	// One word no other test's channel has: the database may hold others.
	token := strings.ReplaceAll(f.prefix, "-", "")
	late := f.addChannel(t, token+" Late News", true, "")
	sport := f.addChannel(t, token+" Sport", true, "")
	kids := f.addChannel(t, token+" Kids News", true, "")
	f.exec(t, `UPDATE tv_channels SET content_rating = 'TV-MA' WHERE id = $1`, late)
	adult := f.addProfile(t, "adult", false)
	limited := f.addProfile(t, "limited", false)
	limited.MaturityLimits = access.MaturityLimits{MaxContentRating: "PG-13"}
	child := f.addProfile(t, "child", true)
	kidsCollection := f.addCollection(t, "kids", kids)
	f.grant(t, child, kidsCollection)

	search := func(scope access.Scope, words string, at ListPosition) ([]string, int, error) {
		t.Helper()
		page, _, total, _, err := f.projector.VisibleChannelPage(ctx, scope, ChannelQuery{Search: token + " " + words}, at, 50)
		ids := make([]string, len(page))
		for i, c := range page {
			ids[i] = c.ID
		}
		return ids, total, err
	}
	cases := []struct {
		name  string
		scope access.Scope
		words string
		want  []string
	}{
		{"an adult finds every one", adult, "", []string{late, sport, kids}},
		{"an adult finds the news", adult, "news", []string{late, kids}},
		{"a ceiling withholds the late channel", limited, "news", []string{kids}},
		{"a child finds its grant alone", child, "", []string{kids}},
		{"a child does not find what it was not granted", child, "sport", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ids, total, err := search(tc.scope, tc.words, ListPosition{})
			slices.Sort(ids)
			want := slices.Sorted(slices.Values(tc.want))
			if err != nil || !slices.Equal(ids, want) || total != len(want) {
				t.Errorf("%v of %d, %v; want %v", ids, total, err, want)
			}
		})
	}
	for name, test := range map[string]struct {
		scope   access.Scope
		channel string
	}{
		"around a channel the ceiling withholds":   {limited, late},
		"around a channel a child was not granted": {child, sport},
		"around a channel that does not exist":     {adult, f.prefix + "never"},
	} {
		if _, _, err := search(test.scope, "", ListPosition{Around: test.channel}); !errors.Is(err, ErrNotInList) {
			t.Errorf("%s: %v, want ErrNotInList", name, err)
		}
	}
	if ids, _, err := search(child, "", ListPosition{Around: kids}); err != nil || !slices.Equal(ids, []string{kids}) {
		t.Errorf("a child around its granted channel: %v, %v", ids, err)
	}

	// Through the lineup cache: each profile's search is of its own lineup,
	// and a grant's cue drops the cached lineup with its search results.
	cached := NewProjector(f.repo)
	cached.EnableLineupCache()
	find := func(scope access.Scope, words string) []string {
		t.Helper()
		page, _, _, _, err := cached.VisibleChannelPage(ctx, scope, ChannelQuery{Search: token + " " + words}, ListPosition{}, 50)
		if err != nil {
			t.Fatal(err)
		}
		ids := make([]string, len(page))
		for i, c := range page {
			ids[i] = c.ID
		}
		slices.Sort(ids)
		return ids
	}
	if got, want := find(adult, "news"), slices.Sorted(slices.Values([]string{late, kids})); !slices.Equal(got, want) {
		t.Errorf("cached, the adult: %v, want %v", got, want)
	}
	if got := find(limited, "news"); !slices.Equal(got, []string{kids}) {
		t.Errorf("cached, the limited profile after the adult: %v, want only %s", got, kids)
	}
	if got := find(child, ""); !slices.Equal(got, []string{kids}) {
		t.Errorf("cached, the child before its new grant: %v", got)
	}
	f.grant(t, child, kidsCollection, f.addCollection(t, "more", sport))
	cached.InvalidateLineups() // what the grant's cue does
	if got, want := find(child, ""), slices.Sorted(slices.Values([]string{sport, kids})); !slices.Equal(got, want) {
		t.Errorf("cached, the child after its new grant: %v, want %v", got, want)
	}
}

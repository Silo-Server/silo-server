package tv

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"
)

// The channels in no collection the profile is shown are one list of their
// own, in lineup order, that favorites, a group and a search narrow as they
// narrow any list; a collection the profile is not shown leaves its channels
// in it, and the list cannot be of a collection.
func TestLineupUncollected(t *testing.T) {
	channels := []Channel{
		{ID: "a", Number: "1", Name: "Alpha"},
		{ID: "b", Number: "2", Name: "Bravo"},
		{ID: "c", Number: "3", Name: "Charlie News", Group: "News"},
		{ID: "d", Number: "4", Name: "Delta"},
		{ID: "q", Number: "5", Name: "Quiet"},
	}
	collections := []Collection{
		{ID: "first", SortOrder: 1, DefaultVisible: true}, {ID: "second", SortOrder: 2, DefaultVisible: true},
		{ID: "quiet", SortOrder: 3},
	}
	members := []CollectionChannel{
		{CollectionID: "first", ChannelID: "a"}, {CollectionID: "first", ChannelID: "b"},
		{CollectionID: "second", ChannelID: "b"},
		{CollectionID: "quiet", ChannelID: "q"},
	}
	l := buildLineup(viewer{favorites: idSet([]string{"d", "a"})}, channels, collections, members)
	cases := []struct {
		name  string
		query ChannelQuery
		want  []string
	}{
		{"in lineup order", ChannelQuery{Uncollected: true}, []string{"c", "d", "q"}},
		{"with favorites", ChannelQuery{Uncollected: true, FavoritesOnly: true}, []string{"d"}},
		{"with a group", ChannelQuery{Uncollected: true, Group: "News"}, []string{"c"}},
		{"with a search", ChannelQuery{Uncollected: true, Search: "a"}, []string{"c", "d"}},
		{"with a search that finds one", ChannelQuery{Uncollected: true, Search: "charlie"}, []string{"c"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := l.listed(tc.query)
			if err != nil {
				t.Fatal(err)
			}
			if ids := channelIDs(got); !slices.Equal(ids, tc.want) {
				t.Errorf("listed = %v, want %v", ids, tc.want)
			}
		})
	}
	if places, _ := l.uncollected(); len(places) != 3 {
		t.Errorf("%d uncollected channels, want 3", len(places))
	}
	var field *FieldError
	if err := CheckList(ChannelQuery{Uncollected: true, CollectionID: "first"}, ListPosition{}); !errors.As(err, &field) || field.Field != fieldUncollected {
		t.Errorf("uncollected with a collection: %v, want a field error at uncollected", err)
	}
}

// Working out the channels in no collection grows a cached view, and the
// cache is told, so it keeps within its bound as it does when a view's
// groups or search index grow.
func TestUncollectedTellsTheCacheItGrew(t *testing.T) {
	const n = 20_000
	channels := make([]Channel, n)
	for i := range n {
		channels[i] = Channel{ID: fmt.Sprintf("ch-%05d", i), Number: strconv.Itoa(i + 1), Name: fmt.Sprintf("Ch %d", i)}
	}
	base := newLineupBase(channels, nil, nil, true)
	viewA := buildView(viewer{userID: 1, profileID: "a"}, base, nil)
	viewB := buildView(viewer{userID: 2, profileID: "b"}, base, nil)
	budget := base.cost() + viewA.cost() + viewB.cost() + 20*1024
	cache := newLineupCache(time.Minute, func() int { return budget })
	cache.shared = &baseEntry{base: base, offered: true, epoch: cache.baseEpoch, at: cache.now()}
	base.grew.Store(&cache.grow)
	cache.mu.Lock()
	cache.addLocked(&lineupEntry{key: "a", l: viewA, epoch: cache.epoch, at: cache.now()})
	cache.addLocked(&lineupEntry{key: "b", l: viewB, epoch: cache.epoch, at: cache.now()})
	cache.mu.Unlock()

	viewA.uncollected()
	viewB.uncollected()

	cache.mu.Lock()
	defer cache.mu.Unlock()
	if tracked := cache.bytes + cache.baseBytes; tracked > budget {
		t.Errorf("the cache holds %d bytes by its count, over its bound of %d", tracked, budget)
	}
	if cache.order.Len() == 2 {
		t.Error("the cache kept both views after they grew it past its bound")
	}
}

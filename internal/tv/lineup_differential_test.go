package tv

import (
	"cmp"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/text/unicode/norm"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/tv/liveaccess"
)

// world is a random server: channels, collections and their channels.
type world struct {
	channels    []Channel
	collections []Collection
	members     []CollectionChannel
	// rated is the mildest rating ahead of some channels (viewer.rated).
	rated map[string]string
}

func randomWorld(r *rand.Rand, n int) world {
	w := world{rated: map[string]string{}}
	words := []string{"News", "Sport", "Kids", "Cinema", "Café", "World", "One", "Two", "Plus"}
	groups := []string{"", "UK", "US", "News", "Sport", "Kids"}
	ratings := []string{"", "", "", "TV-Y7", "TV-14", "TV-MA", "PG-13", "Contains peril", "NR"}
	for i := range n {
		number := ""
		switch r.IntN(6) {
		case 0, 1, 2:
			number = strconv.Itoa(1 + r.IntN(n))
		case 3:
			number = fmt.Sprintf("%d.%d", 1+r.IntN(n/3+1), r.IntN(4))
		case 4:
			number = "HD" + strconv.Itoa(r.IntN(9))
		}
		name := words[r.IntN(len(words))] + " " + words[r.IntN(len(words))]
		if r.IntN(4) == 0 {
			name += " " + strconv.Itoa(i)
		}
		callsign := ""
		if r.IntN(5) == 0 {
			callsign = strings.ToUpper(words[r.IntN(len(words))])
		}
		w.channels = append(w.channels, Channel{
			ID: fmt.Sprintf("ch%04d", i), SourceID: []string{"list-a", "list-b", ScheduledSourceID}[r.IntN(3)],
			Number: number, Name: name, Callsign: callsign, Group: groups[r.IntN(len(groups))], SourceGroup: groups[r.IntN(len(groups))],
			ContentRating: ratings[r.IntN(len(ratings))], Enabled: true, Present: true,
		})
		if rating := []string{"", "TV-Y7", "TV-MA"}[r.IntN(3)]; rating != "" {
			w.rated[fmt.Sprintf("ch%04d", i)] = rating
		}
	}
	orders := []ChannelOrder{ChannelOrderManual, ChannelOrderNumber, ChannelOrderName}
	for c := range 7 {
		collection := Collection{ID: fmt.Sprintf("col%d", c), Name: fmt.Sprintf("Collection %d", c), SortOrder: r.IntN(3),
			ChannelOrder: orders[r.IntN(len(orders))], DefaultVisible: r.IntN(3) > 0}
		w.collections = append(w.collections, collection)
		for _, i := range r.Perm(n)[:r.IntN(n/4+1)] {
			w.members = append(w.members, CollectionChannel{CollectionID: collection.ID, ChannelID: w.channels[i].ID, Waiting: r.IntN(5) == 0})
		}
	}
	return w
}

func randomViewer(r *rand.Rand, w world, i int) viewer {
	v := viewer{userID: 1, profileID: fmt.Sprintf("p%d", i), limited: r.IntN(2) == 0, setting: liveaccess.Setting{Mode: liveaccess.ModeAll},
		favorites: map[string]struct{}{}, hidden: map[string]struct{}{}}
	v.isChild = v.limited && r.IntN(2) == 0
	target := func(kinds int) liveaccess.Target {
		switch r.IntN(kinds) {
		case 0, 1:
			return liveaccess.Target{Kind: liveaccess.TargetCollection, CollectionID: fmt.Sprintf("col%d", r.IntN(8))}
		case 2:
			return liveaccess.Target{Kind: liveaccess.TargetChannel, ChannelID: fmt.Sprintf("ch%04d", r.IntN(len(w.channels)+1))}
		case 3:
			return liveaccess.Target{Kind: liveaccess.TargetVirtual}
		case 4:
			return liveaccess.Target{Kind: liveaccess.TargetSource, SourceID: "list-a"}
		}
		return liveaccess.Target{Kind: liveaccess.TargetSourceGroup, SourceID: "list-b", Group: []string{"UK", "News", "Gone"}[r.IntN(3)]}
	}
	if r.IntN(2) == 0 {
		v.setting.Mode = []liveaccess.Mode{liveaccess.ModeNone, liveaccess.ModeChosen, liveaccess.ModeChosen, liveaccess.ModeChosen, "unknown"}[r.IntN(5)]
		for range r.IntN(4) {
			v.setting.Targets = append(v.setting.Targets, target(6))
		}
	}
	if v.limited {
		for range r.IntN(4) {
			v.targets = append(v.targets, liveaccess.ProfileTarget{Target: target(3), Strict: r.IntN(3) == 0})
		}
	}
	for _, collection := range w.collections {
		if r.IntN(4) == 0 {
			v.hidden[collection.ID] = struct{}{}
		}
	}
	for range r.IntN(len(w.channels)/5 + 1) {
		v.favorites[w.channels[r.IntN(len(w.channels))].ID] = struct{}{}
	}
	v.favorites["not-a-channel"] = struct{}{}
	switch r.IntN(5) {
	case 0:
		v.limits = access.MaturityLimits{MaxContentRating: "PG-13"}
	case 1:
		v.limits = access.MaturityLimits{MaxContentRating: "TV-Y7"}
	case 2: // a ceiling no age reads: every rated channel is out
		v.limits = access.MaturityLimits{MaxContentRating: "BOGUS"}
	}
	return v
}

// modelList is what the reference lineup lists for a query, as the
// contract says a list is made: the listed channels (or a collection's, in
// its order), kept to the favorites and the group asked for, then a search's
// modelSearch is the words of a search and the phrase they make, a word of
// combining marks alone left out.
func modelSearch(search string) (words []string, phrase string) {
	all := strings.Fields(searchFold(search))
	words = slices.DeleteFunc(slices.Clone(all), func(word string) bool {
		return !strings.ContainsFunc(norm.NFD.String(word), func(r rune) bool { return r < 0x300 || r > 0x36f })
	})
	phrase = searchFold(search)
	if len(words) < len(all) {
		phrase = strings.Join(words, " ")
	}
	return words, phrase
}

// matches ranked: number exact, name prefix, the rest, each in list order.
func modelList(ref refLineup, query ChannelQuery) ([]VisibleChannel, error) {
	list := ref.listedAll
	if query.CollectionID != "" {
		i := slices.IndexFunc(ref.collections, func(c VisibleCollection) bool { return c.ID == query.CollectionID })
		if i < 0 {
			return nil, ErrNotFound
		}
		list = nil
		for _, id := range ref.collections[i].ChannelIDs {
			if channel := ref.channels[ref.index[id]]; channel.Listed {
				list = append(list, channel)
			}
		}
	}
	group := ViewerGroup(query.Group)
	if query.Group != "" && group == "" {
		return nil, nil
	}
	var kept []VisibleChannel
	for _, channel := range list {
		if (!query.FavoritesOnly || channel.Favorite) && (group == "" || channel.Group == group) {
			kept = append(kept, channel)
		}
	}
	words, phrase := modelSearch(query.Search)
	if len(words) == 0 {
		return kept, nil
	}
	// Each rank as typed, then with accents aside.
	var ranked [2 * ranks][]VisibleChannel
	for _, channel := range kept {
		name := cutBytes(searchFold(channel.Name), searchFieldBytes)
		callsign := cutBytes(searchFold(channel.Callsign), searchFieldBytes)
		number := cutBytes(searchFold(channel.Number), searchFieldBytes)
		matches, typed := true, true
		for _, word := range words {
			plainWord := withoutAccents(word)
			switch {
			case strings.Contains(name, word) || strings.Contains(callsign, word) || strings.HasPrefix(number, word):
			case strings.Contains(withoutAccents(name), plainWord) || strings.Contains(withoutAccents(callsign), plainWord) ||
				strings.HasPrefix(number, plainWord):
				typed = false
			default:
				matches = false
			}
		}
		at := func(rank int, typed bool) int {
			if typed {
				return 2 * rank
			}
			return 2*rank + 1
		}
		switch {
		case !matches:
		case len(words) == 1 && number == words[0]:
			ranked[at(rankNumber, true)] = append(ranked[at(rankNumber, true)], channel)
		case len(words) == 1 && number == withoutAccents(words[0]):
			ranked[at(rankNumber, false)] = append(ranked[at(rankNumber, false)], channel)
		case strings.HasPrefix(name, phrase):
			ranked[at(rankName, typed)] = append(ranked[at(rankName, typed)], channel)
		case strings.HasPrefix(withoutAccents(name), withoutAccents(phrase)):
			ranked[at(rankName, false)] = append(ranked[at(rankName, false)], channel)
		default:
			ranked[at(rankOther, typed)] = append(ranked[at(rankOther, typed)], channel)
		}
	}
	return slices.Concat(ranked[:]...), nil
}

// modelWindow is a page of a model list as ListPosition says it opens.
func modelWindow(list []VisibleChannel, at ListPosition, limit int) ([]VisibleChannel, int, error) {
	total := len(list)
	var offset int
	switch {
	case at.Around != "":
		i := slices.IndexFunc(list, func(c VisibleChannel) bool { return c.ID == at.Around })
		if i < 0 {
			return nil, 0, ErrNotInList
		}
		offset = min(max(i-limit/2, 0), total-min(limit, total))
	case at.FromNumber != "":
		major, minor, _ := channelNumber(at.FromNumber)
		offset = slices.IndexFunc(list, func(c VisibleChannel) bool { return atOrAfter(&c.Channel, [2]int{major, minor}) })
		if offset < 0 {
			offset = total - min(limit, total)
		}
	case at.Backward:
		end := min(at.Offset, total)
		offset = end - min(limit, end)
		return list[offset:end], offset, nil
	default:
		// An offset past the end is an empty page that says where it was asked.
		if at.Offset >= total {
			return nil, at.Offset, nil
		}
		offset = at.Offset
	}
	return list[offset : offset+min(limit, total-offset)], offset, nil
}

func sameChannels(a, b []VisibleChannel) bool {
	return slices.EqualFunc(a, b, func(x, y VisibleChannel) bool { return reflect.DeepEqual(x, y) })
}

// TestSharedLineupsAnswerAsTheReference builds lineups of random servers for
// random profiles (limited and not, with settings, added channels, favorites,
// hidden collections and rating ceilings) two ways: as a view of the shared
// base, the way profiles are served, and of a base of the profile's own; and
// checks them against a projection that shares nothing (referenceLineup) and
// the model of every list a profile
// reads (modelList, modelWindow): the channels it sees, lists and finds by
// id, its collections, grants and groups, and every list query (a
// collection, a group, the favorites, a search, and their mixes) opened at
// an offset, ending at one, around a channel and at a number. The two
// bases must also give the same revision.
func TestSharedLineupsAnswerAsTheReference(t *testing.T) {
	seeds := 20
	if testing.Short() {
		seeds = 5
	}
	for seed := range seeds {
		r := rand.New(rand.NewPCG(uint64(seed), 7))
		n := 40 + r.IntN(160)
		if seed == 1 {
			n = 0 // a server with no channel
		}
		w := randomWorld(r, n)
		shared := newLineupBase(w.channels, w.collections, w.members, true)
		for i := range 15 {
			v := randomViewer(r, w, i)
			ref := referenceLineup(v, w.channels, w.collections, w.members, w.rated)
			views := []lineup{buildView(v, newLineupBase(w.channels, w.collections, w.members, false), w.rated), buildView(v, shared, w.rated)}
			for k, l := range views {
				name := fmt.Sprintf("seed %d, profile %d (limited %t, %s, %+v and %+v, limits %q), base %d", seed, i, v.limited, v.setting.Mode, v.setting.Targets, v.targets, v.limits.MaxContentRating, k)
				checkAgainstReference(t, name, r, w, l, ref)
			}
			if views[0].revision != views[1].revision {
				t.Errorf("seed %d, profile %d: revision %s on its own base, %s on the shared one", seed, i, views[0].revision, views[1].revision)
			}
		}
	}
}

// checkGroups checks the groups against those counted from what the
// profile lists.
func checkGroups(t *testing.T, name string, l lineup, ref refLineup) {
	t.Helper()
	counts := map[string]int{}
	for _, channel := range ref.listedAll {
		if channel.Group != "" {
			counts[channel.Group]++
		}
	}
	got := map[string]int{}
	for _, group := range l.visibleGroups() {
		got[group.Name] = group.Channels
	}
	if !reflect.DeepEqual(got, counts) {
		t.Fatalf("%s: groups %v, want %v", name, got, counts)
	}
}

func checkAgainstReference(t *testing.T, name string, r *rand.Rand, w world, l lineup, ref refLineup) {
	t.Helper()
	if got := l.seenChannels(); !sameChannels(got, ref.channels) {
		t.Fatalf("%s: sees %v, want %v", name, channelIDs(got), channelIDs(ref.channels))
	}
	for _, channel := range append(slices.Clone(w.channels), Channel{ID: "never"}) {
		got, err := l.channel(channel.ID)
		want, ok := ref.idle[channel.ID]
		if i, sees := ref.index[channel.ID]; sees {
			want, ok = ref.channels[i], true
		}
		if ok != (err == nil) || ok && !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: channel %s = %+v, %v; reference has it %t", name, channel.ID, got, err, ok)
		}
	}
	strip := func(cs []VisibleCollection) []VisibleCollection { return slices.Clip(cs) }
	if !reflect.DeepEqual(strip(l.collections), strip(ref.collections)) || !reflect.DeepEqual(strip(l.offered), strip(ref.offered)) {
		t.Fatalf("%s: collections %+v / %+v, want %+v / %+v", name, l.collections, l.offered, ref.collections, ref.offered)
	}
	if !reflect.DeepEqual(l.granted, ref.granted) || !reflect.DeepEqual(l.hideable, ref.hideable) {
		t.Fatalf("%s: granted %v hideable %v, want %v %v", name, l.granted, l.hideable, ref.granted, ref.hideable)
	}

	checkGroups(t, name, l, ref)

	// Every list query, at several positions.
	queries := []ChannelQuery{{}, {FavoritesOnly: true}, {Search: "news"}, {Search: "o"}, {Search: "1"}, {Search: "sport one"},
		{Search: "hd"}, {Search: " \t"}, {Search: "cafe"}, {Search: "caf\u00e9"}, {Search: "\u0301"}, {Search: "news \u0301"}, {Group: "UK"}, {Group: "News", FavoritesOnly: true}, {Group: "nowhere"},
		{Search: "s", Group: "Sport"}, {Search: "e", FavoritesOnly: true}, {CollectionID: "missing"}}
	for _, collection := range w.collections {
		queries = append(queries, ChannelQuery{CollectionID: collection.ID}, ChannelQuery{CollectionID: collection.ID, FavoritesOnly: true},
			ChannelQuery{CollectionID: collection.ID, Search: "a"}, ChannelQuery{CollectionID: collection.ID, Group: "US"})
	}
	for _, query := range queries {
		want, wantErr := modelList(ref, query)
		gotList, err := l.listed(query)
		if !errors.Is(err, wantErr) || err == nil && !sameChannels(withoutMatches(gotList), want) {
			t.Fatalf("%s: %+v lists %v (%v), want %v (%v)", name, query, channelIDs(gotList), err, channelIDs(want), wantErr)
		}
		// With nothing on air, a search finds every channel by its name,
		// call sign or number, and says so; a list that searches nothing
		// says nothing.
		_, searched, _ := readSearch(query.Search)
		for _, channel := range gotList {
			if searched != (channel.Match != nil) || channel.Match != nil && channel.Match.Program {
				t.Fatalf("%s: %+v lists %s with match %+v", name, query, channel.ID, channel.Match)
			}
		}
		if wantErr != nil {
			continue
		}
		positions := []ListPosition{{}, {Offset: 3}, {Offset: len(want)}, {Offset: len(want) + 5}, {Offset: 7, Backward: true}, {Offset: 2, Backward: true}}
		if len(want) > 0 {
			positions = append(positions, ListPosition{Around: want[r.IntN(len(want))].ID}, ListPosition{Around: want[0].ID},
				ListPosition{Around: want[len(want)-1].ID})
		}
		positions = append(positions, ListPosition{Around: "never"})
		if len(w.channels) > 0 {
			positions = append(positions, ListPosition{Around: w.channels[r.IntN(len(w.channels))].ID})
		}
		if query.CollectionID == "" && SearchKey(query.Search) == "" {
			positions = append(positions, ListPosition{FromNumber: strconv.Itoa(r.IntN(len(w.channels) + 10))}, ListPosition{FromNumber: "3.2"})
		}
		for _, at := range positions {
			for _, limit := range []int{1, 5, 1000} {
				wantPage, wantOffset, wantErr := modelWindow(want, at, limit)
				page, offset, total, err := l.listedWindow(query, at, limit)
				if !errors.Is(err, wantErr) || err == nil && (!sameChannels(withoutMatches(page), wantPage) || offset != wantOffset || total != len(want)) {
					t.Fatalf("%s: %+v at %+v limit %d: %v at %d of %d (%v), want %v at %d of %d (%v)", name, query, at, limit,
						channelIDs(page), offset, total, err, channelIDs(wantPage), wantOffset, len(want), wantErr)
				}
			}
		}
	}
}

// TestRandomWorldsAreVaried guards the generator the differential test
// stands on: its worlds hold what the rules decide on.
func TestRandomWorldsAreVaried(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 7))
	w := randomWorld(r, 150)
	var rated, grouped, numbered, dotted int
	for _, channel := range w.channels {
		rated += cmp.Compare(len(channel.ContentRating), 0)
		grouped += cmp.Compare(len(channel.Group), 0)
		if _, minor, ok := channelNumber(channel.Number); ok {
			numbered++
			dotted += cmp.Compare(minor, 0)
		}
	}
	children, limited, chosen := 0, 0, 0
	for i := range 50 {
		v := randomViewer(r, w, i)
		children += map[bool]int{true: 1}[v.isChild]
		limited += map[bool]int{true: 1}[v.limited]
		chosen += map[bool]int{true: 1}[len(v.setting.Targets) > 0]
	}
	if rated == 0 || grouped == 0 || numbered == 0 || dotted == 0 || children == 0 || limited == 0 || chosen == 0 || len(w.members) == 0 {
		t.Errorf("a world with %d rated, %d grouped, %d numbered (%d dotted), %d memberships; %d children, %d limited and %d with chosen channels of 50",
			rated, grouped, numbered, dotted, len(w.members), children, limited, chosen)
	}

}

// withoutMatches is channels with what a search found each by taken off,
// as the reference lists them.
func withoutMatches(channels []VisibleChannel) []VisibleChannel {
	out := slices.Clone(channels)
	for i := range out {
		out[i].Match = nil
	}
	return out
}

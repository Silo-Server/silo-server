package tv

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
)

func channelIDs(channels []VisibleChannel) []string {
	ids := make([]string, len(channels))
	for i, c := range channels {
		ids[i] = c.ID
	}
	return ids
}

func listedIDs(l lineup) []string {
	var ids []string
	for _, c := range l.seenChannels() {
		if c.Listed {
			ids = append(ids, c.ID)
		}
	}
	return ids
}

// TestChannelRules pins the two rules that decide which channels a profile
// sees: a child profile sees only the channels of collections granted to it,
// and a channel that carries a rating is hidden from a profile whose ceiling
// does not admit it, grant or not.
func TestChannelRules(t *testing.T) {
	// Scheduled channels: what else decides a live one is
	// TestAChannelWithNothingUnderALimitIsLeftOutDB's.
	channels := []Channel{
		{ID: "plain", SourceID: ScheduledSourceID, Number: "1"},
		{ID: "kids", SourceID: ScheduledSourceID, Number: "2", ContentRating: "TV-Y7"},
		{ID: "late", SourceID: ScheduledSourceID, Number: "3", ContentRating: "TV-MA"},
		{ID: "odd", SourceID: ScheduledSourceID, Number: "4", ContentRating: "Contains mild peril"},
		{ID: "unrated", SourceID: ScheduledSourceID, Number: "5", ContentRating: "NR"},
	}
	collections := []Collection{{ID: "granted", DefaultVisible: true}, {ID: "other", DefaultVisible: true}}
	members := []CollectionChannel{
		{CollectionID: "granted", ChannelID: "kids"}, {CollectionID: "granted", ChannelID: "late"},
		{CollectionID: "other", ChannelID: "plain"},
	}
	ceiling := access.MaturityLimits{MaxContentRating: "PG-13"}
	cases := []struct {
		name   string
		viewer viewer
		want   []string
	}{
		{"an unrestricted profile sees every channel", viewer{}, []string{"plain", "kids", "late", "odd", "unrated"}},
		{"a child without a grant sees none", viewer{isChild: true}, nil},
		{"a child sees the granted collection's channels", viewer{isChild: true, granted: idSet([]string{"granted"})},
			[]string{"kids", "late"}},
		{"a ceiling hides channels rated above it, unreadable or marked unrated", viewer{limits: ceiling},
			[]string{"plain", "kids"}},
		{"a grant does not lift the ceiling", viewer{isChild: true, limits: ceiling, granted: idSet([]string{"granted"})},
			[]string{"kids"}},
		{"a ceiling that resolves to no age admits no rated channel", viewer{limits: access.MaturityLimits{MaxContentRating: " "}},
			[]string{"plain"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := channelIDs(buildLineup(tc.viewer, channels, collections, members).seenChannels()); !slices.Equal(got, tc.want) {
				t.Errorf("channels = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestSlotRules pins the slot rules one case each: a scheduled slot follows
// its file's catalog verdict and nothing else, a live slot follows the
// advisory-age rule and then the rating rule, and a slot the rules do not
// know is denied.
func TestSlotRules(t *testing.T) {
	file := 7
	ceiling := access.MaturityLimits{MaxContentRating: "PG-13"}
	unratedAllowed := access.MaturityLimits{MaxContentRating: "PG-13", AllowUnratedContent: true}
	advisory := access.MaturityLimits{MaxAdvisoryAge: 10, RequireAdvisoryAge: true}
	live := func(rating string) Program { return Program{Origin: ProgramOriginXMLTV, Rating: rating} }
	cases := []struct {
		name     string
		limits   access.MaturityLimits
		channel  Channel
		granted  bool
		slot     Program
		playable []int
		want     bool
	}{
		{name: "a scheduled slot whose file the catalog allows", slot: Program{Origin: ProgramOriginScheduled, FileID: &file}, playable: []int{7}, want: true},
		{name: "a scheduled slot whose file the catalog denies", slot: Program{Origin: ProgramOriginScheduled, FileID: &file}, playable: []int{8}},
		{name: "a grant does not lift a denied file", granted: true, slot: Program{Origin: ProgramOriginScheduled, FileID: &file}},
		{name: "a scheduled slot without a file", slot: Program{Origin: ProgramOriginScheduled}, playable: []int{0}},
		{name: "a slot of an unknown origin", slot: Program{Origin: "recorded", FileID: &file}, playable: []int{7}},

		{name: "live, no limits", slot: live("TV-MA"), want: true},
		{name: "live, advisory age required", limits: advisory, slot: live("TV-G")},
		{name: "live, advisory age required, granted collection", limits: advisory, granted: true, slot: live("TV-G"), want: true},
		{name: "live, an advisory limit that does not require an age", limits: access.MaturityLimits{MaxAdvisoryAge: 10}, slot: live(""), want: true},
		{name: "live, rating under the ceiling", limits: ceiling, slot: live("TV-PG"), want: true},
		{name: "live, rating above the ceiling", limits: ceiling, slot: live("TV-MA")},
		{name: "live, rating above the ceiling, granted collection", limits: ceiling, granted: true, slot: live("TV-MA")},
		{name: "live, the channel's rating is the stricter", limits: ceiling, channel: Channel{ContentRating: "TV-MA"}, slot: live("TV-G")},
		{name: "live, unrecognized rating", limits: unratedAllowed, granted: true, slot: live("Contains mild peril")},
		{name: "live, no rating", limits: ceiling, slot: live("")},
		{name: "live, no rating, unrated content allowed", limits: unratedAllowed, slot: live(""), want: true},
		{name: "live, no rating, granted collection", limits: ceiling, granted: true, slot: live(""), want: true},
		{name: "live, no rating on a rated channel: the channel's rating decides", limits: ceiling, channel: Channel{ContentRating: "TV-PG"}, slot: live(""), want: true},
		{name: "live, no rating on a channel rated above the ceiling", limits: ceiling, channel: Channel{ContentRating: "TV-MA"}, slot: live("")},
		{name: "live, no rating on a channel whose rating cannot be read", limits: unratedAllowed, granted: true, channel: Channel{ContentRating: "Contains mild peril"}, slot: live("")},
		{name: "live, no rating on a rated channel, advisory age required", limits: access.MaturityLimits{MaxContentRating: "PG-13", MaxAdvisoryAge: 10, RequireAdvisoryAge: true}, channel: Channel{ContentRating: "TV-PG"}, slot: live("")},
		{name: "live, no rating on a rated channel, unrated content allowed", limits: unratedAllowed, channel: Channel{ContentRating: "TV-PG"}, slot: live(""), want: true},
		{name: "live, no rating on a channel rated above the ceiling, unrated content allowed", limits: unratedAllowed, channel: Channel{ContentRating: "TV-MA"}, slot: live("")},
		{name: "live, a placeholder on a rated channel: the channel's rating decides", limits: ceiling, channel: Channel{ContentRating: "TV-PG"}, slot: Program{Origin: ProgramOriginPlaceholder}, want: true},
		{name: "live, a placeholder on an unrated channel", limits: ceiling, slot: Program{Origin: ProgramOriginPlaceholder}},
		{name: "live, a placeholder that carries a rating is still decided by the channel", limits: ceiling, slot: Program{Origin: ProgramOriginPlaceholder, Rating: "TV-G"}},
		{name: "live, a placeholder, unrated content allowed", limits: unratedAllowed, channel: Channel{ContentRating: "TV-PG"}, slot: Program{Origin: ProgramOriginPlaceholder}, want: true},
		{name: "live, a ceiling that resolves to no age", limits: access.MaturityLimits{MaxContentRating: " ", AllowUnratedContent: true}, granted: true, slot: live("TV-G")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			playable := map[int]playableFile{}
			for _, id := range tc.playable {
				playable[id] = playableFile{}
			}
			if got := (viewer{limits: tc.limits}).admitsSlot(tc.channel, tc.granted, tc.slot, playable); got != tc.want {
				t.Errorf("admitted = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestGuideTuneAndSessionsAgreeOnALiveSlot pins that there is one answer to
// "may this profile watch this now" on a live channel. The guide and tune
// decide a slot with admitsSlot; a live session decides what is on air with
// admitsOnAir. For every combination of a profile's limits, a grant, a
// channel's rating and a slot's, the two agree, so no profile can start a
// channel whose slot the guide shows as unavailable, or be refused one the
// guide shows. With no guide row at all, a session is decided as a
// placeholder slot is.
func TestGuideTuneAndSessionsAgreeOnALiveSlot(t *testing.T) {
	ratings := []string{"", "TV-G", "TV-PG", "TV-MA", "Contains mild peril"}
	limits := []access.MaturityLimits{
		{},
		{MaxContentRating: "PG-13"},
		{MaxContentRating: "PG-13", AllowUnratedContent: true},
		{MaxContentRating: " ", AllowUnratedContent: true},
		{MaxAdvisoryAge: 10, RequireAdvisoryAge: true},
		{MaxContentRating: "PG-13", MaxAdvisoryAge: 10, RequireAdvisoryAge: true},
	}
	checked := 0
	for _, limit := range limits {
		for _, granted := range []bool{false, true} {
			for _, channelRating := range ratings {
				v, channel := viewer{limits: limit}, Channel{ContentRating: channelRating}
				placeholder := Program{Origin: ProgramOriginPlaceholder}
				if guide, session := v.admitsSlot(channel, granted, placeholder, nil), v.admitsOnAir(channel, granted, nil); guide != session {
					t.Errorf("limits %+v, granted %t, channel %q, no guide row: the guide's placeholder %t, a session %t", limit, granted, channelRating, guide, session)
				}
				for _, origin := range []ProgramOrigin{ProgramOriginXMLTV, ProgramOriginPlaceholder} {
					for _, slotRating := range ratings {
						slot := Program{Origin: origin, Rating: slotRating}
						guide, session := v.admitsSlot(channel, granted, slot, nil), v.admitsOnAir(channel, granted, &slot)
						if guide != session {
							t.Errorf("limits %+v, granted %t, channel %q, %s slot %q: the guide and tune %t, a session %t", limit, granted, channelRating, origin, slotRating, guide, session)
						}
						checked++
					}
				}
			}
		}
	}
	if checked != 600 {
		t.Fatalf("%d combinations were compared, want 600", checked)
	}
	// The case by itself: a profile with a ceiling, a channel rated
	// within it, a guide slot with no rating. All three admit it.
	restricted, rated := viewer{limits: access.MaturityLimits{MaxContentRating: "PG-13"}}, Channel{ContentRating: "TV-PG"}
	unratedSlot := Program{Origin: ProgramOriginXMLTV}
	if !restricted.admitsSlot(rated, false, unratedSlot, nil) || !restricted.admitsOnAir(rated, false, &unratedSlot) || !restricted.admitsOnAir(rated, false, nil) {
		t.Error("a restricted profile is not admitted to an unrated slot of a channel rated within its ceiling")
	}
}

// TestHiddenCollections pins what a profile's hidden collection hides: the
// collection, and from the profile's lists a channel that no collection it
// still shows holds, unless it is a favorite. The channel stays reachable by
// id either way. A collection that is not visible by default is shown only
// to a profile it is granted to.
func TestHiddenCollections(t *testing.T) {
	channels := []Channel{{ID: "a", Number: "1"}, {ID: "b", Number: "2"}, {ID: "c", Number: "3"}, {ID: "loose", Number: "4"}}
	collections := []Collection{
		{ID: "first", SortOrder: 1, DefaultVisible: true}, {ID: "second", SortOrder: 2, DefaultVisible: true},
		{ID: "quiet", SortOrder: 3},
	}
	members := []CollectionChannel{
		{CollectionID: "first", ChannelID: "a"}, {CollectionID: "first", ChannelID: "b"},
		{CollectionID: "quiet", ChannelID: "c"},
		{CollectionID: "second", ChannelID: "b"},
	}
	collectionIDs := func(l lineup) []string {
		var ids []string
		for _, c := range l.collections {
			ids = append(ids, c.ID)
		}
		return ids
	}
	all := []string{"a", "b", "c", "loose"}
	cases := []struct {
		name            string
		viewer          viewer
		wantCollections []string
		wantListed      []string
	}{
		{"nothing hidden", viewer{}, []string{"first", "second"}, all},
		{"a hidden collection takes its own channels off the lists", viewer{hidden: idSet([]string{"first"})},
			[]string{"second"}, []string{"b", "c", "loose"}},
		{"a favorite stays listed", viewer{hidden: idSet([]string{"first"}), favorites: idSet([]string{"a"})},
			[]string{"second"}, all},
		{"a granted collection is shown though not visible by default", viewer{granted: idSet([]string{"quiet"})},
			[]string{"first", "second", "quiet"}, all},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := buildLineup(tc.viewer, channels, collections, members)
			if got := collectionIDs(l); !slices.Equal(got, tc.wantCollections) {
				t.Errorf("collections = %v, want %v", got, tc.wantCollections)
			}
			if got := listedIDs(l); !slices.Equal(got, tc.wantListed) {
				t.Errorf("listed channels = %v, want %v", got, tc.wantListed)
			}
			if got := channelIDs(l.seenChannels()); !slices.Equal(got, all) {
				t.Errorf("reachable channels = %v, want %v: hiding is not access", got, all)
			}
		})
	}
}

// TestFavoritesOnlyKeepsTheFavorites pins the favorites filter of the channel
// list and the guide: asked for favorites, a profile gets its favorites and
// no other channel, across the whole lineup and within one collection, and a
// profile with none gets nothing rather than everything.
func TestFavoritesOnlyKeepsTheFavorites(t *testing.T) {
	channels := []Channel{{ID: "a", Number: "1"}, {ID: "b", Number: "2"}, {ID: "c", Number: "3"}}
	collections := []Collection{{ID: "pair", DefaultVisible: true}}
	members := []CollectionChannel{{CollectionID: "pair", ChannelID: "a"}, {CollectionID: "pair", ChannelID: "b"}}
	listed := func(v viewer, query ChannelQuery) []string {
		t.Helper()
		got, err := buildLineup(v, channels, collections, members).listed(query)
		if err != nil {
			t.Fatalf("listed: %v", err)
		}
		return channelIDs(got)
	}
	fan := viewer{favorites: idSet([]string{"b", "c"})}
	if got := listed(fan, ChannelQuery{}); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Errorf("every channel = %v, want a, b, c", got)
	}
	if got := listed(fan, ChannelQuery{FavoritesOnly: true}); !slices.Equal(got, []string{"b", "c"}) {
		t.Errorf("favorites = %v, want b, c", got)
	}
	if got := listed(fan, ChannelQuery{FavoritesOnly: true, CollectionID: "pair"}); !slices.Equal(got, []string{"b"}) {
		t.Errorf("favorites of the collection = %v, want b", got)
	}
	if got := listed(viewer{}, ChannelQuery{FavoritesOnly: true}); len(got) != 0 {
		t.Errorf("favorites of a profile with none = %v, want none", got)
	}
}

// TestCollectionChannelOrder pins the three channel orders of a collection
// and the lineup's own: numbers compare as numbers, so 10 follows 9.
func TestCollectionChannelOrder(t *testing.T) {
	channels := []Channel{
		{ID: "ten", Number: "10", Name: "Alpha"}, {ID: "nine", Number: "9", Name: "Charlie"},
		{ID: "sub", Number: "9.2", Name: "bravo"}, {ID: "named", Number: "HD", Name: "Delta"},
	}
	members := []CollectionChannel{{"c", "named", 0}, {"c", "ten", 1}, {"c", "sub", 2}, {"c", "nine", 3}}
	for order, want := range map[ChannelOrder][]string{
		ChannelOrderManual: {"named", "ten", "sub", "nine"},
		ChannelOrderNumber: {"nine", "sub", "ten", "named"},
		ChannelOrderName:   {"ten", "sub", "nine", "named"},
	} {
		l := buildLineup(viewer{}, channels, []Collection{{ID: "c", ChannelOrder: order, DefaultVisible: true}}, members)
		if got := l.collections[0].ChannelIDs; !slices.Equal(got, want) {
			t.Errorf("order %s = %v, want %v", order, got, want)
		}
		if got, want := channelIDs(l.seenChannels()), []string{"nine", "sub", "ten", "named"}; !slices.Equal(got, want) {
			t.Errorf("lineup order = %v, want %v", got, want)
		}
	}
}

// TestLineupRevision pins what moves a profile's lineup revision: each thing
// that changes what the profile sees or is admitted to, and nothing the
// profile does not see. The store bumps a collection's row revision whenever
// its channels are replaced and a channel's on every edit, so the cases that
// must not move the revision bump them as the store would.
func TestLineupRevision(t *testing.T) {
	channels := []Channel{{ID: "a", Revision: 1}, {ID: "b", Revision: 1}, {ID: "late", Revision: 1, ContentRating: "TV-MA"}}
	collections := []Collection{{ID: "one", Revision: 1, DefaultVisible: true}, {ID: "two", Revision: 1, DefaultVisible: true}}
	members := []CollectionChannel{
		{CollectionID: "one", ChannelID: "a"}, {CollectionID: "two", ChannelID: "late"}, {CollectionID: "two", ChannelID: "b"},
	}
	ceiling := access.MaturityLimits{MaxContentRating: "PG-13"}
	child := viewer{userID: 1, profileID: "p", isChild: true, granted: idSet([]string{"one"}), limits: ceiling}
	base := buildLineup(child, channels, collections, members).revision

	type edit = func(v *viewer, channels []Channel, collections []Collection, members *[]CollectionChannel)
	edited := func(change edit) string {
		v, ch, co, me := child, slices.Clone(channels), slices.Clone(collections), slices.Clone(members)
		change(&v, ch, co, &me)
		return buildLineup(v, ch, co, me).revision
	}
	changes := map[string]edit{
		"a second grant": func(v *viewer, _ []Channel, _ []Collection, _ *[]CollectionChannel) {
			v.granted = idSet([]string{"one", "two"})
		},
		"a channel's name":    func(_ *viewer, ch []Channel, _ []Collection, _ *[]CollectionChannel) { ch[0].Name = "Renamed" },
		"a channel's number":  func(_ *viewer, ch []Channel, _ []Collection, _ *[]CollectionChannel) { ch[0].Number = "7" },
		"a channel's artwork": func(_ *viewer, ch []Channel, _ []Collection, _ *[]CollectionChannel) { ch[0].ArtworkRef = "art" },
		"a channel found unplayable": func(_ *viewer, ch []Channel, _ []Collection, _ *[]CollectionChannel) {
			ch[0].Unsupported = time.Now().Unix()
		},
		"a collection's name":  func(_ *viewer, _ []Channel, co []Collection, _ *[]CollectionChannel) { co[0].Name = "Renamed" },
		"a collection's place": func(_ *viewer, _ []Channel, co []Collection, _ *[]CollectionChannel) { co[0].SortOrder = 9 },
		"a collection's channel order": func(_ *viewer, _ []Channel, co []Collection, _ *[]CollectionChannel) {
			co[0].ChannelOrder = ChannelOrderName
		},
		"a channel added to a grant": func(_ *viewer, _ []Channel, _ []Collection, me *[]CollectionChannel) {
			*me = append(*me, CollectionChannel{CollectionID: "one", ChannelID: "b"})
		},
		"a favorite": func(v *viewer, _ []Channel, _ []Collection, _ *[]CollectionChannel) {
			v.favorites = idSet([]string{"a"})
		},
		"a hidden collection": func(v *viewer, _ []Channel, _ []Collection, _ *[]CollectionChannel) {
			v.hidden = idSet([]string{"one"})
		},
		"the profile's ceiling": func(v *viewer, _ []Channel, _ []Collection, _ *[]CollectionChannel) { v.limits.MaxContentRating = "PG" },
		"a title allowance": func(v *viewer, _ []Channel, _ []Collection, _ *[]CollectionChannel) {
			v.limits.AllowedTitleIDs = []string{"movie"}
		},
		"the profile's libraries": func(v *viewer, _ []Channel, _ []Collection, _ *[]CollectionChannel) {
			v.filter.AllowedLibraryIDs = []int{}
		},
	}
	for name, change := range changes {
		if edited(change) == base {
			t.Errorf("%s left the revision unchanged", name)
		}
	}
	unseen := map[string]edit{
		"an edit to a channel outside the grant": func(_ *viewer, ch []Channel, _ []Collection, _ *[]CollectionChannel) {
			ch[1].Name, ch[1].Revision = "Renamed", 2
		},
		"an edit to a channel the ceiling hides": func(_ *viewer, ch []Channel, _ []Collection, _ *[]CollectionChannel) {
			ch[2].Name, ch[2].Revision = "Renamed", 2
		},
		"an edit to a collection that is not granted": func(_ *viewer, _ []Channel, co []Collection, _ *[]CollectionChannel) {
			co[1].Name, co[1].Revision = "Renamed", 2
		},
		"a channel added to a collection not granted": func(_ *viewer, _ []Channel, co []Collection, me *[]CollectionChannel) {
			co[1].Revision = 2
			*me = append(*me, CollectionChannel{CollectionID: "two", ChannelID: "a"})
		},
		"a channel the ceiling hides added to a granted collection": func(_ *viewer, _ []Channel, co []Collection, me *[]CollectionChannel) {
			co[0].Revision = 2
			*me = append(*me, CollectionChannel{CollectionID: "one", ChannelID: "late"})
		},
		"a disabled channel added to a granted collection": func(_ *viewer, _ []Channel, co []Collection, me *[]CollectionChannel) {
			co[0].Revision = 2
			*me = append(*me, CollectionChannel{CollectionID: "one", ChannelID: "disabled"})
		},
		"a write that changes nothing the profile is shown": func(_ *viewer, ch []Channel, co []Collection, _ *[]CollectionChannel) {
			ch[0].Revision, co[0].Revision = 2, 2
		},
	}
	for name, change := range unseen {
		if edited(change) != base {
			t.Errorf("%s changed the revision", name)
		}
	}
	other := child
	other.profileID = "q"
	if buildLineup(other, channels, collections, members).revision == base {
		t.Error("two profiles with the same lineup share a revision")
	}

	// A grant to a profile that is not a child shows it no new channel or
	// collection, and still decides which live slots it is admitted to.
	adult := viewer{userID: 1, profileID: "p", limits: ceiling}
	granted := adult
	granted.granted = idSet([]string{"one"})
	if buildLineup(granted, channels, collections, members).revision == buildLineup(adult, channels, collections, members).revision {
		t.Error("a grant to a profile that is not a child left the revision unchanged")
	}
}

// guideShape reads cells as "slot start-end", with "-" for unavailable time.
func guideShape(cells []GuideCell) (out []string) {
	for _, c := range cells {
		label := "-"
		if c.Program != nil {
			label = c.Program.ID
		}
		out = append(out, label+c.StartAt.Format(" 15:04")+c.EndAt.Format("-15:04"))
	}
	return out
}

// TestGuideCellsHideDeniedSlots pins that a slot the profile may not play
// leaves no cell in the guide: the cells are those of a timeline that never
// had the slot, and adjacent denied slots and holes are one stretch, so
// their number and where one ends and the next begins do not show.
func TestGuideCellsHideDeniedSlots(t *testing.T) {
	at := func(minute int) time.Time { return time.Date(2026, 12, 2, 20, minute, 0, 0, time.UTC) }
	slot := func(id string, from, to int) Program {
		return Program{ID: id, Title: "Title " + id, StartAt: at(from), EndAt: at(to), Origin: ProgramOriginScheduled}
	}
	allowed := func(denied ...string) func(Program) bool {
		return func(p Program) bool { return !slices.Contains(denied, p.ID) }
	}
	timeline := []Program{slot("a", -10, 10), slot("b", 10, 25), slot("c", 25, 31), slot("d", 40, 50), slot("e", 50, 70)}

	got := guideCells(timeline, at(0), at(60), allowed("b", "c", "e"))
	want := []string{"a 20:00-20:10", "- 20:10-20:40", "d 20:40-20:50", "- 20:50-21:00"}
	if !slices.Equal(guideShape(got), want) {
		t.Errorf("cells = %v, want %v", guideShape(got), want)
	}
	for _, cell := range got {
		if (cell.Program == nil) != (cell.Unavailable == UnavailableNoProgram) {
			t.Errorf("cell %v: a cell is a slot or unavailable time, never both or neither", cell)
		}
	}

	without := []Program{timeline[0], timeline[3]}
	if never := guideCells(without, at(0), at(60), allowed()); !reflect.DeepEqual(got, never) {
		t.Errorf("denied slots show: %+v, and with the slots never scheduled: %+v", got, never)
	}
}

// TestGuideCellsTileTheWindow pins that a row's cells cover the window once:
// a slot that began before the window or ends after it is cut to it, slots
// that overlap give cells that do not, and a slot wholly under the one
// before it gets none. The slot a cell carries keeps its own times.
func TestGuideCellsTileTheWindow(t *testing.T) {
	at := func(minute int) time.Time { return time.Date(2026, 12, 2, 20, minute, 0, 0, time.UTC) }
	slot := func(id string, from, to int) Program {
		return Program{ID: id, StartAt: at(from), EndAt: at(to), Origin: ProgramOriginScheduled}
	}
	timeline := []Program{
		slot("early", -30, 15), slot("over", 10, 30), slot("under", 12, 28), slot("denied", 20, 45), slot("late", 50, 90),
	}
	from, to := at(0), at(60)
	cells := guideCells(timeline, from, to, func(p Program) bool { return p.ID != "denied" })

	want := []string{"early 20:00-20:15", "over 20:15-20:30", "- 20:30-20:50", "late 20:50-21:00"}
	if !slices.Equal(guideShape(cells), want) {
		t.Fatalf("cells = %v, want %v", guideShape(cells), want)
	}
	cursor := from
	for _, cell := range cells {
		if !cell.StartAt.Equal(cursor) || !cell.EndAt.After(cell.StartAt) {
			t.Errorf("cell %v starts at %v, want %v and a positive length", guideShape([]GuideCell{cell}), cell.StartAt, cursor)
		}
		cursor = cell.EndAt
	}
	if !cursor.Equal(to) {
		t.Errorf("the cells end at %v, want the window's end %v", cursor, to)
	}
	if first, last := cells[0].Program, cells[3].Program; !first.StartAt.Equal(at(-30)) || !last.EndAt.Equal(at(90)) {
		t.Errorf("slots in cut cells run %v and %v; want their own times, which the cell does not change", first.StartAt, last.EndAt)
	}
}

// TestLineupRevisionFollowsWhetherTVIsAllowed: a profile that sees no
// channel either way is told when it may no longer use TV, and an allowed
// profile's revision does not change with the mode.
func TestLineupRevisionFollowsWhetherTVIsAllowed(t *testing.T) {
	open := lineup{viewer: viewer{userID: 1, profileID: "p"}}
	shut := open
	shut.viewer.restricted = true
	admin := shut
	admin.viewer.admin = true
	if open.seenLen() != 0 || !open.allowed() || shut.allowed() || !admin.allowed() {
		t.Fatal("fixture: want no channel seen, allowed in everyone mode and for an administrator only")
	}
	if open.computeRevision() == shut.computeRevision() {
		t.Error("the revision did not change when TV stopped being allowed")
	}
	if open.computeRevision() != admin.computeRevision() {
		t.Error("an allowed profile's revision changed with the mode")
	}
}

// TestAccessTargetKeysNeverRunTogether: a group's text, tabs and line
// breaks included, stays inside its member of the key.
func TestAccessTargetKeysNeverRunTogether(t *testing.T) {
	keys := map[string]AccessTarget{}
	for _, target := range []AccessTarget{
		{Kind: AccessTargetSourceGroup, SourceID: "a", Group: "b\tc"},
		{Kind: AccessTargetSourceGroup, SourceID: "a\tb", Group: "c"},
		{Kind: AccessTargetSourceGroup, SourceID: "a", Group: "b\nc"},
		{Kind: AccessTargetSourceGroup, SourceID: "a", Group: `b\nc`},
		{Kind: AccessTargetSource, SourceID: "a"},
		{Kind: AccessTargetAll},
	} {
		key := target.Key()
		if strings.ContainsAny(key, "\t\n") {
			t.Errorf("key %q of %+v holds a raw tab or line break", key, target)
		}
		if other, ok := keys[key]; ok {
			t.Errorf("%+v and %+v share the key %q", target, other, key)
		}
		keys[key] = target
	}
}

// TestLiveAccessRevisionFollowsTheMode: a live answer's revision moves when
// what let the profile reach the channel does.
func TestLiveAccessRevisionFollowsTheMode(t *testing.T) {
	v := viewer{userID: 1, profileID: "p"}
	channel := Channel{ID: "c", SourceID: "s", SourceGroup: "News"}
	everyone := liveAccessRevision(v, channel, false, false)
	v.restricted = true
	restricted := liveAccessRevision(v, channel, false, false)
	byCollection := liveAccessRevision(v, channel, false, true)
	if everyone == restricted || restricted == byCollection {
		t.Errorf("revisions %s, %s, %s: want each different", everyone, restricted, byCollection)
	}
}

// TestALiveAnswerIsKeptNoLongerThanItsBound: with no cue, a live access
// answer is reused within liveAccessFresh of when it was read and not after,
// so a lost allowance ends a session at its next fetch past that.
func TestALiveAnswerIsKeptNoLongerThanItsBound(t *testing.T) {
	var c liveAccessCache
	key := liveAccessKey{profileID: "p", channelID: "c"}
	read := time.Now()
	_, _, generation := c.get(key, read, read)
	c.put(key, LiveAccess{Until: read.Add(time.Hour)}, nil, read, read, generation)
	if _, kept, _ := c.get(key, read, read.Add(liveAccessFresh-time.Millisecond)); !kept {
		t.Error("an answer is not reused within its bound")
	}
	if _, kept, _ := c.get(key, read, read.Add(liveAccessFresh)); kept {
		t.Errorf("an answer is reused %v after it was read", liveAccessFresh)
	}
}

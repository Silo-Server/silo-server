package tv

import (
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
	"unsafe"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/access"

	"github.com/Silo-Server/silo-server/internal/tv/programkind"
)

// TestViewerGroupText pins how a source's group text is made fit to show,
// and that what it gives is a fixed point, so a name the group list answers
// is matched as it is when a client sends it back.
//
// Spaces (tabs and line breaks included) separate words: each run is one
// space, and the ends are trimmed. Other control characters, invalid UTF-8
// and invisible format characters are dropped without a trace, as are the
// characters that override text direction. The joiners (U+200C, U+200D)
// are kept between two visible characters, where scripts and emoji need
// them, and dropped anywhere else; the tag characters of a subdivision flag
// are kept after the flag's black flag. The text is then in NFC, so a name
// composed two ways is one name, and it is cut to MaxGroupRunes without
// splitting a character from the marks and joiners that follow it.
func TestViewerGroupText(t *testing.T) {
	england := "\U0001F3F4\U000E0067\U000E0062\U000E0065\U000E006E\U000E0067\U000E007F"
	cases := []struct{ raw, want string }{
		{"News", "News"},
		{"  News  ", "News"},
		{"News\tWorld\r\nToday", "News World Today"},
		{"News \x1b[31mWorld", "News [31mWorld"},
		{"News\x00Live", "NewsLive"},
		{"Sports\u202eevil", "Sportsevil"},
		{"Kids\u2066\u2069", "Kids"},
		{"Movies\xff\xfeLive", "MoviesLive"},
		{"\x00\x01\u200f", ""},
		{"   ", ""},
		// Composed two ways, one name.
		{"Caf\u00e9", "Caf\u00e9"},
		{"Cafe\u0301", "Caf\u00e9"},
		// Invisible format characters.
		{"\ufeffNews", "News"},
		{"\u200b", ""},
		{"Zero\u200bWidth", "ZeroWidth"},
		{"Soft\u00adhyphen", "Softhyphen"},
		{"Word\u2060Joiner", "WordJoiner"},
		{"\u200d", ""},
		{"News \u200d", "News"},
		{"\u200cNews\u200c", "News"},
		// Joiners a script or an emoji needs.
		{"\u0645\u06cc\u200c\u062e\u0648\u0627\u0647\u0645", "\u0645\u06cc\u200c\u062e\u0648\u0627\u0647\u0645"},
		{"\u0915\u094d\u200d\u0937", "\u0915\u094d\u200d\u0937"},
		{"Family \U0001F468\u200d\U0001F469", "Family \U0001F468\u200d\U0001F469"},
		{"\U0001F1EC\U0001F1E7 UK | Entertainment", "\U0001F1EC\U0001F1E7 UK | Entertainment"},
		{england + " Sport", england + " Sport"},
		{"\U000E0067News", "News"},
		// Cut to the bound, never inside a character.
		{strings.Repeat("\u00e9", 300), strings.Repeat("\u00e9", MaxGroupRunes)},
		{strings.Repeat("a ", 150), strings.TrimSpace(strings.Repeat("a ", 100))},
		{strings.Repeat("a", 199) + "x\u0301", strings.Repeat("a", 199)},
		{strings.Repeat("a", 198) + "\U0001F468\u200d\U0001F469", strings.Repeat("a", 198)},
	}
	for _, tc := range cases {
		got := ViewerGroup(tc.raw)
		if got != tc.want {
			t.Errorf("ViewerGroup(%q) = %q, want %q", tc.raw, got, tc.want)
		}
		if again := ViewerGroup(got); again != got {
			t.Errorf("ViewerGroup(%q) = %q, but that reads again as %q", tc.raw, got, again)
		}
	}
}

func groupNames(groups []VisibleGroup) []string {
	names := make([]string, len(groups))
	for i, g := range groups {
		names[i] = g.Name
	}
	return names
}

func groupCounts(groups []VisibleGroup) map[string]int {
	counts := make(map[string]int, len(groups))
	for _, g := range groups {
		counts[g.Name] = g.Channels
	}
	return counts
}

// TestLineupGroups pins which groups a profile is shown and with what
// counts: only groups that hold a channel the profile lists, counted for
// that profile, so a channel the access rules withhold is in no name and no
// count; no group is not a group; the same name from two sources is one
// group; and the order is by name, without regard to case.
func TestLineupGroups(t *testing.T) {
	channels := []Channel{
		{ID: "a1", SourceID: "list-a", Number: "1", Name: "One", Group: "News", ContentRating: "TV-PG"},
		{ID: "a2", SourceID: "list-a", Number: "2", Name: "Two", Group: "sports", ContentRating: "TV-PG"},
		{ID: "a3", SourceID: "list-a", Number: "3", Name: "Three", Group: "Late", ContentRating: "TV-MA"},
		{ID: "a4", SourceID: "list-a", Number: "4", Name: "Four", ContentRating: "TV-PG"},
		{ID: "b1", SourceID: "list-b", Number: "5", Name: "Five", Group: "News", ContentRating: "TV-PG"},
		{ID: "b2", SourceID: "list-b", Number: "6", Name: "Six", Group: "Kids", ContentRating: "TV-Y7"},
		{ID: "s1", SourceID: ScheduledSourceID, Number: "7", Name: "Seven"},
	}
	collections := []Collection{{ID: "kids", DefaultVisible: true}, {ID: "shut", DefaultVisible: true}}
	members := []CollectionChannel{{CollectionID: "kids", ChannelID: "b2"}, {CollectionID: "shut", ChannelID: "a2"}}
	ceiling := access.MaturityLimits{MaxContentRating: "PG-13"}

	t.Run("an unrestricted profile", func(t *testing.T) {
		l := buildLineup(viewer{}, channels, collections, members)
		groups := l.visibleGroups()
		if got, want := groupNames(groups), []string{"Kids", "Late", "News", "sports"}; !slices.Equal(got, want) {
			t.Errorf("groups = %v, want %v (by name without case, no empty group)", got, want)
		}
		if got := groupCounts(groups)["News"]; got != 2 {
			t.Errorf("News counts %d, want 2: one group for the name in both sources", got)
		}
	})
	t.Run("a ceiling hides a rated channel's group and count", func(t *testing.T) {
		groups := buildLineup(viewer{limits: ceiling}, channels, collections, members).visibleGroups()
		if got, want := groupNames(groups), []string{"Kids", "News", "sports"}; !slices.Equal(got, want) {
			t.Errorf("groups = %v, want %v", got, want)
		}
	})
	t.Run("a child sees only its granted channels' groups", func(t *testing.T) {
		groups := buildLineup(viewer{isChild: true, granted: idSet([]string{"kids"})}, channels, collections, members).visibleGroups()
		if got, want := groupCounts(groups), map[string]int{"Kids": 1}; len(got) != 1 || got["Kids"] != want["Kids"] {
			t.Errorf("groups = %v, want %v", got, want)
		}
	})
	t.Run("a child without a grant sees no group", func(t *testing.T) {
		if groups := buildLineup(viewer{isChild: true}, channels, collections, members).visibleGroups(); len(groups) != 0 {
			t.Errorf("groups = %v, want none", groups)
		}
	})
	t.Run("a channel the profile unlisted counts in no group", func(t *testing.T) {
		groups := buildLineup(viewer{hidden: idSet([]string{"shut"})}, channels, collections, members).visibleGroups()
		if slices.Contains(groupNames(groups), "sports") {
			t.Errorf("groups = %v: sports holds only a channel the profile hid", groupNames(groups))
		}
	})
}

// TestLineupShownGroups pins when a group is left to the collection that
// keeps it in sync: only when one collection the profile is shown holds
// every channel the profile lists under that name.
func TestLineupShownGroups(t *testing.T) {
	channels := []Channel{
		{ID: "a1", SourceID: "a", Number: "1", Name: "One", Group: "Sports"},
		{ID: "a2", SourceID: "a", Number: "2", Name: "Two", Group: "Sports"},
		{ID: "a3", SourceID: "a", Number: "3", Name: "Three", Group: "News"},
		{ID: "b1", SourceID: "b", Number: "4", Name: "Four", Group: "News"},
	}
	synced := func(groups ...string) Collection {
		c := Collection{ID: "c", DefaultVisible: true}
		for _, group := range groups {
			c.Groups = append(c.Groups, CollectionGroup{SourceID: "a", Group: group})
		}
		return c
	}
	members := func(ids ...string) (out []CollectionChannel) {
		for _, id := range ids {
			out = append(out, CollectionChannel{CollectionID: "c", ChannelID: id, Position: syncedPosition})
		}
		return out
	}
	for _, test := range []struct {
		name       string
		viewer     viewer
		collection Collection
		members    []CollectionChannel
		want       []string
	}{
		{"all of it is synced", viewer{}, synced("Sports"), members("a1", "a2"), []string{"News"}},
		{"one was left out", viewer{}, synced("Sports"), members("a1"), []string{"News", "Sports"}},
		{"held, and not synced", viewer{}, synced(), members("a1", "a2"), []string{"News", "Sports"}},
		{"another source has one alike", viewer{}, synced("News"), members("a3"), []string{"News", "Sports"}},
		{"the profile hid the collection", viewer{hidden: idSet([]string{"c"}), favorites: idSet([]string{"a1", "a2"})},
			synced("Sports"), members("a1", "a2"), []string{"News", "Sports"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			l := buildLineup(test.viewer, channels, []Collection{test.collection}, test.members)
			if got := groupNames(l.shownGroups()); !slices.Equal(got, test.want) {
				t.Errorf("groups shown = %v, want %v", got, test.want)
			}
			if got := groupNames(l.visibleGroups()); !slices.Contains(got, "Sports") {
				t.Errorf("groups = %v: what plays a group must still find it", got)
			}
		})
	}
	// Ending the sync keeps the channels and brings the group back, so the
	// revision a client keeps the groups under must change with it.
	before := buildLineup(viewer{}, channels, []Collection{synced("Sports")}, members("a1", "a2"))
	after := buildLineup(viewer{}, channels, []Collection{synced()}, members("a1", "a2"))
	if before.revision == after.revision {
		t.Error("the revision did not change with the groups shown")
	}
}

// TestLineupGroupFilter pins the group filter: the group's listed channels in
// lineup order, combined with the other filters, the name read as
// ViewerGroup reads it, and a name that is no group keeping nothing.
func TestLineupGroupFilter(t *testing.T) {
	channels := []Channel{
		{ID: "n2", SourceID: "list-a", Number: "20", Name: "Twenty", Group: "News"},
		{ID: "n1", SourceID: "list-b", Number: "10", Name: "Ten", Group: "News"},
		{ID: "s1", SourceID: "list-a", Number: "15", Name: "Fifteen", Group: "Sports"},
		{ID: "u1", SourceID: "list-a", Number: "5", Name: "Five"},
	}
	collections := []Collection{{ID: "c", DefaultVisible: true}}
	members := []CollectionChannel{{CollectionID: "c", ChannelID: "n2"}, {CollectionID: "c", ChannelID: "s1"}}
	l := buildLineup(viewer{favorites: idSet([]string{"n1"})}, channels, collections, members)
	cases := []struct {
		name  string
		query ChannelQuery
		want  []string
	}{
		{"a group in lineup order", ChannelQuery{Group: "News"}, []string{"n1", "n2"}},
		{"the name read as shown", ChannelQuery{Group: " News\t"}, []string{"n1", "n2"}},
		{"with favorites", ChannelQuery{Group: "News", FavoritesOnly: true}, []string{"n1"}},
		{"with a collection", ChannelQuery{Group: "News", CollectionID: "c"}, []string{"n2"}},
		{"a name no channel has", ChannelQuery{Group: "Weather"}, nil},
		{"a name that is no text", ChannelQuery{Group: "\x01"}, nil},
	}
	if _, err := l.listed(ChannelQuery{Group: "\x01", CollectionID: "unseen"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("a collection the profile is not shown, with a group that is no text: %v, want ErrNotFound", err)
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
}

// TestLineupRevisionFollowsGroup pins that a channel moving to another group
// gives the profile another lineup revision: the group is part of what it
// is shown.
func TestLineupRevisionFollowsGroup(t *testing.T) {
	before := buildLineup(viewer{}, []Channel{{ID: "a", SourceID: "list", Group: "News"}}, nil, nil)
	after := buildLineup(viewer{}, []Channel{{ID: "a", SourceID: "list", Group: "Sports"}}, nil, nil)
	if before.revision == after.revision {
		t.Error("the revision did not change with the channel's group")
	}
}

// FuzzViewerGroupIsAFixedPoint checks, for any text, that what ViewerGroup
// gives reads again as itself, is valid text within the bound, and has no
// space at either end: a name the group list answers always matches when it
// is sent back.
func FuzzViewerGroupIsAFixedPoint(f *testing.F) {
	for _, seed := range []string{"News", " a\tb ", "Cafe\u0301", "\u200d", "a\u200d\u200db", "\U0001F1EC\U0001F1E7\U0001F1EC",
		"\U0001F3F4\U000E0067\U000E007F", "x\u0301\u0302", "\xff\u202e", strings.Repeat("\U0001F468\u200d", 120)} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		name := ViewerGroup(raw)
		if again := ViewerGroup(name); again != name {
			t.Fatalf("ViewerGroup(%q) = %q, which reads again as %q", raw, name, again)
		}
		if !utf8.ValidString(name) || utf8.RuneCountInString(name) > MaxGroupRunes || strings.TrimSpace(name) != name {
			t.Fatalf("ViewerGroup(%q) = %q: invalid, too long or not trimmed", raw, name)
		}
	})
}

// TestAGroupPageCopiesOnlyItsWindow pins that a page of one group is cut
// from an index the lineup keeps, not from a copy of the whole group: a
// page of 25 channels of a group of 10,000 allocates about what 25
// channels take. It also pins what such a page holds: the group's listed
// channels in lineup order from the offset, the count of them all, and the
// favorites alone when asked.
func TestAGroupPageCopiesOnlyItsWindow(t *testing.T) {
	const size = 10_000
	channels := make([]Channel, 0, 2*size)
	for i := range 2 * size {
		group := "Big"
		if i%2 == 1 {
			group = "Other"
		}
		channels = append(channels, Channel{ID: fmt.Sprintf("c%05d", i), SourceID: "list", Number: strconv.Itoa(i + 1), Group: group})
	}
	l := buildLineup(viewer{favorites: idSet([]string{"c00004", "c00010", "c00011"})}, channels, nil, nil)
	page, total, err := listedPage(l, ChannelQuery{Group: "Big"}, 2, 3)
	if err != nil || total != size || !slices.Equal(channelIDs(page), []string{"c00004", "c00006", "c00008"}) {
		t.Fatalf("page %v of %d, %v; want c00004, c00006, c00008 of %d", channelIDs(page), total, err, size)
	}
	page, total, _ = listedPage(l, ChannelQuery{Group: "Big", FavoritesOnly: true}, 1, 5)
	if total != 2 || !slices.Equal(channelIDs(page), []string{"c00010"}) {
		t.Errorf("favorites of the group: page %v of %d, want [c00010] of 2", channelIDs(page), total)
	}
	if page, total, _ := listedPage(l, ChannelQuery{Group: "Big"}, size+5, 25); len(page) != 0 || total != size {
		t.Errorf("past the end: %d channels of %d", len(page), total)
	}
	if _, _, err := listedPage(l, ChannelQuery{Group: "Big"}, 0, 25); err != nil { // the index is built once, by the first page
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for offset := 0; offset < 100*25; offset += 25 {
		if _, _, err := listedPage(l, ChannelQuery{Group: "Big"}, offset, 25); err != nil {
			t.Fatal(err)
		}
	}
	runtime.ReadMemStats(&after)
	perPage := (after.TotalAlloc - before.TotalAlloc) / 100
	if limit := uint64(25 * unsafe.Sizeof(VisibleChannel{}) * 4); perPage > limit {
		t.Errorf("a page of 25 allocated %d bytes, more than %d: the page copies more than its window", perPage, limit)
	}
}

// storedChannel is one tv_channels row as channelColumns reads it.
type storedChannel []any

func (storedChannel) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r storedChannel) Values() ([]any, error)                     { return r, nil }
func (storedChannel) RawValues() [][]byte                          { return nil }
func (storedChannel) Conn() *pgx.Conn                              { return nil }

func (r storedChannel) Scan(dest ...any) error {
	for i, d := range dest {
		reflect.ValueOf(d).Elem().Set(reflect.ValueOf(r[i]))
	}
	return nil
}

// TestStoredGroupsAreReadAsShown pins the read of a channel's stored group:
// the text as ViewerGroup shows it, one string for a name however many
// channels carry it, and none on a scheduled channel whatever its row holds.
func TestStoredGroupsAreReadAsShown(t *testing.T) {
	row := func(id, source, group string) storedChannel {
		return storedChannel{id, source, id, "1", "Name", "", true, true, []string(nil), "", "", "", (*OnScreenLogo)(nil), "", 0, group, int64(1), time.Time{}, time.Time{}, false, int64(0), programkind.Kind(""), false}
	}
	first, err := scanChannel(row("a", "list", "  News\t"+strings.Repeat("x", 3)))
	if err != nil || first.Group != "News xxx" {
		t.Fatalf("group %q, %v; want the text as shown", first.Group, err)
	}
	second, _ := scanChannel(row("b", "list", "News xxx"))
	if unsafe.StringData(first.Group) != unsafe.StringData(second.Group) {
		t.Error("two channels of one group hold two copies of its name")
	}
	if scheduled, _ := scanChannel(row("c", ScheduledSourceID, "Sneaky")); scheduled.Group != "" {
		t.Errorf("a scheduled channel's group %q, want none", scheduled.Group)
	}
}

// listedPage is the page of query's list from offset, and the list's size.
func listedPage(l lineup, query ChannelQuery, offset, limit int) ([]VisibleChannel, int, error) {
	page, _, total, err := l.listedWindow(query, ListPosition{Offset: offset}, limit)
	return page, total, err
}

// TestGroupsAreSharedAndCounted pins what a lineup's groups cost: a profile
// that lists every channel reads the base's one list of groups, and the
// groups of one that does not are its own and counted with its view, as the
// base's group index is with the base, in the cache that holds them.
func TestGroupsAreSharedAndCounted(t *testing.T) {
	channels := make([]Channel, 2000)
	for i := range channels {
		channels[i] = Channel{ID: strconv.Itoa(i), SourceID: "list", Group: "group " + strconv.Itoa(i%200), ContentRating: "TV-PG"}
		if i%10 == 0 {
			channels[i].ContentRating = "TV-MA"
		}
	}
	base := newLineupBase(channels, nil, nil, true)
	c := newLineupCache(time.Minute, budgetOf(DefaultLineupCacheBytes))
	if got, _ := c.base(t.Context(), false, func(*lineupBase) (*lineupBase, error) { return base, nil }); got != base {
		t.Fatal("the base was not answered")
	}
	view := func(key string, v viewer) lineup {
		l, _ := c.get(t.Context(), key, func() (lineup, error) { return buildView(v, base, nil), nil })
		return l
	}
	everyone, also := view("a", viewer{profileID: "a"}), view("b", viewer{profileID: "b"})
	if a, b := everyone.visibleGroups(), also.visibleGroups(); len(a) != 200 || &a[0] != &b[0] {
		t.Errorf("two profiles that list every channel hold %d and %d groups apart", len(a), len(b))
	}
	limited := view("c", viewer{profileID: "c", limits: access.MaturityLimits{MaxContentRating: "PG-13"}})
	before := limited.cost()
	if groups := limited.visibleGroups(); len(groups) != 180 || limited.cost() < before+24*len(groups) {
		t.Errorf("a profile's own %d groups cost %d bytes more, want at least %d", len(groups), limited.cost()-before, 24*len(groups))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if want := everyone.cost() + also.cost() + limited.cost(); c.bytes != want || c.baseBytes != base.cost() || base.cost() <= newLineupBase(channels, nil, nil, true).cost() {
		t.Errorf("the cache counts %d bytes of views and %d of the base, want %d and the base with its group index (%d)",
			c.bytes, c.baseBytes, want, base.cost())
	}
}

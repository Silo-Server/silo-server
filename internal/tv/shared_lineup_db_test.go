package tv

import (
	"context"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/database/dbtest"
)

// TestAGrantedProfileReadsItsOwnBaseDB pins that a profile never pairs what
// it was given with a shared base from a different generation. The
// shared base is cached; a channel is then turned off and a collection
// holding it added to a child, and no cue drops the cache. The
// child reads its own base with what it was given, in one snapshot, and does not
// see the channel; a profile with no grant is served the cached base, as
// any cached lineup was until its cue, and its cue drops it.
func TestAGrantedProfileReadsItsOwnBaseDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	off := f.addChannel(t, f.prefix+"Soon off", true, "")
	granted := f.addProfile(t, "granted", true)
	plain := f.addProfile(t, "plain", false)
	p := NewProjector(f.repo)
	p.EnableLineupCache()
	if _, err := p.VisibleChannel(ctx, plain, off); err != nil {
		t.Fatalf("the channel before it is turned off: %v", err)
	}
	f.exec(t, `UPDATE tv_channels SET enabled = false WHERE id = $1`, off)
	f.grant(t, granted, f.addCollection(t, "late", off))
	if _, err := p.VisibleChannel(ctx, granted, off); err == nil {
		t.Error("a profile granted a collection after the shared base was read saw its channel by the old base")
	}
	if _, err := p.VisibleChannel(ctx, plain, off); err != nil {
		t.Errorf("a profile with no grant, before the cue: %v; want the cached base's answer", err)
	}
	p.InvalidateLineups()
	if _, err := p.VisibleChannel(ctx, plain, off); err == nil {
		t.Error("the channel turned off is still seen after the cue")
	}
}

// TestSharedAndOwnLineupsAgreeDB pins, through the stored rows, that a
// lineup read through the cache (a view of the shared base for a profile
// with no grant) answers every read as the lineup read whole in one
// snapshot does, with live channels offered and not.
//
// The channels are scheduled and live: live ones of a source that is on
// and of one that is off, some turned off or gone from their list, with
// groups, numbers (some dotted), ratings (one no age reads) and programs on
// air, rated and not; collections offered by default and not, in the
// administrator's, number and name order. The profiles are many and mixed:
// children with grants and one without, adults with and without, rating
// ceilings with unrated content allowed and not, favorites and hidden
// collections, an adult that hides the collection it is granted. One warm
// cached projector is read with the switch on, off and on again. Every read
// is compared: the channel list unfiltered and in every filter
// (collection, favorites, group, search, accented or not) and position
// (offset, backward, around, number), with its revision; the guide and On
// Now pages, of a list and of one channel; a channel and a program by id;
// the collections and the groups. It runs in a database of its own
// (dbtest.Own): a cached read and a whole one compare the same rows only
// while nothing else writes them, and tests of other packages may write
// the shared one meanwhile. Its reads keep to its own channels all the
// same (its token in their names and groups), but for the unfiltered ones.
// The test fails if a check would be vacuous (no group, no live channel,
// nothing on air).
func TestSharedAndOwnLineupsAgreeDB(t *testing.T) {
	f := newLiveFixtureOn(t, newProjectionFixtureOn(t, newScheduleFixtureAt(t, dbtest.Own(t))), true)
	var offered atomic.Bool
	t.Cleanup(SetLiveChannelsOffered(func(context.Context) bool { return offered.Load() }))
	ctx := context.Background()
	r := rand.New(rand.NewPCG(4, 2))
	token := strings.ReplaceAll(f.prefix, "-", "")
	group := func(i int) string { return token + []string{"news", "sport", "kids"}[i%3] }
	ratings := []string{"", "PG", "TV-MA", "TV-Y7", "Contains peril"}
	offSource, err := f.repo.CreateSource(ctx, Source{Kind: SourceKindPlaylist, Name: f.prefix + "off", Enabled: false})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, offSource.ID) })
	var channels, live, programs []string
	for i := range 48 {
		name := fmt.Sprintf("%s %s %d", token, []string{"News", "Sport", "Caf\u00e9", "Kids"}[i%4], i)
		number := strconv.Itoa(9000 + i)
		if i%6 == 2 {
			number += ".1"
		}
		if i%4 == 0 {
			id := f.addChannel(t, name, i%12 != 4, "")
			f.exec(t, `UPDATE tv_channels SET number = $2, content_rating = $3 WHERE id = $1`, id, number, ratings[i%5])
			channels = append(channels, id)
			continue
		}
		source := f.sourceID
		if i%8 == 3 {
			source = offSource.ID
		}
		channel, err := f.repo.CreateChannel(ctx, Channel{SourceID: source, SourceChannelID: f.prefix + strconv.Itoa(i), Name: name,
			Number: number, Enabled: i%11 != 5, Present: i%13 != 7, ContentRating: ratings[i%5]})
		if err != nil {
			t.Fatal(err)
		}
		f.exec(t, `UPDATE tv_channels SET source_group = $2 WHERE id = $1`, channel.ID, group(i))
		channels, live = append(channels, channel.ID), append(live, channel.ID)
		if i%3 != 0 {
			programs = append(programs, f.onAir(t, channel.ID, ProgramOriginXMLTV, ratings[(i+2)%5]).ID)
		}
	}
	var collections []string
	for c := range 4 {
		var members []string
		for _, i := range r.Perm(len(channels))[:10+c*4] {
			members = append(members, channels[i])
		}
		collections = append(collections, f.addCollection(t, fmt.Sprintf("set-%d", c), members...))
	}
	// One collection not offered by default, and orders other than the
	// administrator's.
	f.exec(t, `UPDATE tv_collections SET default_visible = false WHERE id = $1`, collections[1])
	f.exec(t, `UPDATE tv_collections SET channel_order = $2 WHERE id = $1`, collections[2], string(ChannelOrderNumber))
	f.exec(t, `UPDATE tv_collections SET channel_order = $2 WHERE id = $1`, collections[3], string(ChannelOrderName))
	scopes := seedMixedProfiles(t, f, r, channels, collections)

	now := time.Now().UTC()
	var sawGroup, sawLive, sawOnAir bool
	// One warm cached projector across the switch turned off and on again.
	cached := NewProjector(f.repo)
	cached.EnableLineupCache()
	for _, mode := range []bool{true, false, true} {
		offered.Store(mode)
		whole := NewProjector(f.repo)
		for _, scope := range scopes {
			name := fmt.Sprintf("%s (live offered %t)", scope.ProfileID, mode)
			compareLineupReads(t, name, cached, whole, scope, lineupReads{token: token, group: group, channels: channels,
				collections: collections, programs: programs, now: now})
			ga, _, _ := cached.VisibleGroups(ctx, scope)
			for _, g := range ga {
				sawGroup = sawGroup || strings.HasPrefix(g.Name, token)
			}
			listed, _, _, _, _ := cached.VisibleChannelPage(ctx, scope, ChannelQuery{Search: token}, ListPosition{}, 100)
			for _, c := range listed {
				sawLive = sawLive || slices.Contains(live, c.ID)
			}
			for _, id := range programs {
				_, err := cached.VisibleProgram(ctx, scope, id)
				sawOnAir = sawOnAir || err == nil
			}
		}
	}
	if !sawGroup || !sawLive || !sawOnAir {
		t.Errorf("vacuous: a group seen %t, a live channel listed %t, a program on air %t", sawGroup, sawLive, sawOnAir)
	}
}

// seedMixedProfiles adds the profiles TestSharedAndOwnLineupsAgreeDB reads
// as: children with grants and one without, adults with and without,
// rating ceilings with unrated content allowed and not, favorites and
// hidden collections, an adult that hides the collection it is granted.
func seedMixedProfiles(t *testing.T, f *liveFixture, r *rand.Rand, channels, collections []string) []access.Scope {
	t.Helper()
	var scopes []access.Scope
	for i := range 12 {
		// Profile 11 is a child with no grant.
		scope := f.addProfile(t, fmt.Sprintf("p%d", i), i%5 == 0 || i == 11)
		if i%3 == 1 {
			// Unrated content is not allowed, but for profile 4.
			scope.MaturityLimits = access.MaturityLimits{MaxContentRating: "PG-13", AllowUnratedContent: i == 4}
		}
		if i%5 == 0 || i%7 == 3 {
			f.grant(t, scope, collections[i%len(collections)])
		}
		for _, k := range r.Perm(len(channels))[:6] {
			f.exec(t, `INSERT INTO tv_profile_favorites (user_id, profile_id, channel_id) VALUES ($1, $2, $3)`, scope.UserID, scope.ProfileID, channels[k])
		}
		switch {
		case i == 3: // an adult that hides the collection it is granted
			f.exec(t, `INSERT INTO tv_profile_hidden_collections (user_id, profile_id, collection_id) VALUES ($1, $2, $3)`,
				scope.UserID, scope.ProfileID, collections[i%len(collections)])
		case i%2 == 0:
			f.exec(t, `INSERT INTO tv_profile_hidden_collections (user_id, profile_id, collection_id) VALUES ($1, $2, $3)`,
				scope.UserID, scope.ProfileID, collections[(i+1)%len(collections)])
		}
		scopes = append(scopes, scope)
	}
	return scopes
}

// lineupReads is what compareLineupReads asks of a test's rows.
type lineupReads struct {
	token                           string
	group                           func(int) string
	channels, collections, programs []string
	now                             time.Time
}

// completeRead repeats read until its search is complete: a search answers
// in part when what is on air is not read within nowWait, as on a busy
// computer.
func completeRead[T any](t *testing.T, p *Projector, read func(*Projector) (T, error), partial func(T) bool) (page T, err error) {
	t.Helper()
	eventually(t, "a complete search", func() bool {
		page, err = read(p)
		return err != nil || !partial(page)
	})
	return page, err
}

// compareLineupReads fails the test unless the two projectors answer every
// read of the scope alike.
func compareLineupReads(t *testing.T, name string, a, b *Projector, scope access.Scope, in lineupReads) {
	t.Helper()
	ctx := context.Background()
	same := func(what string, x, y any, xerr, yerr error) {
		t.Helper()
		if (xerr == nil) != (yerr == nil) || !reflect.DeepEqual(x, y) {
			t.Fatalf("%s: %s: cached %+v (%v), whole %+v (%v)", name, what, x, xerr, y, yerr)
		}
	}
	queries := []ChannelQuery{{}, {FavoritesOnly: true}, {Search: in.token}, {Search: in.token + " news"},
		{Search: in.token + " cafe"}, {Search: in.token + " caf\u00e9"}, {Search: in.token, FavoritesOnly: true},
		{Search: in.token, Group: in.group(1)}, {Group: in.group(0)}, {Group: in.group(2), FavoritesOnly: true}}
	for _, id := range in.collections {
		queries = append(queries, ChannelQuery{CollectionID: id}, ChannelQuery{CollectionID: id, FavoritesOnly: true},
			ChannelQuery{CollectionID: id, Search: in.token + " sport"})
	}
	positions := []ListPosition{{}, {Offset: 3}, {Offset: 40}, {Offset: 6, Backward: true}, {Around: in.channels[17]},
		{Around: in.channels[30]}, {Around: in.channels[1]}}
	// Both projectors page through a lineup with the same code, so every position
	// is asked of one plain list, one search and one collection.
	for i, query := range queries {
		at := positions
		switch {
		case i == 0:
			at = append(slices.Clone(at), ListPosition{FromNumber: "9010"}, ListPosition{FromNumber: "9014.1"}, ListPosition{FromNumber: "1"})
		case i != 2 && (query.CollectionID != in.collections[0] || query.FavoritesOnly || query.Search != ""):
			at = []ListPosition{{}, {Around: in.channels[17]}}
		}
		for _, pos := range at {
			type page struct {
				IDs           []string
				Offset, Total int
				Revision      PageRevision
			}
			read := func(p *Projector) (page, error) {
				channels, offset, total, revision, err := p.VisibleChannelPage(ctx, scope, query, pos, 5)
				return page{channelIDs(channels), offset, total, revision}, err
			}
			guide := func(p *Projector) (GuidePage, error) {
				return p.GuidePage(ctx, scope, GuideQuery{ChannelQuery: query, ListPosition: pos, Limit: 4, From: in.now, To: in.now.Add(time.Hour)})
			}
			onNow := func(p *Projector) (OnNowPage, error) {
				return p.OnNow(ctx, scope, OnNowQuery{ChannelQuery: query, ListPosition: pos, Limit: 4, At: in.now})
			}
			x, xerr := completeRead(t, a, read, func(p page) bool { return p.Revision.Search.Partial })
			y, yerr := completeRead(t, b, read, func(p page) bool { return p.Revision.Search.Partial })
			same(fmt.Sprintf("channels %+v at %+v", query, pos), x, y, xerr, yerr)
			gx, gxerr := completeRead(t, a, guide, func(p GuidePage) bool { return p.Search.Partial })
			gy, gyerr := completeRead(t, b, guide, func(p GuidePage) bool { return p.Search.Partial })
			same(fmt.Sprintf("guide %+v at %+v", query, pos), gx, gy, gxerr, gyerr)
			ox, oxerr := completeRead(t, a, onNow, func(p OnNowPage) bool { return p.Search.Partial })
			oy, oyerr := completeRead(t, b, onNow, func(p OnNowPage) bool { return p.Search.Partial })
			same(fmt.Sprintf("On Now %+v at %+v", query, pos), ox, oy, oxerr, oyerr)
		}
	}
	for i, id := range in.channels {
		x, xerr := a.VisibleChannel(ctx, scope, id)
		y, yerr := b.VisibleChannel(ctx, scope, id)
		same("channel "+id, x, y, xerr, yerr)
		// Whether a channel is seen decides its guide and On Now too, so one of each
		// kind the test seeds is asked for them: scheduled and live, on and off, of a
		// source that is off, gone from its list, of every rating, with a program and
		// without.
		if !slices.Contains([]int{0, 1, 2, 3, 4, 5, 7, 8, 9, 10, 13}, i) {
			continue
		}
		gx, gxerr := a.GuidePage(ctx, scope, GuideQuery{ChannelID: id, From: in.now, To: in.now.Add(time.Hour)})
		gy, gyerr := b.GuidePage(ctx, scope, GuideQuery{ChannelID: id, From: in.now, To: in.now.Add(time.Hour)})
		same("guide of "+id, gx, gy, gxerr, gyerr)
		ox, oxerr := a.OnNow(ctx, scope, OnNowQuery{ChannelID: id, At: in.now})
		oy, oyerr := b.OnNow(ctx, scope, OnNowQuery{ChannelID: id, At: in.now})
		same("On Now of "+id, ox, oy, oxerr, oyerr)
	}
	for _, id := range in.programs {
		x, xerr := a.VisibleProgram(ctx, scope, id)
		y, yerr := b.VisibleProgram(ctx, scope, id)
		same("program "+id, x, y, xerr, yerr)
	}
	mine := func(cs []VisibleCollection) []VisibleCollection {
		return slices.DeleteFunc(slices.Clone(cs), func(c VisibleCollection) bool { return !slices.Contains(in.collections, c.ID) })
	}
	cx, _, cxerr := a.VisibleCollections(ctx, scope, CollectionQuery{IncludeHidden: true})
	cy, _, cyerr := b.VisibleCollections(ctx, scope, CollectionQuery{IncludeHidden: true})
	same("collections", mine(cx), mine(cy), cxerr, cyerr)
	ours := func(gs []VisibleGroup) []VisibleGroup {
		return slices.DeleteFunc(slices.Clone(gs), func(g VisibleGroup) bool { return !strings.HasPrefix(g.Name, in.token) })
	}
	gx, _, gxerr := a.VisibleGroups(ctx, scope)
	gy, _, gyerr := b.VisibleGroups(ctx, scope)
	same("groups", ours(gx), ours(gy), gxerr, gyerr)
	// And as the channel list counts them, which reads no group index.
	listed, _, _, _, err := b.VisibleChannelPage(ctx, scope, ChannelQuery{Search: in.token}, ListPosition{}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, c := range listed {
		if c.Group != "" {
			counts[c.Group]++
		}
	}
	var want []VisibleGroup
	for group, n := range counts {
		want = append(want, VisibleGroup{Name: group, Channels: n})
	}
	sortGroups(want)
	if !slices.Equal(ours(gx), ours(want)) {
		t.Fatalf("%s: groups %+v, as the channel list counts them %+v", name, ours(gx), ours(want))
	}
}

// TestALineupReadsTheLiveSwitchOnceDB pins that a lineup read asks once
// whether live channels are offered: a switch that turns while a view is
// built caches neither a view nor a base of one mode for the other, so no
// read lists a live channel while live channels are not offered.
func TestALineupReadsTheLiveSwitchOnceDB(t *testing.T) {
	f := newLiveFixture(t, false)
	f.projector.EnableLineupCache()
	live := f.addLive(t, "Switching", "")
	adult := f.addProfile(t, "switch-adult", false)
	lists := func() []string {
		t.Helper()
		listed, _, err := f.projector.VisibleChannels(context.Background(), adult, ChannelQuery{})
		if err != nil {
			t.Fatal(err)
		}
		return f.own(listed, live)
	}
	// Live channels are offered from the second time anything asks: the
	// switch turns on during the first read.
	var asked atomic.Int32
	restore := SetLiveChannelsOffered(func(context.Context) bool { return asked.Add(1) > 1 })
	if got := lists(); len(got) != 0 {
		t.Errorf("the read that found live channels not offered listed %v", got)
	}
	restore()
	// And off again: no read lists the live channel.
	t.Cleanup(SetLiveChannelsOffered(func(context.Context) bool { return false }))
	if got := lists(); len(got) != 0 {
		t.Errorf("with live channels not offered, a read listed %v", got)
	}
}

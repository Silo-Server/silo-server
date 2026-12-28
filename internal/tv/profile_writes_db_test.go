package tv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/database/dbtest"
)

// marks counts the favorite and hidden-collection rows a profile holds.
func (f *projectionFixture) marks(t *testing.T, scope access.Scope) (favorites, hidden int) {
	t.Helper()
	if err := f.pool.QueryRow(context.Background(), `SELECT
		(SELECT count(*) FROM tv_profile_favorites WHERE user_id = $1 AND profile_id = $2),
		(SELECT count(*) FROM tv_profile_hidden_collections WHERE user_id = $1 AND profile_id = $2)`,
		scope.UserID, scope.ProfileID).Scan(&favorites, &hidden); err != nil {
		t.Fatalf("count marks: %v", err)
	}
	return favorites, hidden
}

// revision is a profile's lineup revision.
func (f *projectionFixture) revision(t *testing.T, scope access.Scope) string {
	t.Helper()
	_, revision, err := f.projector.VisibleChannels(context.Background(), scope, ChannelQuery{})
	if err != nil {
		t.Fatalf("lineup revision: %v", err)
	}
	return revision
}

// TestProfileMarksOnlyWhatItSeesDB pins what a profile can learn, and write,
// by marking something by id, against the real store. A channel it may not
// see (its rating above the profile's ceiling, turned off, or outside a
// child's grants) and a collection it is not shown (not visible by default
// and not granted, or holding no channel it sees) answer ErrNotFound exactly
// as an id that never existed does, for the same number of statements, so
// neither the answer nor its cost tells one from the other; and no row is
// written for any of them. A favorite is therefore never a way to a channel:
// one cannot be made for a channel the profile does not already see.
func TestProfileMarksOnlyWhatItSeesDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	rated, off, outside := f.addChannel(t, "Rated", true, ""), f.addChannel(t, "Off", false, ""), f.addChannel(t, "Outside", true, "")
	f.exec(t, `UPDATE tv_channels SET content_rating = 'TV-MA' WHERE id = $1`, rated)
	shown := f.addCollection(t, "shown", f.channelID)
	private := f.addCollection(t, "private", f.channelID)
	f.exec(t, `UPDATE tv_collections SET default_visible = false WHERE id = $1`, private)
	unseen := f.addCollection(t, "unseen", off)
	ungranted := f.addCollection(t, "ungranted", outside)

	adult, limited := f.addProfile(t, "adult", false), f.addProfile(t, "limited", false)
	limited.MaxContentRating = "TV-PG"
	child, bare := f.addProfile(t, "child", true), f.addProfile(t, "bare-child", true)
	f.grant(t, child, shown)
	profiles := map[string]access.Scope{"adult": adult, "limited": limited, "child": child, "bare child": bare}

	config, err := pgxpool.ParseConfig(os.Getenv("SILO_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatalf("parse test database url: %v", err)
	}
	counted := &statements{}
	config.ConnConfig.Tracer = counted
	traced, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(traced.Close)
	projector := NewProjector(NewRepository(traced))
	mark := func(profile, kind, id string) (int64, error) {
		before := counted.n.Load()
		var err error
		if kind == "channel" {
			err = projector.SetFavorite(ctx, profiles[profile], id, true)
		} else {
			err = projector.SetCollectionHidden(ctx, profiles[profile], id, true)
		}
		return counted.n.Load() - before, err
	}

	// The ratings ahead are read once a minute, by whichever read is first.
	if _, err := mark("limited", "channel", "never-existed"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ profile, kind, id string }{
		"a channel rated above the profile's ceiling":         {"limited", "channel", rated},
		"a channel that is turned off":                        {"adult", "channel", off},
		"a channel outside a child's grants":                  {"child", "channel", outside},
		"a channel, for a child with no grant":                {"bare child", "channel", f.channelID},
		"a channel id the database refuses as text":           {"adult", "channel", "bad\x00id"},
		"a collection not visible by default and not granted": {"adult", "collection", private},
		"a collection holding no channel the profile sees":    {"adult", "collection", unseen},
		"a collection a child was not granted":                {"child", "collection", ungranted},
		"a collection, for a child with no grant":             {"bare child", "collection", shown},
		"a collection id the database refuses as text":        {"adult", "collection", "bad\x00id"},
		"a collection id that is a channel's":                 {"adult", "collection", f.channelID},
		"a channel id that is a collection's":                 {"adult", "channel", shown},
	} {
		missing, err := mark(c.profile, c.kind, "never-existed")
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s: an id that never existed = %v; want ErrNotFound", name, err)
		}
		cost, err := mark(c.profile, c.kind, c.id)
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("%s = %v; want ErrNotFound", name, err)
		}
		if cost != missing {
			t.Errorf("%s ran %d statements, an id that never existed %d: the difference tells them apart", name, cost, missing)
		}
	}
	for name, scope := range profiles {
		if favorites, hidden := f.marks(t, scope); favorites != 0 || hidden != 0 {
			t.Errorf("%s holds %d favorites and %d hidden collections after only refused marks; want none", name, favorites, hidden)
		}
	}

	// What each profile does see, it can mark.
	for name, c := range map[string]struct{ profile, kind, id string }{
		"an adult's channel":            {"adult", "channel", f.channelID},
		"a channel rated for all":       {"limited", "channel", f.channelID},
		"a granted child's channel":     {"child", "channel", f.channelID},
		"an adult's collection":         {"adult", "collection", shown},
		"a granted child's collection":  {"child", "collection", shown},
		"an adult's ungrouped channel":  {"adult", "channel", rated},
		"a collection of one's channel": {"adult", "collection", ungranted},
	} {
		if _, err := mark(c.profile, c.kind, c.id); err != nil {
			t.Errorf("%s: mark = %v; want it marked", name, err)
		}
	}
}

// TestOnlyTheProfileItselfWritesItsTVStateDB pins whose state the writes
// are. A scope that names another account's profile, a scope that names no
// profile, and a child profile that sees no channel can neither mark nor
// unmark anything: all four writes answer ErrNotFound, and the favorite and
// the hidden collection of the profile whose id the other account's scope
// borrowed are still there.
func TestOnlyTheProfileItselfWritesItsTVStateDB(t *testing.T) {
	// Its own database: it compares a lineup revision across writes, as the
	// test below does (see there).
	f := newProjectionFixtureOn(t, newScheduleFixtureAt(t, dbtest.Own(t)))
	ctx := context.Background()
	collection := f.addCollection(t, "shown", f.channelID)
	owner, bare := f.addProfile(t, "owner", false), f.addProfile(t, "bare-child", true)
	if err := errors.Join(
		f.projector.SetFavorite(ctx, owner, f.channelID, true),
		f.projector.SetCollectionHidden(ctx, owner, collection, true),
	); err != nil {
		t.Fatalf("the owner's own marks: %v", err)
	}
	before := f.revision(t, owner)

	for name, scope := range map[string]access.Scope{
		"another account naming the profile":  {UserID: f.addAccount(t), ProfileID: owner.ProfileID},
		"the account with no profile":         {UserID: owner.UserID},
		"a profile the account does not have": {UserID: owner.UserID, ProfileID: "no-such-profile"},
		"a child that sees no channel":        bare,
	} {
		for write, err := range map[string]error{
			"favorite":   f.projector.SetFavorite(ctx, scope, f.channelID, true),
			"unfavorite": f.projector.SetFavorite(ctx, scope, f.channelID, false),
			"hide":       f.projector.SetCollectionHidden(ctx, scope, collection, true),
			"show":       f.projector.SetCollectionHidden(ctx, scope, collection, false),
		} {
			if !errors.Is(err, ErrNotFound) {
				t.Errorf("%s: %s = %v; want ErrNotFound", name, write, err)
			}
		}
		if favorites, hidden := f.marks(t, scope); favorites != 0 || hidden != 0 {
			t.Errorf("%s holds %d favorites and %d hidden collections; want none", name, favorites, hidden)
		}
	}
	if favorites, hidden := f.marks(t, owner); favorites != 1 || hidden != 1 || f.revision(t, owner) != before {
		t.Errorf("the owner holds %d favorites and %d hidden collections, revision changed %v; want its one of each, untouched",
			favorites, hidden, f.revision(t, owner) != before)
	}
}

// TestProfileWritesAreIdempotentAndMoveOnlyItsRevisionDB pins the four
// writes for the profile that makes them. Each takes effect once: the
// channel reads as a favorite, the collection leaves the profile's list, and
// the profile's lineup revision changes, so its guide cursors end. Sending a
// write again is no error and changes nothing, the revision included. Taking
// both marks back returns the profile to the revision it started with.
// Unmarking something that was never marked, or that no row has, is no error
// either. Through all of it another profile of the same account keeps its
// own revision and sees none of the marks.
func TestProfileWritesAreIdempotentAndMoveOnlyItsRevisionDB(t *testing.T) {
	// A database of its own (dbtest.Own): a profile's lineup revision covers
	// every channel it sees, so a channel another package's test adds or
	// removes in a shared database moves it between two reads here.
	f := newProjectionFixtureOn(t, newScheduleFixtureAt(t, dbtest.Own(t)))
	ctx := context.Background()
	collection := f.addCollection(t, "shown", f.channelID)
	writer, other := f.addProfile(t, "writer", false), f.addProfile(t, "other", false)
	start, otherStart := f.revision(t, writer), f.revision(t, other)

	state := func(scope access.Scope) (favorite bool, collections []string, revision string) {
		t.Helper()
		channel, err := f.projector.VisibleChannel(ctx, scope, f.channelID)
		if err != nil {
			t.Fatalf("read channel: %v", err)
		}
		shown, revision, err := f.projector.VisibleCollections(ctx, scope, CollectionQuery{})
		if err != nil {
			t.Fatalf("read collections: %v", err)
		}
		for _, c := range shown {
			if c.ID == collection {
				collections = append(collections, c.ID)
			}
		}
		return channel.Favorite, collections, revision
	}
	steps := []struct {
		name  string
		write func() error
		// What the writer reads after the write, and whether its revision is
		// the one it started with.
		favorite, shown, atStart bool
	}{
		{"unfavorite a channel that is no favorite", func() error { return f.projector.SetFavorite(ctx, writer, f.channelID, false) }, false, true, true},
		{"show a collection that is not hidden", func() error { return f.projector.SetCollectionHidden(ctx, writer, collection, false) }, false, true, true},
		{"unfavorite an id no channel has", func() error { return f.projector.SetFavorite(ctx, writer, "never-existed", false) }, false, true, true},
		{"show an id no collection has", func() error { return f.projector.SetCollectionHidden(ctx, writer, "bad\x00id", false) }, false, true, true},
		{"favorite", func() error { return f.projector.SetFavorite(ctx, writer, f.channelID, true) }, true, true, false},
		{"hide", func() error { return f.projector.SetCollectionHidden(ctx, writer, collection, true) }, true, false, false},
		{"unfavorite", func() error { return f.projector.SetFavorite(ctx, writer, f.channelID, false) }, false, false, false},
		{"show", func() error { return f.projector.SetCollectionHidden(ctx, writer, collection, false) }, false, true, true},
	}
	seen := map[string]string{start: "the start"}
	for _, step := range steps {
		var first string
		for attempt, word := range []string{"once", "again"} {
			if err := step.write(); err != nil {
				t.Fatalf("%s, %s: %v", step.name, word, err)
			}
			favorite, collections, revision := state(writer)
			if favorite != step.favorite || (len(collections) == 1) != step.shown || (revision == start) != step.atStart {
				t.Errorf("%s, %s: favorite %v, collection shown %v, revision at its start %v; want %v, %v, %v",
					step.name, word, favorite, len(collections) == 1, revision == start, step.favorite, step.shown, step.atStart)
			}
			if attempt == 0 {
				first = revision
			} else if revision != first {
				t.Errorf("%s again moved the revision from %s to %s; want it left alone", step.name, first, revision)
			}
		}
		if was, ok := seen[first]; ok && !step.atStart {
			t.Errorf("%s left the revision %s, the one after %s; want a revision of its own", step.name, first, was)
		}
		seen[first] = step.name
		if favorite, collections, revision := state(other); favorite || len(collections) != 1 || revision != otherStart {
			t.Errorf("after the writer's %s the other profile reads favorite %v, collection shown %v, revision changed %v; want none of it",
				step.name, favorite, len(collections) == 1, revision != otherStart)
		}
	}
	if favorites, hidden := f.marks(t, writer); favorites != 0 || hidden != 0 {
		t.Errorf("the writer holds %d favorites and %d hidden collections after taking both back; want none", favorites, hidden)
	}
}

// TestProfileTakesBackAMarkOnWhatItLostDB pins what happens to a mark when
// the profile loses the thing it marked: a favorite channel whose rating an
// administrator raised above the profile's ceiling, and a hidden collection
// an administrator stopped showing by default. Neither can be marked again,
// like anything else outside the projection. Both can still be unmarked,
// which removes the row: when the channel and the collection come back they
// are no favorite and not hidden. A mark left in place meanwhile shows
// nowhere and gives nothing: while the collection is offered, hiding it takes
// its other channel out of the profile's list, and once the collection is no
// longer offered that channel is listed again, mark or no mark.
func TestProfileTakesBackAMarkOnWhatItLostDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	kept := f.addChannel(t, "Kept", true, "")
	collection := f.addCollection(t, "shown", f.channelID, kept)
	limited := f.addProfile(t, "limited", false)
	limited.MaxContentRating = "TV-PG"
	if err := errors.Join(
		f.projector.SetFavorite(ctx, limited, f.channelID, true),
		f.projector.SetCollectionHidden(ctx, limited, collection, true),
	); err != nil {
		t.Fatalf("mark: %v", err)
	}
	listed := func() bool {
		t.Helper()
		channel, err := f.projector.VisibleChannel(ctx, limited, kept)
		if err != nil {
			t.Fatalf("read the collection's other channel: %v", err)
		}
		return channel.Listed
	}
	if listed() {
		t.Errorf("the hidden collection's other channel is listed; want it out of the list while the collection is offered and hidden")
	}

	f.exec(t, `UPDATE tv_channels SET content_rating = 'TV-MA' WHERE id = $1`, f.channelID)
	f.exec(t, `UPDATE tv_collections SET default_visible = false WHERE id = $1`, collection)
	if !listed() {
		t.Errorf("the other channel of a collection the profile is no longer offered is unlisted; want it listed: the profile cannot see the collection to show it again")
	}
	if _, err := f.projector.VisibleChannel(ctx, limited, f.channelID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the favorite the profile lost reads %v; want ErrNotFound: a favorite is not a way to a channel", err)
	}
	if favorites, hidden := f.marks(t, limited); favorites != 1 || hidden != 1 {
		t.Fatalf("the profile holds %d favorites and %d hidden collections; want the two it made", favorites, hidden)
	}
	if err := f.projector.SetFavorite(ctx, limited, f.channelID, true); !errors.Is(err, ErrNotFound) {
		t.Errorf("marking the lost channel again = %v; want ErrNotFound", err)
	}
	if err := f.projector.SetCollectionHidden(ctx, limited, collection, true); !errors.Is(err, ErrNotFound) {
		t.Errorf("hiding the lost collection again = %v; want ErrNotFound", err)
	}
	if err := errors.Join(
		f.projector.SetFavorite(ctx, limited, f.channelID, false),
		f.projector.SetCollectionHidden(ctx, limited, collection, false),
	); err != nil {
		t.Errorf("taking the marks back = %v; want both removed", err)
	}
	if favorites, hidden := f.marks(t, limited); favorites != 0 || hidden != 0 {
		t.Errorf("the profile holds %d favorites and %d hidden collections after taking them back; want none", favorites, hidden)
	}

	f.exec(t, `UPDATE tv_channels SET content_rating = '' WHERE id = $1`, f.channelID)
	f.exec(t, `UPDATE tv_collections SET default_visible = true WHERE id = $1`, collection)
	channel, err := f.projector.VisibleChannel(ctx, limited, f.channelID)
	collections, _, listErr := f.projector.VisibleCollections(ctx, limited, CollectionQuery{})
	shown := slices.ContainsFunc(collections, func(c VisibleCollection) bool { return c.ID == collection })
	if err != nil || listErr != nil || channel.Favorite || !shown {
		t.Errorf("once both are back: channel %+v (%v), collection shown %v (%v); want no favorite and the collection shown", channel, err, shown, listErr)
	}
}

// TestConcurrentMarksOfOneThingAllSucceedDB pins that a client sending the
// same mark many times at once, as a double tap or a retry does, gets no
// error from any of them and leaves one row.
func TestConcurrentMarksOfOneThingAllSucceedDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	collection := f.addCollection(t, "shown", f.channelID)
	profile := f.addProfile(t, "adult", false)
	const senders = 24
	errs := make([]error, 2*senders)
	var wg sync.WaitGroup
	for i := range senders {
		wg.Go(func() { errs[2*i] = f.projector.SetFavorite(ctx, profile, f.channelID, true) })
		wg.Go(func() { errs[2*i+1] = f.projector.SetCollectionHidden(ctx, profile, collection, true) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Errorf("concurrent marks: %v; want every one accepted", err)
	}
	if favorites, hidden := f.marks(t, profile); favorites != 1 || hidden != 1 {
		t.Errorf("the profile holds %d favorites and %d hidden collections; want one of each", favorites, hidden)
	}
}

// TestAMarkOnACollectionNoLongerOfferedCountsForNothingDB pins what a hidden
// mark does once the collection it is on stops being offered to the profile:
// nothing. A profile hides a collection it is shown; an administrator then
// stops showing the collection by default, or takes back the grant that
// showed it. The profile cannot see the collection any more, so it could
// never take the mark back. Its channels are therefore listed again, the
// collection is not returned even to a request for hidden collections and
// cannot be hidden again, and a channel an administrator later adds to it
// neither leaves the profile's list nor moves the profile's lineup revision:
// either would tell the profile what joins a collection it is not shown.
// When the collection is offered again the mark, still there, hides it.
func TestAMarkOnACollectionNoLongerOfferedCountsForNothingDB(t *testing.T) {
	for name, withdraw := range map[string]struct {
		granted bool
	}{
		"no longer visible by default": {false},
		"its grant taken back":         {true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newProjectionFixture(t)
			ctx := context.Background()
			added := f.addChannel(t, "Added", true, "")
			collection := f.addCollection(t, "offered", f.channelID)
			profile := f.addProfile(t, "adult", false)
			if withdraw.granted {
				f.exec(t, `UPDATE tv_collections SET default_visible = false WHERE id = $1`, collection)
				f.grant(t, profile, collection)
			}
			offer := func(on bool) {
				t.Helper()
				switch {
				case !withdraw.granted:
					f.exec(t, `UPDATE tv_collections SET default_visible = $2 WHERE id = $1`, collection, on)
				case on:
					f.grant(t, profile, collection)
				default:
					f.grant(t, profile)
				}
			}
			read := func() (listed []string, offered []VisibleCollection, revision string) {
				t.Helper()
				channels, revision, err := f.projector.VisibleChannels(ctx, profile, ChannelQuery{})
				if err != nil {
					t.Fatalf("channels: %v", err)
				}
				collections, _, err := f.projector.VisibleCollections(ctx, profile, CollectionQuery{IncludeHidden: true})
				if err != nil {
					t.Fatalf("collections: %v", err)
				}
				for _, c := range collections {
					if c.ID == collection {
						offered = append(offered, c)
					}
				}
				return f.own(channels, f.channelID, added), offered, revision
			}

			if err := f.projector.SetCollectionHidden(ctx, profile, collection, true); err != nil {
				t.Fatalf("hide: %v", err)
			}
			if listed, offered, _ := read(); len(listed) != 1 || listed[0] != added || len(offered) != 1 || !offered[0].Hidden {
				t.Fatalf("with the collection hidden the profile lists %v and is offered %+v; want only the channel outside it, and the collection marked hidden", listed, offered)
			}

			offer(false)
			listed, offered, before := read()
			if len(listed) != 2 {
				t.Errorf("once the collection is not offered the profile lists %v; want both channels: the mark cannot be taken back", listed)
			}
			if len(offered) != 0 {
				t.Errorf("a request for hidden collections returns %+v; want nothing of a collection the profile is not offered", offered)
			}
			if err := f.projector.SetCollectionHidden(ctx, profile, collection, true); !errors.Is(err, ErrNotFound) {
				t.Errorf("hiding it again = %v; want ErrNotFound", err)
			}

			f.setCollectionChannels(t, collection, f.channelID, added)
			listed, offered, after := read()
			if len(listed) != 2 || len(offered) != 0 || after != before {
				t.Errorf("after a channel joined the collection the profile lists %v, is offered %+v, revision moved %v; want both channels, nothing, and the revision as it was",
					listed, offered, after != before)
			}

			offer(true)
			if listed, offered, _ := read(); len(listed) != 0 || len(offered) != 1 || !offered[0].Hidden {
				t.Errorf("offered again, the profile lists %v and is offered %+v; want the mark it left to hide the collection and its channels", listed, offered)
			}
		})
	}
}

// TestHiddenCollectionsAreListedOnlyWhenAskedDB pins the list a client
// builds "show again" from. Asked plainly, a profile's collections leave out
// the ones it hid. Asked for hidden ones too, they come back in the
// administrator's order, marked, with the channels of them the profile sees;
// a collection it did not hide is not marked. Another profile's mark shows
// nowhere, and a hidden collection whose channels the profile no longer sees
// is not returned at all.
func TestHiddenCollectionsAreListedOnlyWhenAskedDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	rated := f.addChannel(t, "Rated", true, "")
	first, second, empty := f.addCollection(t, "first", f.channelID), f.addCollection(t, "second", f.channelID, rated), f.addCollection(t, "empty", rated)
	f.exec(t, `UPDATE tv_collections SET sort_order = 1 WHERE id = $1`, second)
	f.exec(t, `UPDATE tv_collections SET sort_order = 2 WHERE id = $1`, empty)
	hider, other := f.addProfile(t, "hider", false), f.addProfile(t, "other", false)
	hider.MaxContentRating = "TV-PG"
	for _, id := range []string{second, empty} {
		if err := f.projector.SetCollectionHidden(ctx, hider, id, true); err != nil {
			t.Fatalf("hide: %v", err)
		}
	}
	f.exec(t, `UPDATE tv_channels SET content_rating = 'TV-MA' WHERE id = $1`, rated)

	list := func(scope access.Scope, query CollectionQuery) []string {
		t.Helper()
		collections, _, err := f.projector.VisibleCollections(ctx, scope, query)
		if err != nil {
			t.Fatalf("collections: %v", err)
		}
		var got []string
		for _, c := range collections {
			if slices.Contains([]string{first, second, empty}, c.ID) {
				got = append(got, fmt.Sprintf("%s hidden=%v channels=%v", c.ID, c.Hidden, c.ChannelIDs))
			}
		}
		return got
	}
	shown := fmt.Sprintf("%s hidden=false channels=[%s]", first, f.channelID)
	for name, c := range map[string]struct {
		scope access.Scope
		query CollectionQuery
		want  []string
	}{
		"the hider, asked plainly":           {hider, CollectionQuery{}, []string{shown}},
		"the hider, asked for hidden ones":   {hider, CollectionQuery{IncludeHidden: true}, []string{shown, fmt.Sprintf("%s hidden=true channels=[%s]", second, f.channelID)}},
		"another profile, asked for hidden ": {other, CollectionQuery{IncludeHidden: true}, []string{shown, fmt.Sprintf("%s hidden=false channels=[%s %s]", second, f.channelID, rated), fmt.Sprintf("%s hidden=false channels=[%s]", empty, rated)}},
	} {
		if got := list(c.scope, c.query); !slices.Equal(got, c.want) {
			t.Errorf("%s: collections = %v; want %v", name, got, c.want)
		}
	}
}

// TestAMarkOnSomethingDeletedMeanwhileIsNotFoundDB pins the answer to a mark
// whose channel, collection or profile was deleted between the read of the
// profile's projection and the write of the row. The projection still held
// it, the database refuses the row, and the profile is told what it would be
// told a moment later: not found. It is not a server failure.
func TestAMarkOnSomethingDeletedMeanwhileIsNotFoundDB(t *testing.T) {
	for name, c := range map[string]struct {
		hide          bool
		table, column string
	}{
		"a favorite on a channel deleted meanwhile":       {false, "tv_channels", "channel"},
		"a hidden mark on a collection deleted meanwhile": {true, "tv_collections", "collection"},
		"a favorite by a profile deleted meanwhile":       {false, "user_profiles", "profile"},
		"a hidden mark by a profile deleted meanwhile":    {true, "user_profiles", "profile"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newProjectionFixture(t)
			ctx := context.Background()
			channel := f.addChannel(t, "Doomed", true, "")
			collection := f.addCollection(t, "doomed", channel)
			profile := f.addProfile(t, "adult", false)

			config, err := pgxpool.ParseConfig(os.Getenv("SILO_TEST_DATABASE_URL"))
			if err != nil {
				t.Fatalf("parse test database url: %v", err)
			}
			// The channel list is the projection's last read.
			doomed := map[string]string{"channel": channel, "collection": collection, "profile": profile.ProfileID}[c.column]
			between := &afterQuery{match: "FROM tv_channels", do: func() { f.exec(t, `DELETE FROM `+c.table+` WHERE id = $1`, doomed) }}
			config.ConnConfig.Tracer = between
			traced, err := pgxpool.NewWithConfig(ctx, config)
			if err != nil {
				t.Fatalf("connect test database: %v", err)
			}
			t.Cleanup(traced.Close)
			projector := NewProjector(NewRepository(traced))
			if c.hide {
				err = projector.SetCollectionHidden(ctx, profile, collection, true)
			} else {
				err = projector.SetFavorite(ctx, profile, channel, true)
			}
			if !between.done {
				t.Fatal("the delete did not run between the projection's read and the write")
			}
			if !errors.Is(err, ErrNotFound) {
				t.Errorf("the mark = %v; want ErrNotFound", err)
			}
			if favorites, hidden := f.marks(t, profile); favorites != 0 || hidden != 0 {
				t.Errorf("the profile holds %d favorites and %d hidden collections; want none", favorites, hidden)
			}
		})
	}
}

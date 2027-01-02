package tv

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
)

// TestACollectionFollowsASourceGroupDB pins a collection that follows a
// group of a live source: its channels are the source's switched-on, present
// channels of that group, at every read (an adult's lineup, a child it is
// granted to, live access), in number order; a channel switched on or off, or
// moved out of the group, comes and goes with no write to the collection; and
// made an ordinary collection it keeps the
// channels it had and follows nothing.
func TestACollectionFollowsASourceGroupDB(t *testing.T) {
	f := newLiveFixture(t, true)
	ctx := context.Background()
	group := f.prefix + "News"
	add := func(name, number string, enabled bool, grp string) string {
		t.Helper()
		id := f.addLive(t, name, "")
		f.exec(t, `UPDATE tv_channels SET number = $2, enabled = $3, source_group = $4 WHERE id = $1`, id, number, enabled, grp)
		return id
	}
	two, one := add("News Two", "2", true, group), add("News One", "1", true, group)
	off := add("News Off", "3", false, group)
	other := add("Sports", "4", true, f.prefix+"Sports")
	collection, err := f.repo.CreateCollection(ctx, Collection{Name: f.prefix + "following", DefaultVisible: true,
		Groups: []CollectionGroup{{SourceID: f.sourceID, Group: group}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_collections WHERE id = $1`, collection.ID)
	})
	adult := f.addProfile(t, "adult", false)
	child := f.addProfile(t, "child", true)
	f.grant(t, child, collection.ID)
	f.exec(t, `INSERT INTO tv_collection_allowed (collection_id, channel_id, source_group) SELECT $1, id, source_group FROM tv_channels WHERE id = ANY ($2)`,
		collection.ID, []string{one, two, off})
	members := func() []string {
		t.Helper()
		collections, _, err := f.projector.VisibleCollections(ctx, adult, CollectionQuery{})
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range collections {
			if c.ID == collection.ID {
				return c.ChannelIDs
			}
		}
		return nil
	}
	if got, want := members(), []string{one, two}; !slices.Equal(got, want) {
		t.Fatalf("the following collection holds %v, want the group's channels that are on, in number order %v", got, want)
	}
	seen, _, err := f.projector.VisibleChannels(ctx, child, ChannelQuery{})
	if got, want := f.own(seen, one, two, off, other), slices.Sorted(slices.Values([]string{one, two})); err != nil || !slices.Equal(got, want) {
		t.Errorf("the child granted it sees %v, %v; want %v", got, err, want)
	}
	if _, err := f.access(child, one); err != nil {
		t.Errorf("the child's live access to a channel of the group: %v", err)
	}
	if _, err := f.access(child, other); err == nil {
		t.Error("the child reaches a channel of another group")
	}

	// The source switches a channel on and moves one out of the group.
	f.exec(t, `UPDATE tv_channels SET enabled = true WHERE id = $1`, off)
	f.exec(t, `UPDATE tv_channels SET source_group = $2 WHERE id = $1`, two, f.prefix+"Sports")
	if got, want := members(), []string{one, off}; !slices.Equal(got, want) {
		t.Errorf("after the source's changes it holds %v, want %v", got, want)
	}

	// Made an ordinary collection, it keeps what it held and follows nothing.
	ordinary, err := f.repo.UnfollowCollection(ctx, collection.ID, collection.Revision)
	if err != nil || ordinary.Follows() || ordinary.Revision == collection.Revision {
		t.Fatalf("unfollow: %+v, %v", ordinary, err)
	}
	f.exec(t, `UPDATE tv_channels SET enabled = false WHERE id = $1`, off)
	f.exec(t, `UPDATE tv_channels SET source_group = $2 WHERE id = $1`, two, group)
	if got, want := members(), []string{one}; !slices.Equal(got, want) {
		t.Errorf("the ordinary collection holds %v, want what it held that is on, %v", got, want)
	}
	if _, err := f.repo.ReplaceCollectionChannels(ctx, collection.ID, ordinary.Revision, []string{other, one}); err != nil {
		t.Errorf("replacing the ordinary collection's channels: %v", err)
	}
}

// TestAFollowedGroupThatVanishesLeavesAnEmptyCollectionDB pins what is left
// when the source no longer lists a followed group: the collection is kept,
// empty, not shown to viewers, and the admin read says the group is
// missing; listed again, the group fills it again. A copy of a group holds
// the group's switched-on channels of the moment and no later ones.
func TestAFollowedGroupThatVanishesLeavesAnEmptyCollectionDB(t *testing.T) {
	f := newLiveFixture(t, true)
	ctx := context.Background()
	group := f.prefix + "Kids"
	add := func(name, number string, enabled bool) string {
		t.Helper()
		id := f.addLive(t, name, "")
		f.exec(t, `UPDATE tv_channels SET number = $2, enabled = $3, source_group = $4 WHERE id = $1`, id, number, enabled, group)
		return id
	}
	one, two, off := add("Kids One", "1", true), add("Kids Two", "2", true), add("Kids Off", "3", false)
	following, err := f.repo.CreateCollection(ctx, Collection{Name: f.prefix + "following", DefaultVisible: true,
		Groups: []CollectionGroup{{SourceID: f.sourceID, Group: group}}})
	if err != nil {
		t.Fatal(err)
	}
	copied, err := f.repo.CreateCollectionFromGroupWithinLimit(ctx, Collection{Name: f.prefix + "copy", ChannelOrder: ChannelOrderNumber, DefaultVisible: true},
		f.sourceID, group)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_collections WHERE id = ANY($1)`, []string{following.ID, copied.ID})
	})
	adult := f.addProfile(t, "adult", false)
	shown := func() map[string][]string {
		t.Helper()
		collections, _, err := f.projector.VisibleCollections(ctx, adult, CollectionQuery{})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string][]string{}
		for _, c := range collections {
			out[c.ID] = c.ChannelIDs
		}
		return out
	}
	state := func() (string, []string) {
		t.Helper()
		got, err := f.repo.GetAdminCollection(ctx, following.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.SyncedGroups[0].State, got.ChannelIDs
	}
	if got := shown(); !slices.Equal(got[copied.ID], []string{one, two}) || !slices.Equal(got[following.ID], []string{one, two}) {
		t.Fatalf("before: shown %v, want both holding %v", got, []string{one, two})
	}
	if s, _ := state(); s != FollowFollowing {
		t.Errorf("state %q, want %q", s, FollowFollowing)
	}

	// The source renames the group: every channel leaves it.
	f.exec(t, `UPDATE tv_channels SET source_group = $2 WHERE id = ANY($1)`, []string{one, two, off}, f.prefix+"Children")
	if got := shown(); got[following.ID] != nil || !slices.Equal(got[copied.ID], []string{one, two}) {
		t.Errorf("after the group vanished: shown %v; want the copy only", got)
	}
	if s, ids := state(); s != FollowGroupMissing || len(ids) != 0 {
		t.Errorf("after the group vanished the admin reads %q holding %v; want %q, empty", s, ids, FollowGroupMissing)
	}

	// Listed again, with a channel switched on since, it fills again; the
	// copy does not take the new one.
	f.exec(t, `UPDATE tv_channels SET source_group = $2, enabled = true WHERE id = ANY($1)`, []string{one, two, off}, group)
	if got := shown(); !slices.Equal(got[following.ID], []string{one, two, off}) || !slices.Equal(got[copied.ID], []string{one, two}) {
		t.Errorf("after the group came back: shown %v", got)
	}
	if s, _ := state(); s != FollowFollowing {
		t.Errorf("state %q after the group came back, want %q", s, FollowFollowing)
	}
}

// TestNoCollectionOutgrowsItsEditorDB pins what a copy or an unlink may
// make: an ordinary collection holds at most MaxCollectionChannels, as many
// as a replacement of its list takes, so a group larger than that is
// linked, not copied, and stays linked.
func TestNoCollectionOutgrowsItsEditorDB(t *testing.T) {
	f := newLiveFixture(t, true)
	ctx := context.Background()
	first := f.addLive(t, "Wide 0", "")
	f.exec(t, `UPDATE tv_channels SET source_group = 'Wide' WHERE id = $1`, first)
	f.exec(t, `CREATE TEMP TABLE wide AS SELECT c.* FROM tv_channels c, generate_series(1, $2) WHERE c.id = $1`, first, MaxCollectionChannels)
	f.exec(t, `UPDATE wide SET id = id || '-' || ctid::text, source_channel_id = source_channel_id || '-' || ctid::text`)
	f.exec(t, `INSERT INTO tv_channels SELECT * FROM wide`)
	f.exec(t, `DROP TABLE wide`)

	_, err := f.repo.CreateCollectionFromGroupWithinLimit(ctx, Collection{Name: "Wide copy", ChannelOrder: ChannelOrderNumber}, f.sourceID, "Wide")
	if refused, ok := errors.AsType[*FieldError](err); !ok || refused.Field != "from_group" {
		t.Errorf("a copy of %d channels: %v; want refused at from_group", MaxCollectionChannels+1, err)
	}
	linked, err := f.repo.CreateCollectionWithinLimit(ctx, Collection{Name: "Wide", ChannelOrder: ChannelOrderNumber,
		Groups: []CollectionGroup{{SourceID: f.sourceID, Group: "Wide"}}})
	if err != nil {
		t.Fatalf("a link to the group: %v", err)
	}
	if _, err := f.repo.UnfollowCollection(ctx, linked.ID, linked.Revision); !errors.Is(err, ErrLinkedGroupTooLarge) {
		t.Errorf("unlinking %d channels: %v; want ErrLinkedGroupTooLarge", MaxCollectionChannels+1, err)
	}
}

// TestACollectionOfItsOwnStartsInTheOrderViewersSawDB pins the order a
// copy or an unlinked collection stores: the one viewers see in its own
// channel order (number as lineup order reads numbers, or name), so a
// switch to manual order starts from it.
func TestACollectionOfItsOwnStartsInTheOrderViewersSawDB(t *testing.T) {
	f := newLiveFixture(t, true)
	ctx := context.Background()
	group := f.prefix + "Order"
	add := func(name, number string) string {
		t.Helper()
		id := f.addLive(t, name, "")
		f.exec(t, `UPDATE tv_channels SET number = $2, source_group = $3 WHERE id = $1`, id, number, group)
		return id
	}
	ten, two, nine := add("Alpha", "10"), add("Zulu", "2"), add("Mike", "9")
	stored := func(id string) []string {
		t.Helper()
		rows, err := f.pool.Query(ctx, `SELECT channel_id FROM tv_collection_channels WHERE collection_id = $1 ORDER BY position`, id)
		if err != nil {
			t.Fatal(err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return ids
	}
	for _, tc := range []struct {
		order ChannelOrder
		want  []string
	}{
		{ChannelOrderNumber, []string{two, nine, ten}},
		{ChannelOrderName, []string{ten, nine, two}},
	} {
		copied, err := f.repo.CreateCollectionFromGroupWithinLimit(ctx, Collection{Name: f.prefix + "copy " + string(tc.order), ChannelOrder: tc.order}, f.sourceID, group)
		if err != nil {
			t.Fatal(err)
		}
		if got := stored(copied.ID); !slices.Equal(got, tc.want) {
			t.Errorf("a copy in %s order stores %v, want %v", tc.order, got, tc.want)
		}
		linked, err := f.repo.CreateCollectionWithinLimit(ctx, Collection{Name: f.prefix + "link " + string(tc.order), ChannelOrder: tc.order,
			Groups: []CollectionGroup{{SourceID: f.sourceID, Group: group}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.repo.UnfollowCollection(ctx, linked.ID, linked.Revision); err != nil {
			t.Fatal(err)
		}
		if got := stored(linked.ID); !slices.Equal(got, tc.want) {
			t.Errorf("unlinked in %s order it stores %v, want %v", tc.order, got, tc.want)
		}
	}
}

// TestAStaleCollectionUpdateIsStaleDB pins what an update of a collection
// that has moved on answers: a stale revision, not "not found", whether or
// not it asks for an order a linked collection refuses.
func TestAStaleCollectionUpdateIsStaleDB(t *testing.T) {
	f := newLiveFixture(t, true)
	ctx := context.Background()
	collection, err := f.repo.CreateCollection(ctx, Collection{Name: f.prefix + "moved on", ChannelOrder: ChannelOrderNumber})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_collections WHERE id = $1`, collection.ID)
	})
	stale := collection
	stale.Revision--
	stale.Name += " again"
	if _, err := f.repo.UpdateCollection(ctx, stale); !errors.Is(err, ErrStaleRevision) {
		t.Errorf("an update at an old revision: %v, want ErrStaleRevision", err)
	}
}

// TestACopyOrUnlinkWaitsForADeleteOfItsChannelsDB pins the locks a copy of
// a group and an unlink take: the source, then the group's channels in id
// order, as every writer of a source's channels takes them. A delete of one
// of those channels in flight is waited for, and the collection holds the
// channels left, not a refusal from a foreign key.
func TestACopyOrUnlinkWaitsForADeleteOfItsChannelsDB(t *testing.T) {
	f := newLiveFixture(t, true)
	ctx := context.Background()
	group := f.prefix + "Doomed"
	var ids []string
	for _, name := range []string{"Kept One", "Kept Two", "Kept Three"} {
		id := f.addLive(t, name, "")
		f.exec(t, `UPDATE tv_channels SET source_group = $2 WHERE id = $1`, id, group)
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, write := range []struct {
		name string
		run  func() (string, error)
	}{
		{"unlink", func() (string, error) {
			linked, err := f.repo.CreateCollectionWithinLimit(ctx, Collection{Name: f.prefix + "unlinked", ChannelOrder: ChannelOrderNumber,
				Groups: []CollectionGroup{{SourceID: f.sourceID, Group: group}}})
			if err != nil {
				return "", err
			}
			_, err = f.repo.UnfollowCollection(ctx, linked.ID, linked.Revision)
			return linked.ID, err
		}},
		{"copy", func() (string, error) {
			copied, err := f.repo.CreateCollectionFromGroupWithinLimit(ctx, Collection{Name: f.prefix + "copied", ChannelOrder: ChannelOrderNumber},
				f.sourceID, group)
			return copied.ID, err
		}},
	} {
		t.Run(write.name, func(t *testing.T) {
			doomed := f.addLive(t, "Doomed "+write.name, "")
			f.exec(t, `UPDATE tv_channels SET source_group = $2 WHERE id = $1`, doomed, group)
			tx, err := f.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			if _, err := tx.Exec(ctx, `DELETE FROM tv_channels WHERE id = $1`, doomed); err != nil {
				t.Fatal(err)
			}
			type outcome struct {
				id  string
				err error
			}
			done := make(chan outcome, 1)
			go func() {
				id, err := write.run()
				done <- outcome{id, err}
			}()
			eventually(t, "the write waits on the delete", func() bool {
				var waiting int
				_ = f.pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE NOT granted`).Scan(&waiting)
				return waiting > 0
			})
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			got := <-done
			if got.err != nil {
				t.Fatalf("the %s once the delete committed: %v", write.name, got.err)
			}
			rows, err := f.pool.Query(ctx, `SELECT channel_id FROM tv_collection_channels WHERE collection_id = $1 ORDER BY channel_id`, got.id)
			if err != nil {
				t.Fatal(err)
			}
			held, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(held, ids) {
				t.Errorf("the %s holds %v, want the group's channels left %v", write.name, held, ids)
			}
		})
	}
}

// TestAnAdminReadCountsALinkedCollectionDB pins what an administrator's
// read of a linked collection carries: the count of its channels and none
// of their ids, which a large group would make megabytes of (they are read
// a page at a time from the source's channels); an ordinary collection's
// read lists its ids and counts them alike.
func TestAnAdminReadCountsALinkedCollectionDB(t *testing.T) {
	f := newLiveFixture(t, true)
	ctx := context.Background()
	group := f.prefix + "Counted"
	for _, name := range []string{"One", "Two", "Three"} {
		id := f.addLive(t, name, "")
		f.exec(t, `UPDATE tv_channels SET source_group = $2 WHERE id = $1`, id, group)
	}
	linked, err := f.repo.CreateCollectionWithinLimit(ctx, Collection{Name: f.prefix + "counted", ChannelOrder: ChannelOrderNumber,
		Groups: []CollectionGroup{{SourceID: f.sourceID, Group: group}}})
	if err != nil {
		t.Fatal(err)
	}
	read, err := f.repo.GetAdminCollection(ctx, linked.ID)
	if err != nil || len(read.ChannelIDs) != 0 || read.ChannelCount != 3 {
		t.Errorf("a linked collection reads %d ids, count %d, %v; want no ids and 3", len(read.ChannelIDs), read.ChannelCount, err)
	}
	copied, err := f.repo.CreateCollectionFromGroupWithinLimit(ctx, Collection{Name: f.prefix + "counted copy", ChannelOrder: ChannelOrderNumber}, f.sourceID, group)
	if err != nil {
		t.Fatal(err)
	}
	if read, err = f.repo.GetAdminCollection(ctx, copied.ID); err != nil || len(read.ChannelIDs) != 3 || read.ChannelCount != 3 {
		t.Errorf("a copy reads %d ids, count %d, %v; want 3 and 3", len(read.ChannelIDs), read.ChannelCount, err)
	}
	listed, err := f.repo.ListAdminCollectionsPage(ctx, nil, MaxCollections, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range listed {
		if c.ID == linked.ID && (len(c.ChannelIDs) != 0 || c.ChannelCount != 3) {
			t.Errorf("the admin list reads the linked collection with %d ids, count %d", len(c.ChannelIDs), c.ChannelCount)
		}
		if c.ID == copied.ID && len(c.ChannelIDs) != 3 {
			t.Errorf("the default list lost the collection's members: %+v", c)
		}
	}
	cards, err := f.repo.ListAdminCollectionsPage(ctx, nil, MaxCollections, true)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(cards, func(c AdminCollection) bool { return c.ID == copied.ID })
	if i < 0 || len(cards[i].ChannelIDs) != 0 ||
		cards[i].ChannelCount != 3 {
		t.Error("the summary must keep the count and omit the channels")
	}
}

// TestAFullCollectionTakesNoMoreChannelsDB pins MaxCollectionChannels on the
// channel's own write of its collections: a collection that holds as many
// as a replacement of its list takes is not joined, so it stays editable.
func TestAFullCollectionTakesNoMoreChannelsDB(t *testing.T) {
	f := newLiveFixture(t, true)
	ctx := context.Background()
	first := f.addLive(t, "Full 0", "")
	f.exec(t, `CREATE TEMP TABLE full_set AS SELECT c.* FROM tv_channels c, generate_series(1, $2) WHERE c.id = $1`, first, MaxCollectionChannels)
	f.exec(t, `UPDATE full_set SET id = id || '-' || ctid::text, source_channel_id = source_channel_id || '-' || ctid::text`)
	f.exec(t, `INSERT INTO tv_channels SELECT * FROM full_set`)
	f.exec(t, `DROP TABLE full_set`)
	full, err := f.repo.CreateCollectionWithinLimit(ctx, Collection{Name: f.prefix + "full", ChannelOrder: ChannelOrderNumber})
	if err != nil {
		t.Fatal(err)
	}
	f.exec(t, `INSERT INTO tv_collection_channels (collection_id, channel_id, position)
		SELECT $1, id, (row_number() OVER (ORDER BY id) - 1)::int FROM tv_channels WHERE starts_with(id, $2 || '-')`, full.ID, first)
	extra := f.addLive(t, "Full extra", "")
	_, err = f.repo.SetChannelCollections(ctx, extra, []string{full.ID})
	if refused, ok := errors.AsType[*FieldError](err); !ok || refused.Field != "collection_ids" {
		t.Errorf("joining a collection of %d channels: %v; want refused at collection_ids", MaxCollectionChannels, err)
	}
}

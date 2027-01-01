package tv

import (
	"context"
	"errors"
	"slices"
	"testing"
)

// A collection holds its own channels in the order given, then its groups'
// by number, each once and none that is left out; ending the sync keeps
// exactly what viewers saw.
func TestCollectionHoldsItsOwnChannelsAndGroupsDB(t *testing.T) {
	f := newLiveFixture(t, true)
	ctx := context.Background()
	sport, uk := f.prefix+"Sport", f.prefix+"UK Sport"
	add := func(name, number, group string) string {
		t.Helper()
		id := f.addLive(t, name, "")
		f.exec(t, `UPDATE tv_channels SET number = $2, source_group = $3 WHERE id = $1`, id, number, group)
		return id
	}
	nine, two := add("Nine", "9", sport), add("Two", "2", sport)
	five, poker, off := add("Five", "5", uk), add("Poker", "6", uk), add("Off", "1", uk)
	classic := add("Classic", "901", "")
	f.exec(t, `UPDATE tv_channels SET enabled = false WHERE id = $1`, off)
	collection, err := f.repo.CreateCollectionWithinLimit(ctx, Collection{Name: "Sports", DefaultVisible: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_collections WHERE id = $1`, collection.ID)
	})
	// Nine is the collection's own and in a group it syncs.
	contents := CollectionContents{ChannelIDs: []string{classic, nine}, LeftOut: []string{poker},
		Groups: []CollectionGroup{{f.sourceID, sport}, {f.sourceID, uk}}}
	collection, err = f.repo.ReplaceCollectionContents(ctx, collection.ID, collection.Revision, contents)
	if err != nil {
		t.Fatal(err)
	}
	viewer := f.addProfile(t, "adult", false)
	shown := func() []string {
		t.Helper()
		collections, _, err := f.projector.VisibleCollections(ctx, viewer, CollectionQuery{})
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
	want := []string{classic, nine, two, five}
	if got := shown(); !slices.Equal(got, want) {
		t.Fatalf("viewers see %v, want %v", got, want)
	}
	read, err := f.repo.GetAdminCollection(ctx, collection.ID)
	if err != nil {
		t.Fatal(err)
	}
	if read.ChannelCount != 4 || !slices.Equal(read.LeftOut, []string{poker}) || len(read.SyncedGroups) != 2 ||
		read.SyncedGroups[0].Channels != 1 || read.SyncedGroups[1].Channels != 1 || read.SyncedGroups[1].LeftOut != 1 {
		t.Errorf("the admin reads %+v", read)
	}

	// The source adds a channel to a group: it joins by itself.
	four := add("Four", "4", uk)
	want = []string{classic, nine, two, four, five}
	if got := shown(); !slices.Equal(got, want) {
		t.Errorf("after the source added one viewers see %v, want %v", got, want)
	}

	for field, bad := range map[string]CollectionContents{
		"channel_ids":         {ChannelIDs: []string{"none"}},
		"groups[1]":           {Groups: []CollectionGroup{{f.sourceID, uk}, {f.sourceID, uk}}},
		"groups[0].source_id": {Groups: []CollectionGroup{{"none", uk}}},
		"groups[0].group":     {Groups: []CollectionGroup{{f.sourceID, uk + " HD"}}},
	} {
		_, err := f.repo.ReplaceCollectionContents(ctx, collection.ID, collection.Revision, bad)
		if refused, ok := errors.AsType[*FieldError](err); !ok || refused.Field != field {
			t.Errorf("%s: %v", field, err)
		}
	}
	if got := shown(); !slices.Equal(got, want) {
		t.Errorf("a refused write changed what viewers see to %v", got)
	}

	if collection, err = f.repo.UnfollowCollection(ctx, collection.ID, collection.Revision); err != nil || collection.Follows() {
		t.Fatalf("ending the sync: %+v, %v", collection, err)
	}
	add("Three", "3", uk)
	if got := shown(); !slices.Equal(got, want) {
		t.Errorf("after the sync ended viewers see %v, want %v", got, want)
	}
}

// What is left out is part of what the collection's revision covers, and
// ends when the channel is added from its own side.
func TestCollectionLeavesChannelsOutDB(t *testing.T) {
	f := newLiveFixture(t, true)
	ctx := context.Background()
	group := f.prefix + "Sport"
	add := func(name string) string {
		id := f.addLive(t, name, "")
		f.exec(t, `UPDATE tv_channels SET source_group = $2 WHERE id = $1`, id, group)
		return id
	}
	poker, gone := add("Poker"), add("Gone")
	collection, err := f.repo.CreateCollectionWithinLimit(ctx, Collection{Name: "Sports", DefaultVisible: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_collections WHERE id = $1`, collection.ID)
	})
	collection, err = f.repo.ReplaceCollectionContents(ctx, collection.ID, collection.Revision,
		CollectionContents{Groups: []CollectionGroup{{f.sourceID, group}}, LeftOut: []string{poker, gone}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.repo.DeleteChannel(ctx, gone, 1); err != nil {
		t.Fatal(err)
	}
	read, err := f.repo.GetAdminCollection(ctx, collection.ID)
	if err != nil || read.Revision == collection.Revision {
		t.Errorf("deleting a channel left out kept the revision %d, %v", collection.Revision, err)
	}
	if _, err := f.repo.SetChannelCollections(ctx, poker, []string{collection.ID}); err != nil {
		t.Fatal(err)
	}
	if read, err = f.repo.GetAdminCollection(ctx, collection.ID); err != nil || len(read.LeftOut) != 0 || !slices.Contains(read.ChannelIDs, poker) {
		t.Errorf("a channel added back reads %+v, %v", read, err)
	}
}

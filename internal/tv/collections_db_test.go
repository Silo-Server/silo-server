package tv

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database/dbtest"
)

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// ownPool is a pool on a database of the test's own (dbtest.Own), for a
// test whose assertions count rows of the whole database.
func ownPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), dbtest.Own(t))
	if err != nil {
		t.Fatalf("connect own database: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// TestReplacingACollectionsChannelsDB pins what the admin channel-list write
// builds on: a replacement stores the list in order at positions 0 to n-1
// however the list changed, and one that cannot be stored whole (a channel
// that does not exist, a revision someone else replaced) leaves the list and
// the revision as they were. It runs on the pool, where the store opens its
// own transaction.
func TestReplacingACollectionsChannelsDB(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	repo := NewRepository(pool)

	collection, err := repo.CreateCollection(ctx, Collection{Name: "Evening", DefaultVisible: true})
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tv_collections WHERE id = $1`, collection.ID)
	})
	var a, b, c string
	for _, id := range []*string{&a, &b, &c} {
		channel, err := repo.CreateChannel(ctx, Channel{SourceID: ScheduledSourceID, Name: "Channel", Enabled: true, Present: true})
		if err != nil {
			t.Fatalf("create channel: %v", err)
		}
		*id = channel.ID
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tv_channels WHERE id = $1`, channel.ID) })
	}
	stored := func() []CollectionChannel {
		t.Helper()
		got, err := repo.ListCollectionChannels(ctx, []string{collection.ID})
		if err != nil {
			t.Fatalf("list collection channels: %v", err)
		}
		return got
	}
	want := func(ids ...string) []CollectionChannel {
		out := make([]CollectionChannel, len(ids))
		for i, id := range ids {
			out[i] = CollectionChannel{CollectionID: collection.ID, ChannelID: id, Position: i}
		}
		return out
	}

	first, err := repo.ReplaceCollectionChannels(ctx, collection.ID, collection.Revision, []string{a, b, c})
	if err != nil {
		t.Fatalf("first replacement: %v", err)
	}
	if got := stored(); !slices.Equal(got, want(a, b, c)) {
		t.Fatalf("after the first replacement = %+v, want a, b, c at 0, 1, 2", got)
	}
	// Drops one channel and swaps the other two, which reuses both positions.
	second, err := repo.ReplaceCollectionChannels(ctx, collection.ID, first.Revision, []string{c, a})
	if err != nil {
		t.Fatalf("second replacement: %v", err)
	}
	if got := stored(); !slices.Equal(got, want(c, a)) {
		t.Fatalf("after the second replacement = %+v, want c, a at 0, 1", got)
	}

	unchanged := func(after string) {
		t.Helper()
		if got := stored(); !slices.Equal(got, want(c, a)) {
			t.Fatalf("list after %s = %+v, want it unchanged (c, a)", after, got)
		}
		if got, err := repo.GetCollection(ctx, collection.ID); err != nil || got.Revision != second.Revision {
			t.Fatalf("collection after %s = %+v, %v; want revision %d", after, got, err, second.Revision)
		}
	}
	if _, err := repo.ReplaceCollectionChannels(ctx, collection.ID, second.Revision, []string{b, a, b + "-missing"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("replacement naming a missing channel: got %v, want ErrInvalidInput", err)
	}
	unchanged("a replacement naming a missing channel")
	if _, err := repo.ReplaceCollectionChannels(ctx, collection.ID, first.Revision, []string{b}); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("replacement with a replaced revision: got %v, want ErrStaleRevision", err)
	}
	unchanged("a replacement with a replaced revision")
}

// TestListingWithoutIDsListsNothingDB pins the reads the access rules will
// feed with a profile's granted ids: a profile with no grants passes on an
// empty set, and that must list nothing rather than everything.
func TestListingWithoutIDsListsNothingDB(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	repo := NewRepository(pool)

	collection, err := repo.CreateCollection(ctx, Collection{Name: "Evening", DefaultVisible: true})
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tv_collections WHERE id = $1`, collection.ID)
	})
	channel, err := repo.CreateChannel(ctx, Channel{SourceID: ScheduledSourceID, Name: "Channel", Enabled: true, Present: true})
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tv_channels WHERE id = $1`, channel.ID) })
	if _, err := repo.ReplaceCollectionChannels(ctx, collection.ID, collection.Revision, []string{channel.ID}); err != nil {
		t.Fatalf("fill collection: %v", err)
	}
	start := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	if _, err := repo.CreateProgram(ctx, Program{ChannelID: channel.ID, StartAt: start, EndAt: start.Add(time.Hour), Origin: ProgramOriginXMLTV}); err != nil {
		t.Fatalf("create slot: %v", err)
	}

	var noIDs []string
	collections, err := repo.ListCollections(ctx, CollectionFilter{IDs: noIDs})
	if err != nil || len(collections) != 0 {
		t.Fatalf("collections for no ids = %+v, %v; want none", collections, err)
	}
	members, err := repo.ListCollectionChannels(ctx, noIDs)
	if err != nil || len(members) != 0 {
		t.Fatalf("collection channels for no ids = %+v, %v; want none", members, err)
	}
	channels, err := repo.ListChannels(ctx, ChannelFilter{IDs: noIDs})
	if err != nil || len(channels) != 0 {
		t.Fatalf("channels for no ids = %+v, %v; want none", channels, err)
	}
	slots, err := repo.ListPrograms(ctx, ProgramFilter{ChannelIDs: noIDs})
	if err != nil || len(slots) != 0 {
		t.Fatalf("slots for no ids = %+v, %v; want none", slots, err)
	}

	all, err := repo.ListCollections(ctx, CollectionFilter{All: true})
	if err != nil || !slices.ContainsFunc(all, func(c Collection) bool { return c.ID == collection.ID }) {
		t.Fatalf("every collection = %+v, %v; want it to include %s", all, err, collection.ID)
	}
	allMembers, err := repo.ListAllCollectionChannels(ctx)
	if err != nil || !slices.ContainsFunc(allMembers, func(m CollectionChannel) bool { return m.ChannelID == channel.ID }) {
		t.Fatalf("every collection's channels = %+v, %v; want them to include %s", allMembers, err, channel.ID)
	}
	allChannels, err := repo.ListChannels(ctx, ChannelFilter{All: true})
	if err != nil || !slices.ContainsFunc(allChannels, func(c Channel) bool { return c.ID == channel.ID }) {
		t.Fatalf("every channel = %+v, %v; want it to include %s", allChannels, err, channel.ID)
	}
	allSlots, err := repo.ListPrograms(ctx, ProgramFilter{AllChannels: true})
	if err != nil || !slices.ContainsFunc(allSlots, func(p Program) bool { return p.ChannelID == channel.ID }) {
		t.Fatalf("every slot = %+v, %v; want one of %s", allSlots, err, channel.ID)
	}
}

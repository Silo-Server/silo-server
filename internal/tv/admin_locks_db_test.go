package tv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestScheduledChannelLimitHoldsUnderConcurrentCreatesDB pins the ceiling
// under load: with three places left, two dozen creations at once store three
// channels and the rest answer the limit. A creation that counted before it
// held the source would count the channels of the moment it began to wait,
// and store more.
func TestScheduledChannelLimitHoldsUnderConcurrentCreatesDB(t *testing.T) {
	// The limit counts every scheduled channel of the database, which tests
	// of other packages create meanwhile: in a database of its own, the
	// count is the test's.
	pool := ownPool(t)
	ctx := context.Background()
	repo := NewRepository(pool)
	prefix := fmt.Sprintf("tv-limit-%d-", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tv_channels WHERE starts_with(name, $1)`, prefix)
	})
	const free, creators = 3, 24
	if _, err := pool.Exec(ctx, `
		INSERT INTO tv_channels (id, source_id, source_channel_id, name)
		SELECT $1 || n, $2, $1 || n, $1 || n
		FROM generate_series(1, $3 - (SELECT count(*) FROM tv_channels WHERE source_id = $2)) AS n`,
		prefix, ScheduledSourceID, MaxScheduledChannels-free); err != nil {
		t.Fatalf("fill the lineup: %v", err)
	}

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		created int
		refused int
		start   = make(chan struct{})
	)
	for i := range creators {
		wg.Go(func() {
			<-start
			_, err := repo.CreateScheduledChannel(ctx, Channel{Name: fmt.Sprintf("%snew-%d", prefix, i), Enabled: true})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				created++
			case errors.Is(err, ErrLimitReached):
				refused++
			default:
				t.Errorf("create: %v", err)
			}
		})
	}
	close(start)
	wg.Wait()

	var stored int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM tv_channels WHERE source_id = $1`, ScheduledSourceID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != MaxScheduledChannels || created != free || refused != creators-free {
		t.Fatalf("stored %d channels (%d created, %d refused); want %d stored, %d created, %d refused",
			stored, created, refused, MaxScheduledChannels, free, creators-free)
	}
}

// watchedPool is a pool whose connections carry a name of their own, and a
// wait for one of them to be waiting for a lock. The wait fails the test if
// done answers first: the write did not wait at all.
func watchedPool(t *testing.T) (*pgxpool.Pool, func(done <-chan error, what string)) {
	t.Helper()
	ctx := context.Background()
	name := fmt.Sprintf("tv-watched-%d", time.Now().UnixNano())
	config, err := pgxpool.ParseConfig(os.Getenv("SILO_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["application_name"] = name
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	observer := testPool(t)
	return pool, func(done <-chan error, what string) {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); ; {
			var waiting int
			if err := observer.QueryRow(ctx, `
				SELECT count(*) FROM pg_stat_activity WHERE application_name = $1 AND wait_event_type = 'Lock'`, name).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting > 0 {
				return
			}
			select {
			case err := <-done:
				t.Fatalf("%s did not wait: %v", what, err)
			case <-time.After(20 * time.Millisecond):
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s never waited for a lock", what)
			}
		}
	}
}

// TestCollectionRefillAndChannelDeleteDoNotDeadlockDB pins the order a
// collection's refill takes its locks in. A delete of a listed channel holds
// the channel and then removes its membership rows. The refill therefore
// takes the listed channels before it touches a membership row: here it
// waits for the delete, the delete finishes, and the refill answers that the
// channel does not exist. Taking them after, it would hold the membership
// rows the delete needs while waiting for the channel the delete holds, and
// the database would end one of the two.
func TestCollectionRefillAndChannelDeleteDoNotDeadlockDB(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	repo := NewRepository(pool)

	channel, err := repo.CreateChannel(ctx, Channel{SourceID: ScheduledSourceID, Name: "Leaving", Enabled: true, Present: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tv_channels WHERE id = $1`, channel.ID) })
	collection, err := repo.CreateCollection(ctx, Collection{Name: "Refilled"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tv_collections WHERE id = $1`, collection.ID)
	})
	if collection, err = repo.ReplaceCollectionChannels(ctx, collection.ID, collection.Revision, []string{channel.ID}); err != nil {
		t.Fatal(err)
	}

	// The delete, stopped where it holds the channel and has not yet removed
	// the channel's rows elsewhere.
	deleting, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = deleting.Rollback(context.Background()) }()
	if _, err := deleting.Exec(ctx, `SELECT 1 FROM tv_channels WHERE id = $1 FOR UPDATE`, channel.ID); err != nil {
		t.Fatal(err)
	}

	refillPool, waitForLock := watchedPool(t)
	refilled := make(chan error, 1)
	go func() {
		_, err := NewRepository(refillPool).ReplaceCollectionChannels(ctx, collection.ID, collection.Revision, []string{channel.ID})
		refilled <- err
	}()
	waitForLock(refilled, "the refill")

	if _, err := deleting.Exec(ctx, `DELETE FROM tv_channels WHERE id = $1`, channel.ID); err != nil {
		t.Fatalf("the delete, with a refill of a collection that lists the channel waiting: %v", err)
	}
	if err := deleting.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-refilled; !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("the refill answered %v, want a channel that does not exist", err)
	}
}

// TestDeletingAChannelMovesItsCollectionsRevisionDB pins that a collection's
// revision covers its channel list when a channel leaves by being deleted:
// each collection that listed it gets a new revision, one that did not keeps
// its own, and a delete at a stale revision changes neither.
func TestDeletingAChannelMovesItsCollectionsRevisionDB(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	repo := NewRepository(pool)
	channel, err := repo.CreateChannel(ctx, Channel{SourceID: ScheduledSourceID, Name: "Leaving", Enabled: true, Present: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tv_channels WHERE id = $1`, channel.ID) })
	collection := func(name string, channelIDs ...string) Collection {
		c, err := repo.CreateCollection(ctx, Collection{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tv_collections WHERE id = $1`, c.ID) })
		if c, err = repo.ReplaceCollectionChannels(ctx, c.ID, c.Revision, channelIDs); err != nil {
			t.Fatal(err)
		}
		return c
	}
	listing, other := collection("Lists it", channel.ID), collection("Does not")
	revision := func(c Collection) int64 {
		got, err := repo.GetCollection(ctx, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.Revision
	}

	if err := repo.DeleteChannel(ctx, channel.ID, channel.Revision+1); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("delete at a stale revision: %v", err)
	}
	if got := revision(listing); got != listing.Revision {
		t.Fatalf("a refused delete moved the collection's revision from %d to %d", listing.Revision, got)
	}
	if err := repo.DeleteChannel(ctx, channel.ID, channel.Revision); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if got := revision(listing); got != listing.Revision+1 {
		t.Errorf("the collection that listed the channel has revision %d, want %d", got, listing.Revision+1)
	}
	if got := revision(other); got != other.Revision {
		t.Errorf("a collection that did not list the channel went from revision %d to %d", other.Revision, got)
	}
	read, err := repo.GetAdminCollection(ctx, listing.ID)
	if err != nil || len(read.ChannelIDs) != 0 {
		t.Errorf("the collection lists %v after the delete (%v)", read.ChannelIDs, err)
	}
}

// TestChannelDeleteWaitsForItsScheduleBuildDB pins that a channel's delete
// and a build of its timeline take turns. A build holds the channel's slots
// and then needs the channel, a delete the reverse, so a delete that did not
// wait for the build's lock could meet it half way and the database would
// end one of them.
func TestChannelDeleteWaitsForItsScheduleBuildDB(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	repo := NewRepository(pool)
	channel, err := repo.CreateChannel(ctx, Channel{SourceID: ScheduledSourceID, Name: "Building", Enabled: true, Present: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tv_channels WHERE id = $1`, channel.ID) })

	building, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = building.Rollback(context.Background()) }()
	if err := repo.WithTx(building).lockSchedule(ctx, channel.ID); err != nil {
		t.Fatal(err)
	}

	deletePool, waitForLock := watchedPool(t)
	deleted := make(chan error, 1)
	go func() { deleted <- NewRepository(deletePool).DeleteChannel(ctx, channel.ID, channel.Revision) }()
	waitForLock(deleted, "the delete")
	if _, err := repo.GetChannel(ctx, channel.ID); err != nil {
		t.Fatalf("the channel while its build holds the schedule: %v", err)
	}
	if err := building.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-deleted; err != nil {
		t.Fatalf("the delete, once the build ended: %v", err)
	}
	if _, err := repo.GetChannel(ctx, channel.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the channel after its delete: %v", err)
	}
}

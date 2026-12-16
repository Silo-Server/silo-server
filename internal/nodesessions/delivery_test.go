package nodesessions

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/httpstream"
)

// Delivery writes must release their connections at the write deadline even
// when the node's Redis URL disables socket timeouts.
func TestRecordDeliveryReleasesAStalledRedisConnection(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	closed := make(chan error, 1)
	wg.Go(func() {
		conn, err := ln.Accept()
		if err != nil {
			closed <- err
			return
		}
		defer func() { _ = conn.Close() }()
		// Read every request without replying, as a stalled Redis would. EOF
		// means the client dropped the connection rather than abandoning it.
		_, err = io.Copy(io.Discard, conn)
		closed <- err
	})
	rdb, err := cache.NewDeadlineRedisClientForRole(config.RedisConfig{
		URL: "redis://" + ln.Addr().String() + "?read_timeout=0&max_retries=-1&pool_size=1",
	}, "worker")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.CloseRedisClient(rdb) })

	tracker := NewTracker(rdb, "http://proxy", "proxy", "proxy")
	tracker.RecordDelivery("session-1", httpstream.WholeStream)
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("waiting for the delivery connection to close: %v", err)
		}
	case <-time.After(2 * deliveryWriteTimeout):
		t.Fatal("delivery write retained its connection past the write deadline")
	}
	if stats := rdb.PoolStats(); stats.TotalConns != 0 {
		t.Fatalf("delivery write retained %d pool connections", stats.TotalConns)
	}
}

// The API's idle sweep waits on this lookup, so with a client that honors
// context deadlines, a Redis that accepts the connection and never answers must
// not hold it past the caller's deadline, however long the read timeout is.
func TestRecentDeliveriesStopsAtTheDeadlineOfAStalledRedis(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
		}
	}()
	rdb := redis.NewClient(&redis.Options{Addr: ln.Addr().String(), ReadTimeout: time.Minute, MaxRetries: -1, ContextTimeoutEnabled: true})
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, conn := range conns {
			_ = conn.Close()
		}
		mu.Unlock()
		_ = rdb.Close()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	recent, err := RecentDeliveries(ctx, rdb, []string{"session-1"})
	if err == nil {
		t.Fatalf("lookup against a stalled Redis = %v, want an error", recent)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("lookup returned after %v, want about the 200ms deadline", elapsed)
	}
}

// A node tells media that advances a play from anything else its client
// fetches: a playlist, an init segment, or one of the few segments just served.
// Those show contact only, and must not be hidden by a media record's throttle
// once that has passed. A record from a node that does not tell them apart
// still counts as media.
func TestDeliveryRecordsTellMediaFromContact(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	for name, tc := range map[string]struct {
		served []int
		media  bool
	}{
		"whole stream":      {[]int{httpstream.WholeStream}, true},
		"new segment":       {[]int{7}, true},
		"playlist":          {[]int{httpstream.NotMedia}, false},
		"playlist, segment": {[]int{httpstream.NotMedia, 7}, true},
	} {
		t.Run(name, func(t *testing.T) {
			tracker := NewTracker(rdb, "http://proxy", "proxy", "proxy")
			for _, segment := range tc.served {
				tracker.RecordDelivery(name, segment)
			}
			requireDelivery(t, rdb, name, tc.media)
		})
	}
	t.Run("older API sees current media", func(t *testing.T) {
		tracker := NewTracker(rdb, "http://proxy", "proxy", "proxy")
		tracker.RecordDelivery("receiver", 3)
		tracker.deliveryWrites.Wait()
		if ttl := mr.TTL(legacyDeliveryKeyPrefix + "receiver"); ttl != legacyDeliveryWindow {
			t.Fatalf("older API sees a delivery lifetime of %s, want %s", ttl, legacyDeliveryWindow)
		}
	})
	t.Run("legacy delivery", func(t *testing.T) {
		if err := rdb.Set(t.Context(), legacyDeliveryKeyPrefix+"old", 1, 5*time.Minute).Err(); err != nil {
			t.Fatal(err)
		}
		recent, err := RecentDeliveries(t.Context(), rdb, []string{"old"})
		if age := time.Since(recent["old"].Media); err != nil || age < time.Minute || age > 2*time.Minute {
			t.Fatalf("legacy delivery age = %v, %v", age, err)
		}
	})
	t.Run("first sweep after restart", func(t *testing.T) {
		tracker := NewTracker(rdb, "http://proxy", "proxy", "proxy")
		tracker.RecordDelivery("playing", 7)
		tracker.RecordDelivery("paused", httpstream.NotMedia)
		tracker.deliveryWrites.Wait()
		mr.FastForward(25 * time.Minute)
		recent, err := RecentDeliveries(t.Context(), rdb, []string{"playing", "paused"})
		if err != nil {
			t.Fatal(err)
		}
		for _, at := range []time.Time{recent["playing"].Media, recent["paused"].Contact} {
			if age := time.Since(at); age < 25*time.Minute || age > 26*time.Minute {
				t.Fatalf("delivery age = %v, want 25m", age)
			}
		}
	})
	t.Run("same segments again", func(t *testing.T) {
		const id = "stuck"
		tracker := NewTracker(rdb, "http://proxy", "proxy", "proxy")
		tracker.RecordDelivery(id, 7)
		tracker.RecordDelivery(id, 8)
		requireDelivery(t, rdb, id, true)
		mr.Del(deliveryKeyPrefix + id)
		mr.Del(legacyDeliveryKeyPrefix + id)
		// Let the throttle of the media record pass.
		tracker.mu.Lock()
		clear(tracker.delivered)
		tracker.mu.Unlock()
		tracker.RecordDelivery(id, 7)
		tracker.RecordDelivery(id, 8)
		// Every write of the repeat has landed, so the check below sees all of
		// them, not just the first record to appear.
		tracker.deliveryWrites.Wait()
		requireDelivery(t, rdb, id, false)
	})
}

// A segment is remembered past the time a play without media has, so fetching
// it again after that long is still no progress.
func TestSegmentMemoryOutlivesAStalledPlay(t *testing.T) {
	tracker := NewTracker(nil, "http://proxy", "proxy", "proxy")
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	now := time.Now()
	if !tracker.mediaProgressLocked("stuck", 7, now) {
		t.Fatal("a new segment is not progress")
	}
	now = now.Add(32 * time.Minute)
	tracker.pruneDeliveredLocked(now)
	if tracker.mediaProgressLocked("stuck", 7, now) {
		t.Fatal("the same segment 32 minutes later is progress")
	}
	tracker.pruneDeliveredLocked(now.Add(DeliveryWindow + time.Second))
	if len(tracker.recentMedia) != 0 {
		t.Fatal("a session nobody is served stays tracked")
	}
}

// requireDelivery waits for id's record, which is written off the request path,
// and checks whether it counts as media.
func requireDelivery(t *testing.T, rdb *redis.Client, id string, media bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		recent, err := RecentDeliveries(t.Context(), rdb, []string{id})
		if err != nil {
			t.Fatal(err)
		}
		if delivery, ok := recent[id]; ok && (!media || !delivery.Media.IsZero()) {
			if delivery.Contact.IsZero() || delivery.Media.IsZero() == media {
				t.Fatalf("delivery = %+v, want contact and media=%v", delivery, media)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no record for %s; got %+v", id, recent)
		}
		time.Sleep(5 * time.Millisecond) //nolint:forbidigo // polls observable state: the Redis record
	}
}

// Reported delivery records land on the keys RecordDelivery writes, with the
// lifetime they would have left had the node written them when it served the
// client, so RecentDeliveries reads the same times. A record is only ever
// extended, never made to look older.
func TestIngestDeliveriesKeepsTheirTimes(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	// Served 25 seconds ago by another node, which wrote the record itself.
	if err := rdb.Set(t.Context(), contactKeyPrefix+"older-elsewhere", 1, DeliveryWindow-25*time.Second).Err(); err != nil {
		t.Fatal(err)
	}
	// Served a second ago by another node.
	if err := rdb.Set(t.Context(), deliveryKeyPrefix+"newer-elsewhere", 1, DeliveryWindow-time.Second).Err(); err != nil {
		t.Fatal(err)
	}
	err := IngestDeliveries(t.Context(), rdb, []DeliveryRecord{
		{SessionID: "media", Kind: DeliveryKindMedia, AgeMillis: 15_000},
		{SessionID: "contact", Kind: DeliveryKindContact, AgeMillis: 2_000},
		{SessionID: "skewed", Kind: DeliveryKindContact, AgeMillis: -60_000},
		{SessionID: "expired", Kind: DeliveryKindMedia, AgeMillis: DeliveryWindow.Milliseconds()},
		// Newer than the stored record extends it; older leaves it.
		{SessionID: "older-elsewhere", Kind: DeliveryKindContact, AgeMillis: 5_000},
		{SessionID: "newer-elsewhere", Kind: DeliveryKindMedia, AgeMillis: 60_000},
	})
	if err != nil {
		t.Fatal(err)
	}
	recent, err := RecentDeliveries(t.Context(), rdb, []string{"media", "contact", "skewed", "expired", "older-elsewhere", "newer-elsewhere"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		at   time.Time
		age  time.Duration
	}{
		{"media", recent["media"].Media, 15 * time.Second},
		{"contact", recent["contact"].Contact, 2 * time.Second},
		{"negative age", recent["skewed"].Contact, 0},
		{"extended record", recent["older-elsewhere"].Contact, 5 * time.Second},
		{"kept record", recent["newer-elsewhere"].Media, time.Second},
	} {
		if got := time.Since(tc.at); got < tc.age-time.Second || got > tc.age+time.Second {
			t.Errorf("%s: delivered %v ago, want %v", tc.name, got, tc.age)
		}
	}
	if !recent["contact"].Media.IsZero() {
		t.Error("a contact record reads as media")
	}
	if _, ok := recent["expired"]; ok {
		t.Error("a record older than its window was written")
	}
	// The older API reads media from the legacy record, dated the same way.
	if ttl := mr.TTL(legacyDeliveryKeyPrefix + "media"); ttl != legacyDeliveryWindow-15*time.Second {
		t.Errorf("legacy record lifetime %v, want %v", ttl, legacyDeliveryWindow-15*time.Second)
	}
	if err := IngestDeliveries(t.Context(), rdb, []DeliveryRecord{{SessionID: "x", Kind: "progress"}}); !errors.Is(err, ErrInvalidDelivery) {
		t.Errorf("unknown kind: %v, want ErrInvalidDelivery", err)
	}
}

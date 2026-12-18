package nodesessions

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/httpstream"
)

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

// reportDeliveries has the core ingest what the tracker would report about
// the sessions it serves, as a proxy's report does.
func reportDeliveries(t *testing.T, tracker *Tracker, rdb *redis.Client) {
	t.Helper()
	report := tracker.ReportSnapshot()
	if err := ingestDeliveries(t.Context(), rdb, report.Deliveries); err != nil {
		t.Fatal(err)
	}
	report.Acknowledge()
}

// serve touches id's session, so the tracker reports it, and records one
// delivery per segment.
func serve(tracker *Tracker, id string, segments ...int) {
	tracker.Touch(context.Background(), SessionInfo{SessionID: id, Type: "transcode"})
	for _, segment := range segments {
		tracker.RecordDelivery(id, segment)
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
			tracker := newTestTracker()
			serve(tracker, name, tc.served...)
			reportDeliveries(t, tracker, rdb)
			requireDelivery(t, rdb, name, tc.media)
		})
	}
	t.Run("older API sees current media", func(t *testing.T) {
		tracker := newTestTracker()
		serve(tracker, "receiver", 3)
		reportDeliveries(t, tracker, rdb)
		if ttl := mr.TTL(legacyDeliveryKeyPrefix + "receiver"); ttl <= legacyDeliveryWindow-time.Second || ttl > legacyDeliveryWindow {
			t.Fatalf("older API sees a delivery lifetime of %s, want about %s", ttl, legacyDeliveryWindow)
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
		tracker := newTestTracker()
		serve(tracker, "playing", 7)
		serve(tracker, "paused", httpstream.NotMedia)
		reportDeliveries(t, tracker, rdb)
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
		tracker := newTestTracker()
		serve(tracker, id, 7, 8)
		reportDeliveries(t, tracker, rdb)
		requireDelivery(t, rdb, id, true)
		mr.Del(deliveryKeyPrefix + id)
		mr.Del(legacyDeliveryKeyPrefix + id)
		// Let the throttle of the media record pass.
		tracker.mu.Lock()
		clear(tracker.delivered)
		tracker.mu.Unlock()
		tracker.RecordDelivery(id, 7)
		tracker.RecordDelivery(id, 8)
		reportDeliveries(t, tracker, rdb)
		requireDelivery(t, rdb, id, false)
	})
}

// A segment is remembered past the time a play without media has, so fetching
// it again after that long is still no progress.
func TestSegmentMemoryOutlivesAStalledPlay(t *testing.T) {
	tracker := newTestTracker()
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

// requireDelivery checks that id has a record, and whether it counts as
// media.
func requireDelivery(t *testing.T, rdb *redis.Client, id string, media bool) {
	t.Helper()
	recent, err := RecentDeliveries(t.Context(), rdb, []string{id})
	if err != nil {
		t.Fatal(err)
	}
	delivery, ok := recent[id]
	if !ok || delivery.Contact.IsZero() || delivery.Media.IsZero() == media {
		t.Fatalf("delivery = %+v (recorded %v), want contact and media=%v", delivery, ok, media)
	}
}

// Reported delivery records land on their keys with the lifetime they would
// have left had they been written when the node served the client, so
// RecentDeliveries reads the time of the delivery. A record is only ever
// extended, never made to look older.
func TestIngestDeliveriesKeepsTheirTimes(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	// Served 25 seconds ago by another node.
	if err := rdb.Set(t.Context(), contactKeyPrefix+"older-elsewhere", 1, DeliveryWindow-25*time.Second).Err(); err != nil {
		t.Fatal(err)
	}
	// Served a second ago by another node.
	if err := rdb.Set(t.Context(), deliveryKeyPrefix+"newer-elsewhere", 1, DeliveryWindow-time.Second).Err(); err != nil {
		t.Fatal(err)
	}
	err := ingestDeliveries(t.Context(), rdb, []DeliveryRecord{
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
	if err := ingestDeliveries(t.Context(), rdb, []DeliveryRecord{{SessionID: "x", Kind: "progress"}}); !errors.Is(err, ErrInvalidDelivery) {
		t.Errorf("unknown kind: %v, want ErrInvalidDelivery", err)
	}
}

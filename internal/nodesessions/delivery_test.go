package nodesessions

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/httpstream"
)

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

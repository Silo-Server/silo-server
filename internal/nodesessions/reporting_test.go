package nodesessions

import (
	"context"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/httpstream"
)

// A proxy without Redis sends its session records to the core, which writes
// them from each report. Through every step of a remux, a direct play that
// lingers and an HLS relay kept by Touch, both kinds of tracker must count and
// list the same sessions, and ListAll must read the records the core wrote
// from the reports as it reads the records a tracker writes itself.
func TestReportedSessionsReadLikeTheRecordsATrackerWrites(t *testing.T) {
	const (
		nodeID   = 7
		nodeURL  = "http://proxy-a:8090"
		nodeName = "proxy-a"
	)
	ctx := t.Context()
	own, ownRedis := startMiniredis(t)   // the Redis a tracker writes to itself
	core, coreRedis := startMiniredis(t) // the core's Redis, written from reports
	writing := NewTracker(ownRedis, nodeURL, nodeName, "proxy")
	reporting := NewReportingTracker(nodeURL, nodeName, "proxy")
	trackers := map[string]*Tracker{"tracker with Redis": writing, "reporting tracker": reporting}

	started := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	session := func(id, kind string, minutes int) SessionInfo {
		at := started.Add(time.Duration(minutes) * time.Minute)
		return SessionInfo{SessionID: id, NodeURL: nodeURL, NodeName: nodeName, Type: kind,
			StartedAt: at.Format(time.RFC3339), StartedAtUnixNano: at.UnixNano(), AuthUserID: 3, MediaFileID: 11}
	}
	remux, play, hls := session("remux-1", "remux", 1), session("play-1", "direct_play", 2), session("hls-1", "transcode", 3)

	report := func() {
		t.Helper()
		if err := IngestNodeSessions(ctx, coreRedis, nodeID, nodeURL, nodeName, reporting.Snapshot(), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	// pass lets d go by for both trackers and both Redis servers, with the
	// refresh loop and the node's reports running.
	pass := func(d time.Duration) {
		t.Helper()
		for d > 0 {
			step := min(d, refreshInt)
			d -= step
			for _, tr := range trackers {
				setBack(tr, step)
			}
			own.FastForward(step)
			core.FastForward(step)
			for _, tr := range trackers {
				tr.refreshAll(ctx)
			}
			writing.waitWrites(ctx)
			report()
		}
	}
	check := func(step string, want ...SessionInfo) {
		t.Helper()
		writing.waitWrites(ctx)
		report()
		sortNewestFirst(want)
		for name, tr := range trackers {
			if got := tr.ActiveCount(); got != len(want) {
				t.Fatalf("%s: %s counts %d sessions, want %d", step, name, got, len(want))
			}
			if got := tr.Snapshot(); !slices.Equal(got, want) {
				t.Fatalf("%s: %s lists\n%+v\nwant\n%+v", step, name, got, want)
			}
		}
		for name, rdb := range map[string]*redis.Client{"the tracker wrote": ownRedis, "the core wrote from the report": coreRedis} {
			if got := listedSessions(t, rdb); !slices.Equal(got, want) {
				t.Fatalf("%s: ListAll of the records %s reads\n%+v\nwant\n%+v", step, name, got, want)
			}
		}
	}

	type requests struct {
		remux []func(context.Context)
		play  func(context.Context, bool)
	}
	held := make(map[*Tracker]*requests)
	for _, tr := range trackers {
		held[tr] = &requests{
			remux: []func(context.Context){tr.Hold(ctx, remux), tr.Hold(ctx, remux)},
			play:  tr.HoldLingering(ctx, play),
		}
		tr.Touch(ctx, hls)
	}
	check("while every session is served", remux, play, hls)

	for _, tr := range trackers {
		held[tr].play(ctx, true)
		held[tr].remux[0](ctx)
	}
	check("in the gap after a direct play's request", remux, play, hls)

	pass(25 * time.Second)
	for _, tr := range trackers {
		tr.Touch(ctx, hls)
	}
	check("25 seconds into the linger", remux, play, hls)

	pass(sessionTTL - 24*time.Second)
	check("once the linger has ended", remux, hls)

	for _, tr := range trackers {
		held[tr].remux[1](ctx)
	}
	check("after the last request of the remux ended", hls)

	// A record a tracker wrote for a session kept by Touch outlives the count
	// by up to a TTL after its last refresh; a reported one ends with the
	// count. They read alike once the written one has expired.
	pass(2*sessionTTL + refreshInt)
	check("after the relay stopped")
}

// listedSessions is what ListAll reads from rdb, newest first. It fails the
// test on a record ListAll cannot read.
func listedSessions(t *testing.T, rdb *redis.Client) []SessionInfo {
	t.Helper()
	listed, err := ListAll(t.Context(), rdb, 0)
	if err != nil || listed.Undecodable != 0 {
		t.Fatalf("ListAll: %v, %d undecodable records", err, listed.Undecodable)
	}
	sortNewestFirst(listed.Sessions)
	return listed.Sessions
}

// One record the core refuses fails a node's whole report, and with it the
// records of every other session on the node. A session whose ID cannot key a
// record is therefore counted, as it always was, but not reported.
func TestSnapshotsLeaveOutRecordsTheCoreRefuses(t *testing.T) {
	ctx := t.Context()
	tracker := NewReportingTracker("http://proxy-a", "proxy-a", "proxy")
	long := strings.Repeat("x", maxSessionIDLen+1)
	tracker.Hold(ctx, SessionInfo{Type: "theme_audio"})
	tracker.Hold(ctx, SessionInfo{SessionID: long, Type: "remux"})
	tracker.RecordDelivery(long, httpstream.WholeStream)
	tracker.Hold(ctx, SessionInfo{SessionID: "play-1", Type: "remux"})
	tracker.RecordDelivery("play-1", httpstream.WholeStream)

	if got := tracker.ActiveCount(); got != 3 {
		t.Fatalf("counted %d sessions, want 3", got)
	}
	sessions, deliveries := tracker.Snapshot(), tracker.DeliverySnapshot()
	if len(sessions) != 1 || sessions[0].SessionID != "play-1" || len(deliveries) != 1 || deliveries[0].SessionID != "play-1" {
		t.Fatalf("reported %+v and %+v, want only play-1's records", sessions, deliveries)
	}
	if err := ValidateNodeSessions(sessions); err != nil {
		t.Fatalf("the core refuses the reported sessions: %v", err)
	}
	if err := ValidateDeliveries(deliveries); err != nil {
		t.Fatalf("the core refuses the reported deliveries: %v", err)
	}
}

// Delivery records a proxy reports, read back with RecentDeliveries, must date
// each delivery as the records a tracker writes itself do: the same sessions,
// media told from contact, and the same times, however many reports list a
// record and after it has left the reports.
func TestReportedDeliveriesReadLikeTheRecordsATrackerWrites(t *testing.T) {
	ctx := t.Context()
	own, ownRedis := startMiniredis(t)
	core, coreRedis := startMiniredis(t)
	writing := NewTracker(ownRedis, "http://proxy-a", "proxy-a", "proxy")
	reporting := NewReportingTracker("http://proxy-a", "proxy-a", "proxy")

	serve := func(id string, segment int) {
		writing.RecordDelivery(id, segment)
		reporting.RecordDelivery(id, segment)
	}
	pass := func(d time.Duration) {
		// A record is written off the request path; it must be in Redis before
		// that Redis ages.
		writing.deliveryWrites.Wait()
		setBack(writing, d)
		setBack(reporting, d)
		own.FastForward(d)
		core.FastForward(d)
	}
	const noMedia = -1
	type ages struct{ media, contact time.Duration }
	near := func(at time.Time, age time.Duration) bool {
		got := time.Since(at)
		return got > age-time.Second && got < age+time.Second
	}
	check := func(step string, want map[string]ages) {
		t.Helper()
		writing.deliveryWrites.Wait()
		reported := reporting.DeliverySnapshot()
		if err := IngestDeliveries(ctx, coreRedis, reported); err != nil {
			t.Fatal(err)
		}
		// Shadow mode reports from the tracker that writes: it must list the
		// same records.
		same := func(a, b DeliveryRecord) bool {
			return a.SessionID == b.SessionID && a.Kind == b.Kind && max(a.AgeMillis-b.AgeMillis, b.AgeMillis-a.AgeMillis) < 1000
		}
		if shadow := writing.DeliverySnapshot(); !slices.EqualFunc(shadow, reported, same) {
			t.Fatalf("%s: the tracker with Redis lists %+v, the reporting tracker %+v", step, shadow, reported)
		}
		ids := []string{"playing", "paused", "whole", "never-served"}
		for name, rdb := range map[string]*redis.Client{"the tracker wrote": ownRedis, "the core wrote from the report": coreRedis} {
			recent, err := RecentDeliveries(ctx, rdb, ids)
			if err != nil {
				t.Fatal(err)
			}
			if len(recent) != len(want) {
				t.Fatalf("%s: the records %s read as %+v, want %d sessions", step, name, recent, len(want))
			}
			for id, age := range want {
				got, ok := recent[id]
				if !ok || !near(got.Contact, age.contact) {
					t.Fatalf("%s: the records %s date %s's last contact %v ago (found %v), want %v", step, name, id, time.Since(got.Contact), ok, age.contact)
				}
				if age.media == noMedia {
					if !got.Media.IsZero() {
						t.Fatalf("%s: the records %s read %s's contact as media", step, name, id)
					}
				} else if !near(got.Media, age.media) {
					t.Fatalf("%s: the records %s date %s's last media %v ago, want %v", step, name, id, time.Since(got.Media), age.media)
				}
			}
		}
	}

	serve("playing", 7)
	serve("paused", httpstream.NotMedia)
	serve("playing", httpstream.NotMedia) // a media record is contact too
	check("just served", map[string]ages{"playing": {0, 0}, "paused": {noMedia, 0}})

	pass(15 * time.Second)
	serve("playing", 8) // inside the throttle: the record keeps its time
	serve("whole", httpstream.WholeStream)
	check("15 seconds later", map[string]ages{"playing": {15 * time.Second, 15 * time.Second}, "paused": {noMedia, 15 * time.Second}, "whole": {0, 0}})

	pass(10 * time.Second)
	check("listed in a second report", map[string]ages{"playing": {25 * time.Second, 25 * time.Second}, "paused": {noMedia, 25 * time.Second}, "whole": {10 * time.Second, 10 * time.Second}})

	serve("playing", 9) // the throttle has passed
	pass(50 * time.Second)
	check("after the older records left the reports", map[string]ages{"playing": {50 * time.Second, 50 * time.Second}, "paused": {noMedia, 75 * time.Second}, "whole": {60 * time.Second, 60 * time.Second}})
}

// A direct play's last request leaves the session counted for sessionTTL. A
// node's report must list it for exactly that long, with or without Redis and
// whether or not anything refreshes it, or the admin views would drop a play
// between two of its range requests, or keep one that ended.
func TestSnapshotListsALingeringSessionUntilItsLingerEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		redis := newGatedRedis(t)
		redis.open()
		ctx, stop := context.WithCancel(t.Context())
		trackers := map[string]*Tracker{
			"tracker with Redis": NewTracker(redis.client, "http://proxy-a", "proxy-a", "proxy"),
			"reporting tracker":  NewReportingTracker("http://proxy-a", "proxy-a", "proxy"),
		}
		info := SessionInfo{SessionID: "play-1", Type: "direct_play"}
		for name, tr := range trackers {
			tr.StartRefresh(ctx)
			tr.HoldLingering(ctx, info)(ctx, true)
			time.Sleep(sessionTTL - time.Second) //nolint:forbidigo // synctest fake clock: the linger
			// A request that delivers nothing leaves the linger as it was.
			tr.HoldLingering(ctx, info)(ctx, false)
			if got := tr.Snapshot(); !slices.Equal(got, []SessionInfo{info}) || tr.ActiveCount() != 1 {
				t.Fatalf("%s, a second before the linger ends: lists %+v and counts %d, want the session", name, got, tr.ActiveCount())
			}
			time.Sleep(2 * time.Second) //nolint:forbidigo // synctest fake clock: the linger
			if got := tr.Snapshot(); len(got) != 0 || tr.ActiveCount() != 0 {
				t.Fatalf("%s, a second after the linger ended: lists %+v and counts %d, want nothing", name, got, tr.ActiveCount())
			}
			// The refresh loop is what forgets an expired session, with any
			// store: without it a tracker grows with every session it served.
			time.Sleep(refreshInt) //nolint:forbidigo // synctest fake clock: the next refresh
			tr.mu.Lock()
			kept := len(tr.touched) + len(tr.lingering)
			tr.mu.Unlock()
			if kept != 0 {
				t.Fatalf("%s still holds a session %s after it stopped counting it", name, sessionTTL+refreshInt)
			}
		}
		stop()
		synctest.Wait()
		for _, tr := range trackers {
			tr.waitWrites(context.Background())
		}
	})
}

// A node's report dates each delivery by the record's age. A record is made
// under the write throttle, with or without Redis: one per session and
// deliveryWriteInterval, a media record counting as contact too. Its age must
// grow until the next one, and it must leave the reports after
// deliveryReportFor rather than be sent for as long as the core keeps it.
func TestDeliverySnapshotAgesRecordsUnderTheWriteThrottle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		redis := newGatedRedis(t)
		redis.open()
		trackers := map[string]*Tracker{
			"tracker with Redis": NewTracker(redis.client, "http://proxy-a", "proxy-a", "proxy"),
			"reporting tracker":  NewReportingTracker("http://proxy-a", "proxy-a", "proxy"),
		}
		serve := func(segment int) {
			for _, tr := range trackers {
				tr.RecordDelivery("play-1", segment)
			}
		}
		check := func(step string, want ...DeliveryRecord) {
			t.Helper()
			for name, tr := range trackers {
				if got := tr.DeliverySnapshot(); !slices.Equal(got, want) {
					t.Fatalf("%s: %s lists %+v, want %+v", step, name, got, want)
				}
			}
		}
		media := func(age time.Duration) DeliveryRecord {
			return DeliveryRecord{SessionID: "play-1", Kind: DeliveryKindMedia, AgeMillis: age.Milliseconds()}
		}
		contact := func(age time.Duration) DeliveryRecord {
			return DeliveryRecord{SessionID: "play-1", Kind: DeliveryKindContact, AgeMillis: age.Milliseconds()}
		}

		serve(1)
		time.Sleep(5 * time.Second) //nolint:forbidigo // synctest fake clock
		serve(2)                    // new media, but inside the throttle
		check("5 seconds after the first segment", media(5*time.Second))

		time.Sleep(deliveryWriteInterval - 5*time.Second) //nolint:forbidigo // synctest fake clock
		serve(3)
		serve(httpstream.NotMedia) // a media record is contact too
		check("once the throttle has passed", media(0))

		time.Sleep(deliveryWriteInterval) //nolint:forbidigo // synctest fake clock
		serve(httpstream.NotMedia)
		check("a playlist after the media", contact(0), media(deliveryWriteInterval))

		time.Sleep(deliveryReportFor - deliveryWriteInterval) //nolint:forbidigo // synctest fake clock
		check("a minute after the last media", contact(deliveryReportFor-deliveryWriteInterval))

		for _, tr := range trackers {
			tr.deliveryWrites.Wait()
		}
	})
}

func startMiniredis(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	return mr, rdb
}

// setBack moves every time the tracker keeps d into the past, which is d
// going by for it: its lingers, touched sessions and delivery records are d
// older.
func setBack(tr *Tracker, d time.Duration) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	for id, at := range tr.touched {
		tr.touched[id] = at.Add(-d)
	}
	for key, at := range tr.delivered {
		tr.delivered[key] = at.Add(-d)
	}
}

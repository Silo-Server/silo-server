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
		sent := reporting.ReportSnapshot()
		if err := IngestNodeSessions(ctx, coreRedis, nodeID, nodeURL, nodeName, sent.Sessions, time.Now()); err != nil {
			t.Fatal(err)
		}
		sent.Acknowledge()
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
			got := tr.ReportSnapshot().Sessions
			sortNewestFirst(got)
			if !slices.Equal(got, want) {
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
	report := tracker.ReportSnapshot()
	sessions, deliveries := report.Sessions, report.Deliveries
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
// media told from contact, and the same times. That has to hold through the
// core's own rule (a record is written only for a session the same report
// lists), when a report whose answer was lost lists a record again, and for
// the last record of a session that has ended.
func TestReportedDeliveriesReadLikeTheRecordsATrackerWrites(t *testing.T) {
	const (
		nodeID   = 7
		nodeURL  = "http://proxy-a:8090"
		nodeName = "proxy-a"
	)
	ctx := t.Context()
	own, ownRedis := startMiniredis(t)
	core, coreRedis := startMiniredis(t)
	writing := NewTracker(ownRedis, nodeURL, nodeName, "proxy")
	reporting := NewReportingTracker(nodeURL, nodeName, "proxy")
	trackers := []*Tracker{writing, reporting}

	serve := func(id string, segment int) {
		for _, tr := range trackers {
			tr.RecordDelivery(id, segment)
		}
	}
	pass := func(d time.Duration) {
		// A record is written off the request path; it must be in Redis before
		// that Redis ages.
		writing.deliveryWrites.Wait()
		for _, tr := range trackers {
			setBack(tr, d)
		}
		own.FastForward(d)
		core.FastForward(d)
	}
	// report sends the reporting tracker's report through the core's ingest.
	// The tracker that writes builds the same report, as it does in shadow
	// mode. A report that is not acknowledged was written by the core, but
	// its answer never reached the node.
	report := func(step string, acknowledged bool) {
		t.Helper()
		sent, shadow := reporting.ReportSnapshot(), writing.ReportSnapshot()
		same := func(a, b DeliveryRecord) bool {
			return a.SessionID == b.SessionID && a.Kind == b.Kind && max(a.AgeMillis-b.AgeMillis, b.AgeMillis-a.AgeMillis) < 1000
		}
		if !slices.EqualFunc(shadow.Deliveries, sent.Deliveries, same) {
			t.Fatalf("%s: the tracker with Redis reports %+v, the reporting tracker %+v", step, shadow.Deliveries, sent.Deliveries)
		}
		records, dropped := ScopeDeliveries(sent.Deliveries, sent.Sessions)
		if dropped != 0 {
			t.Fatalf("%s: the core drops %d of the reported records %+v as not of a listed session", step, dropped, sent.Deliveries)
		}
		if err := IngestNodeSessions(ctx, coreRedis, nodeID, nodeURL, nodeName, sent.Sessions, time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := IngestDeliveries(ctx, coreRedis, records); err != nil {
			t.Fatal(err)
		}
		if acknowledged {
			sent.Acknowledge()
			shadow.Acknowledge()
		}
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

	endPlaying := make([]func(context.Context), 0, len(trackers))
	for _, tr := range trackers {
		endPlaying = append(endPlaying, tr.Hold(ctx, SessionInfo{SessionID: "playing", Type: "remux"}))
		tr.Touch(ctx, SessionInfo{SessionID: "paused", Type: "transcode"})
		tr.HoldLingering(ctx, SessionInfo{SessionID: "whole", Type: "direct_play"})
	}
	serve("playing", 7)
	serve("paused", httpstream.NotMedia)
	serve("playing", httpstream.NotMedia) // a media record is contact too
	report("just served", true)
	check("just served", map[string]ages{"playing": {0, 0}, "paused": {noMedia, 0}})

	pass(15 * time.Second)
	serve("playing", 8) // inside the throttle: the record keeps its time
	serve("whole", httpstream.WholeStream)
	report("15 seconds later", false)
	check("15 seconds later", map[string]ages{"playing": {15 * time.Second, 15 * time.Second}, "paused": {noMedia, 15 * time.Second}, "whole": {0, 0}})

	pass(10 * time.Second)
	report("listed again after a lost answer", true)
	check("listed again after a lost answer", map[string]ages{"playing": {25 * time.Second, 25 * time.Second}, "paused": {noMedia, 25 * time.Second}, "whole": {10 * time.Second, 10 * time.Second}})

	// The remux ends right after its last record, before any report could
	// carry it.
	serve("playing", 9)
	for _, end := range endPlaying {
		end(ctx)
	}
	report("after the remux ended", true)
	check("after the remux ended", map[string]ages{"playing": {0, 0}, "paused": {noMedia, 25 * time.Second}, "whole": {10 * time.Second, 10 * time.Second}})

	pass(50 * time.Second)
	report("50 seconds later", true)
	check("50 seconds later", map[string]ages{"playing": {50 * time.Second, 50 * time.Second}, "paused": {noMedia, 75 * time.Second}, "whole": {60 * time.Second, 60 * time.Second}})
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
			if got := tr.ReportSnapshot().Sessions; !slices.Equal(got, []SessionInfo{info}) || tr.ActiveCount() != 1 {
				t.Fatalf("%s, a second before the linger ends: lists %+v and counts %d, want the session", name, got, tr.ActiveCount())
			}
			time.Sleep(2 * time.Second) //nolint:forbidigo // synctest fake clock: the linger
			if got := tr.ReportSnapshot().Sessions; len(got) != 0 || tr.ActiveCount() != 0 {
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
// grow for as long as no report carrying it is acknowledged, and once one is,
// the record must not be sent again: the core keeps it for DeliveryWindow.
func TestReportListsADeliveryRecordUntilItIsAcknowledged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		redis := newGatedRedis(t)
		redis.open()
		trackers := map[string]*Tracker{
			"tracker with Redis": NewTracker(redis.client, "http://proxy-a", "proxy-a", "proxy"),
			"reporting tracker":  NewReportingTracker("http://proxy-a", "proxy-a", "proxy"),
		}
		for _, tr := range trackers {
			tr.Hold(t.Context(), SessionInfo{SessionID: "play-1", Type: "remux"})
		}
		serve := func(segment int) {
			for _, tr := range trackers {
				tr.RecordDelivery("play-1", segment)
			}
		}
		report := func(step string, acknowledged bool, want ...DeliveryRecord) {
			t.Helper()
			for name, tr := range trackers {
				sent := tr.ReportSnapshot()
				if !slices.Equal(sent.Deliveries, want) {
					t.Fatalf("%s: %s reports %+v, want %+v", step, name, sent.Deliveries, want)
				}
				if acknowledged {
					sent.Acknowledge()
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
		report("a failed report 5 seconds after the first segment", false, media(5*time.Second))
		time.Sleep(time.Second) //nolint:forbidigo // synctest fake clock
		report("the next report", true, media(6*time.Second))
		report("after the acknowledged report", true)

		time.Sleep(deliveryWriteInterval - 6*time.Second) //nolint:forbidigo // synctest fake clock
		serve(3)
		serve(httpstream.NotMedia) // a media record is contact too
		report("once the throttle has passed", true, media(0))

		time.Sleep(deliveryWriteInterval) //nolint:forbidigo // synctest fake clock
		serve(httpstream.NotMedia)
		report("a playlist after the media", true, contact(0))

		for _, tr := range trackers {
			tr.deliveryWrites.Wait()
			tr.waitWrites(context.Background())
		}
	})
}

// The core writes a delivery record only for a session the same report lists,
// and counts any other against the node. A remux ends with its request, so a
// record written after the node's previous report would be dropped, or never
// sent, and the core would date the session's last media up to 20 seconds
// early. The session must stay in the reports, uncounted, until the core has
// accepted one carrying that record, and no longer than departedFor.
func TestEndedSessionIsReportedUntilItsLastDeliveryIsAcknowledged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		tracker := NewReportingTracker("http://proxy-a", "proxy-a", "proxy")
		// report builds a report a second later, checks it as the core does,
		// and returns the sessions and records the core would write.
		report := func(acknowledged bool) ([]string, []DeliveryRecord) {
			t.Helper()
			time.Sleep(time.Second) //nolint:forbidigo // synctest fake clock: the report interval
			sent := tracker.ReportSnapshot()
			records, dropped := ScopeDeliveries(sent.Deliveries, sent.Sessions)
			if dropped != 0 {
				t.Fatalf("the core drops %d records of %+v: their sessions are not in %+v", dropped, sent.Deliveries, sent.Sessions)
			}
			if acknowledged {
				sent.Acknowledge()
			}
			ids := make([]string, 0, len(sent.Sessions))
			for _, session := range sent.Sessions {
				ids = append(ids, session.SessionID)
			}
			return ids, records
		}
		remux := SessionInfo{SessionID: "remux-1", Type: "remux"}

		release := tracker.Hold(ctx, remux)
		tracker.RecordDelivery(remux.SessionID, httpstream.WholeStream)
		for range 20 {
			report(true)
		}
		time.Sleep(300 * time.Millisecond) //nolint:forbidigo // synctest fake clock
		tracker.RecordDelivery(remux.SessionID, httpstream.WholeStream)
		time.Sleep(400 * time.Millisecond) //nolint:forbidigo // synctest fake clock
		release(ctx)
		if got := tracker.ActiveCount(); got != 0 {
			t.Fatalf("an ended session still counts towards the node's load: %d", got)
		}

		// The next two reports fail; the third arrives. The record was
		// written 1.4 seconds before the first of them.
		last := DeliveryRecord{SessionID: remux.SessionID, Kind: DeliveryKindMedia}
		for i, acknowledged := range []bool{false, false, true} {
			last.AgeMillis = int64(1400 + 1000*i)
			if ids, records := report(acknowledged); !slices.Equal(ids, []string{remux.SessionID}) || !slices.Equal(records, []DeliveryRecord{last}) {
				t.Fatalf("report %d after the session ended lists %v with %+v, want the session with %+v", i+1, ids, records, last)
			}
		}
		if ids, records := report(true); len(ids) != 0 || len(records) != 0 {
			t.Fatalf("after its last record was accepted the ended session is still reported: %v, %+v", ids, records)
		}

		// A session whose records are all across leaves the reports with its
		// last request.
		release = tracker.Hold(ctx, remux)
		tracker.RecordDelivery(remux.SessionID, httpstream.WholeStream)
		report(true)
		release(ctx)
		if ids, _ := report(true); len(ids) != 0 {
			t.Fatalf("an ended session with nothing left to report is still reported: %v", ids)
		}

		// While the core accepts nothing, an ended session waits departedFor.
		time.Sleep(deliveryWriteInterval) //nolint:forbidigo // synctest fake clock: the throttle
		release = tracker.Hold(ctx, remux)
		tracker.RecordDelivery(remux.SessionID, httpstream.WholeStream)
		release(ctx)
		for range int(departedFor / time.Second) {
			if ids, records := report(false); len(ids) != 1 || len(records) != 1 {
				t.Fatalf("an ended session left the reports before %s without an accepted report: %v, %+v", departedFor, ids, records)
			}
		}
		if ids, records := report(false); len(ids) != 0 || len(records) != 0 {
			t.Fatalf("an ended session is still reported after %s: %v, %+v", departedFor, ids, records)
		}
	})
}

// An HLS request touches its session only when it starts. A segment that
// takes longer than sessionTTL to send must keep the session counted and in
// the reports while its bytes flow, or the node reports less load than it has
// and the core drops the session's delivery records.
func TestDeliveriesKeepATouchedSessionCountedAndReported(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		redis := newGatedRedis(t)
		redis.open()
		for name, tr := range map[string]*Tracker{
			"tracker with Redis": NewTracker(redis.client, "http://proxy-a", "proxy-a", "proxy"),
			"reporting tracker":  NewReportingTracker("http://proxy-a", "proxy-a", "proxy"),
		} {
			tr.Touch(t.Context(), SessionInfo{SessionID: "hls-1", Type: "transcode"})
			tr.RecordDelivery("hls-1", 7)
			for second := 1; second <= 2*int(sessionTTL/time.Second); second++ {
				time.Sleep(time.Second)                         //nolint:forbidigo // synctest fake clock
				tr.RecordDelivery("hls-1", httpstream.NotMedia) // more of the same segment
				sent := tr.ReportSnapshot()
				_, dropped := ScopeDeliveries(sent.Deliveries, sent.Sessions)
				if tr.ActiveCount() != 1 || len(sent.Sessions) != 1 || dropped != 0 {
					t.Fatalf("%s, %d s into one segment: counts %d, reports %d sessions, %d records the core drops; want the session",
						name, second, tr.ActiveCount(), len(sent.Sessions), dropped)
				}
				sent.Acknowledge()
			}
			time.Sleep(sessionTTL + time.Second) //nolint:forbidigo // synctest fake clock
			if got := tr.ActiveCount(); got != 0 {
				t.Fatalf("%s: a session nothing is sent to is still counted %s later", name, sessionTTL+time.Second)
			}
			tr.deliveryWrites.Wait()
			tr.waitWrites(context.Background())
		}
	})
}

// A report that cannot carry every session must keep the ones the node is
// serving, not the ones that started last, and must carry delivery records
// for the sessions it keeps only: the core drops any other and counts it
// against the node. What the cut report left out stays to be reported.
func TestLimitedReportKeepsTheSessionsBeingServedAndTheirDeliveries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		tracker := NewReportingTracker("http://proxy-a", "proxy-a", "proxy")
		started := func(id, kind string, ago time.Duration) SessionInfo {
			return SessionInfo{SessionID: id, Type: kind, StartedAtUnixNano: time.Now().Add(-ago).UnixNano()}
		}
		// Started two hours ago and idle for 50 seconds.
		tracker.Touch(ctx, started("idle", "transcode", 2*time.Hour))
		tracker.RecordDelivery("idle", 1)
		time.Sleep(40 * time.Second) //nolint:forbidigo // synctest fake clock
		// A direct play between two range requests, served 10 seconds ago.
		tracker.HoldLingering(ctx, started("between-requests", "direct_play", time.Hour))(ctx, true)
		tracker.RecordDelivery("between-requests", httpstream.WholeStream)
		time.Sleep(10 * time.Second) //nolint:forbidigo // synctest fake clock
		// The oldest session, with a request in flight.
		tracker.Hold(ctx, started("playing", "remux", 3*time.Hour))
		tracker.RecordDelivery("playing", httpstream.WholeStream)

		ids := func(report *SessionReport) (sessions, deliveries []string) {
			for _, session := range report.Sessions {
				sessions = append(sessions, session.SessionID)
			}
			for _, record := range report.Deliveries {
				deliveries = append(deliveries, record.SessionID)
			}
			return sessions, deliveries
		}
		whole := tracker.ReportSnapshot()
		if sessions, deliveries := ids(whole); !slices.Equal(sessions, []string{"playing", "between-requests", "idle"}) || !slices.Equal(deliveries, sessions) {
			t.Fatalf("a report lists %v with the records of %v, want the session being served first, then the most recently served, each with its record", sessions, deliveries)
		}
		cut := whole.Limit(2)
		if sessions, deliveries := ids(cut); !slices.Equal(sessions, []string{"playing", "between-requests"}) || !slices.Equal(deliveries, sessions) {
			t.Fatalf("a report cut to two sessions lists %v with the records of %v", sessions, deliveries)
		}
		cut.Acknowledge()
		if _, deliveries := ids(tracker.ReportSnapshot()); !slices.Equal(deliveries, []string{"idle"}) {
			t.Fatalf("after the cut report was accepted the next one carries the records of %v, want only the one it left out", deliveries)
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
// going by for it: its lingers, touched sessions, delivery records and ended
// sessions are d older.
func setBack(tr *Tracker, d time.Duration) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	for id, at := range tr.touched {
		tr.touched[id] = at.Add(-d)
	}
	for key, stamp := range tr.delivered {
		stamp.at = stamp.at.Add(-d)
		tr.delivered[key] = stamp
	}
	for id, gone := range tr.departed {
		gone.at = gone.at.Add(-d)
		tr.departed[id] = gone
	}
}

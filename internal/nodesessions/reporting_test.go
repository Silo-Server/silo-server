package nodesessions

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/httpstream"
)

// A proxy sends its session records to the core, which writes them from each
// report. Through every step of a remux, a direct play that lingers and an
// HLS relay kept by Touch, the tracker must count and list the sessions it
// serves, and ListAll must read the same sessions from the records the core
// wrote from the reports.
func TestReportedSessionsReadBackAsTheTrackerCountsThem(t *testing.T) {
	rt := newRoundTrip(t)
	ctx := t.Context()
	trackers := rt.trackers()
	remux, play, hls := rt.session("remux-1", "remux", 1), rt.session("play-1", "direct_play", 2), rt.session("hls-1", "transcode", 3)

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
	rt.checkSessions("while every session is served", remux, play, hls)

	for _, tr := range trackers {
		held[tr].play(ctx, true)
		held[tr].remux[0](ctx)
	}
	rt.checkSessions("in the gap after a direct play's request", remux, play, hls)

	rt.passWithRefresh(25 * time.Second)
	for _, tr := range trackers {
		tr.Touch(ctx, hls)
	}
	rt.checkSessions("25 seconds into the linger", remux, play, hls)

	rt.passWithRefresh(sessionTTL - 24*time.Second)
	rt.checkSessions("once the linger has ended", remux, hls)

	for _, tr := range trackers {
		held[tr].remux[1](ctx)
	}
	rt.checkSessions("after the last request of the remux ended", hls)

	rt.passWithRefresh(2*sessionTTL + refreshInt)
	rt.checkSessions("after the relay stopped")
}

// roundTrip runs one sequence of requests through a tracker that reports its
// records to a core, which writes them to its Redis as it ingests each
// report.
type roundTrip struct {
	t         *testing.T
	core      *miniredis.Miniredis
	coreRedis *redis.Client
	reporting *Tracker
	// started is when the sessions rt.session builds start counting from.
	started time.Time
}

const (
	roundTripNodeID   = 7
	roundTripNodeURL  = "http://proxy-a:8090"
	roundTripNodeName = "proxy-a"
)

func newRoundTrip(t *testing.T) *roundTrip {
	t.Helper()
	rt := &roundTrip{t: t, started: time.Now().Add(-time.Hour).UTC().Truncate(time.Second)}
	rt.core, rt.coreRedis = startMiniredis(t) // the core's Redis, written from reports
	rt.reporting = NewReportingTracker(roundTripNodeURL, roundTripNodeName, "proxy")
	return rt
}

func (rt *roundTrip) trackers() map[string]*Tracker {
	return map[string]*Tracker{"reporting tracker": rt.reporting}
}

// stores names the core's Redis by who wrote its records.
func (rt *roundTrip) stores() map[string]*redis.Client {
	return map[string]*redis.Client{"the core wrote from the report": rt.coreRedis}
}

// session builds the record of a session that started minutes after
// rt.started.
func (rt *roundTrip) session(id, kind string, minutes int) SessionInfo {
	at := rt.started.Add(time.Duration(minutes) * time.Minute)
	return SessionInfo{SessionID: id, NodeURL: roundTripNodeURL, NodeName: roundTripNodeName, Type: kind,
		StartedAt: at.Format(time.RFC3339), StartedAtUnixNano: at.UnixNano(), AuthUserID: 3, MediaFileID: 11}
}

// age lets d go by for the tracker and the core's Redis.
func (rt *roundTrip) age(d time.Duration) {
	for _, tr := range rt.trackers() {
		setBack(tr, d)
	}
	rt.core.FastForward(d)
}

// reportSessions has the core ingest the reporting tracker's sessions.
func (rt *roundTrip) reportSessions() {
	rt.t.Helper()
	sent := rt.reporting.ReportSnapshot()
	if err := IngestNodeSessions(rt.t.Context(), rt.coreRedis, roundTripNodeID, roundTripNodeURL, roundTripNodeName, sent.Sessions, time.Now()); err != nil {
		rt.t.Fatal(err)
	}
	sent.Acknowledge()
}

// passWithRefresh lets d go by with the refresh loop and the node's reports
// running.
func (rt *roundTrip) passWithRefresh(d time.Duration) {
	rt.t.Helper()
	ctx := rt.t.Context()
	for d > 0 {
		step := min(d, refreshInt)
		d -= step
		rt.age(step)
		for _, tr := range rt.trackers() {
			tr.refreshAll(ctx)
		}
		rt.reportSessions()
	}
}

// checkSessions fails the test unless the tracker counts and lists want, and
// ListAll reads want from the core's Redis.
func (rt *roundTrip) checkSessions(step string, want ...SessionInfo) {
	t := rt.t
	t.Helper()
	rt.reportSessions()
	sortNewestFirst(want)
	for name, tr := range rt.trackers() {
		if got := tr.ActiveCount(); got != len(want) {
			t.Fatalf("%s: %s counts %d sessions, want %d", step, name, got, len(want))
		}
		got := tr.ReportSnapshot().Sessions
		sortNewestFirst(got)
		if !slices.Equal(got, want) {
			t.Fatalf("%s: %s lists\n%+v\nwant\n%+v", step, name, got, want)
		}
	}
	for name, rdb := range rt.stores() {
		if got := listedSessions(t, rdb); !slices.Equal(got, want) {
			t.Fatalf("%s: ListAll of the records %s reads\n%+v\nwant\n%+v", step, name, got, want)
		}
	}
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

// A node's report dates each delivery by the record's age. A record is made
// under the throttle: one per session and deliveryWriteInterval, a media record counting as contact too. Its age must
// grow for as long as no report carrying it is acknowledged, and once one is,
// the record must not be sent again: the core keeps it for DeliveryWindow.
func TestReportListsADeliveryRecordUntilItIsAcknowledged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		trackers := map[string]*Tracker{
			"reporting tracker": NewReportingTracker("http://proxy-a", "proxy-a", "proxy"),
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

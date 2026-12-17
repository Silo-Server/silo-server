package nodesessions

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	// departedFor is how long a session that ended with a delivery record no
	// accepted report has carried stays in the reports, waiting for one. The
	// record is lost only when the core accepts no report for this long, which
	// is also how long a lingering or touched session has to get its last
	// record across before it leaves the count.
	departedFor = time.Minute
	// maxDeparted bounds the sessions kept that way. They only pile up while
	// the core accepts no report; past the bound a session that ends is not
	// kept, and its last record is lost.
	maxDeparted = 1000
)

// deliveryKinds are the kinds of delivery record, in the order a report lists
// a session's records.
var deliveryKinds = [...]string{DeliveryKindMedia, DeliveryKindContact}

// recordStore is where a Tracker sends its records for other processes to
// read. The Tracker decides every record and keeps the ones it still counts in
// memory, whatever the store: a store only carries them further.
type recordStore interface {
	// writeSessions sends one batch of session record writes, by session ID,
	// and reports whether the batch failed. The Tracker's flusher calls it
	// for one batch at a time (see queueWriteLocked).
	writeSessions(batch map[string]recordWrite) (failed bool)
	// writeDelivery sends one delivery record, written now. RecordDelivery
	// calls it off the request path, at most once per record and
	// deliveryWriteInterval.
	writeDelivery(record deliveryKey)
}

// redisStore writes the records to Redis, where the API servers read them
// (ListAll, RecentDeliveries): session records under the hash of the node's
// URL, delivery records under the playback session.
type redisStore struct {
	rdb      *redis.Client
	nodeHash string
}

// memoryStore is the store of a node without Redis. It keeps nothing of its
// own: the Tracker already holds every record it counts, the node sends those
// to the core in its reports (ReportSnapshot), and the core writes them where
// redisStore would have (IngestNodeSessions, IngestDeliveries). A Tracker
// sends it no writes, so it queues none and starts no goroutine for them.
type memoryStore struct{}

func (memoryStore) writeSessions(map[string]recordWrite) bool { return false }

func (memoryStore) writeDelivery(deliveryKey) {}

// NewReportingTracker creates a session tracker for a node that has no Redis
// and reports its records to the core. It counts, holds, lingers and expires
// sessions exactly as a tracker from NewTracker does, and records deliveries
// under the same throttle; the records stay in memory for ReportSnapshot. Call
// StartRefresh as for any tracker: it drops what has expired.
//
// A transcode node uses LocalTracker instead, which only keeps the sessions it
// is told to track. A proxy needs this one for the holds, lingers, touches and
// delivery records of the requests it serves.
func NewReportingTracker(nodeURL, nodeName, nodeType string) *Tracker {
	tr := newTracker(nodeURL, nodeName, nodeType)
	tr.store, tr.reports = memoryStore{}, true
	return tr
}

// departedSession is a session that ended while a delivery record of it had
// not reached the core.
type departedSession struct {
	record []byte
	at     time.Time
}

// departLocked keeps a session that just left the count in the reports while
// a delivery record of it is still to be reported. The core writes a delivery
// record only for a session the same report lists, and a request that is
// released ends its session at once, so without this a record written after
// the node's previous report would never be written by the core. The session
// stays listed, though no longer counted, until a report that carried it is
// acknowledged, for at most departedFor.
//
// A direct play that lingers and a session kept by Touch need no such help:
// they stay counted, and listed, for sessionTTL after their last request. The
// caller holds the lock.
func (tr *Tracker) departLocked(sessionID string, record []byte) {
	if !tr.reports || record == nil || len(tr.departed) >= maxDeparted || !tr.unreportedLocked(sessionID) {
		return
	}
	tr.departed[sessionID] = departedSession{record: record, at: time.Now()}
}

// unreportedLocked reports whether a delivery record of the session has not
// been carried by an accepted report. The caller holds the lock.
func (tr *Tracker) unreportedLocked(sessionID string) bool {
	for _, kind := range deliveryKinds {
		if stamp, ok := tr.delivered[deliveryKey{sessionID: sessionID, kind: kind}]; ok && !stamp.reported {
			return true
		}
	}
	return false
}

// SessionReport is what one report to the core carries from a Tracker: its
// session records and the delivery records of those sessions, read in one
// step, so the report never lists a delivery without its session.
type SessionReport struct {
	// Sessions holds the record of every session the tracker counts, and of
	// each session that ended with a delivery record still to report. The
	// sessions with a request in flight come first, then the others by how
	// recently the node served them.
	Sessions []SessionInfo
	// Deliveries holds the delivery records of Sessions that no accepted
	// report has carried, in the order of Sessions, each with its age.
	Deliveries []DeliveryRecord

	tracker *Tracker
	// entries is parallel to Sessions and stamps to Deliveries.
	entries []reportEntry
	stamps  []deliveryRef
}

// reportEntry is what a SessionReport remembers of one listed session.
type reportEntry struct {
	// deliveries is where the session's records end in Deliveries.
	deliveries int
	// departedAt is when the session ended; zero while it is counted.
	departedAt time.Time
}

// deliveryRef names the write of a delivery record that a report lists.
type deliveryRef struct {
	key deliveryKey
	at  time.Time
}

// reportRow is one session being gathered for a SessionReport, as read under
// the tracker's lock.
type reportRow struct {
	id     string
	record []byte
	// held says a request holds the session, or it was tracked outright.
	held bool
	// active is when the node last served the session: its last request, its
	// end, or its last delivery record.
	active     time.Time
	departedAt time.Time
	// unreported is the write of each kind's record still to be reported.
	unreported [len(deliveryKinds)]time.Time
}

// listedSession is a reportRow with its record decoded.
type listedSession struct {
	reportRow
	info SessionInfo
}

// ReportSnapshot returns the session and delivery records for the node's next
// report to the core, from a tracker with or without Redis.
//
// It lists the record of every session the tracker counts (see ActiveCount):
// a held or tracked session, a session kept by Touch until sessionTTL after
// its last request or delivery, and a session a lingering release kept until
// its linger ends. The core deletes the records of a node that its report no
// longer lists (IngestNodeSessions), so a reported record ends when the count
// does. A session that ended with a delivery record still to report is listed
// a little longer; see departLocked.
//
// A delivery record is listed only with its session, since the core drops any
// other, and only until a report carrying it is acknowledged: the core keeps a
// record for DeliveryWindow and only ever extends it, so one accepted report is
// enough. A record is the one a tracker with Redis writes at that moment, made
// under the same throttle, and carries its age.
//
// A record whose session ID the core would refuse is left out with its
// deliveries, since one such record fails the whole report; ListAll does not
// list a record without a session ID either.
func (tr *Tracker) ReportSnapshot() *SessionReport {
	now := time.Now()
	tr.mu.Lock()
	tr.reports = true
	rows := make([]reportRow, 0, len(tr.sessions)+len(tr.touched)+len(tr.departed))
	tr.countedRecordsLocked(now, func(id string, record []byte, _ time.Duration) {
		_, held := tr.sessions[id]
		rows = append(rows, reportRow{id: id, record: record, held: held, active: tr.touched[id]})
	})
	for id, gone := range tr.departed {
		if now.Sub(gone.at) > departedFor {
			delete(tr.departed, id)
			continue
		}
		rows = append(rows, reportRow{id: id, record: gone.record, active: gone.at, departedAt: gone.at})
	}
	// Two lookups per listed session, not a walk of the delivery map, which
	// also holds the records of every session served in the last
	// DeliveryWindow.
	for i := range rows {
		row := &rows[i]
		for k, kind := range deliveryKinds {
			stamp, ok := tr.delivered[deliveryKey{sessionID: row.id, kind: kind}]
			if !ok {
				continue
			}
			if stamp.at.After(row.active) {
				row.active = stamp.at
			}
			if !stamp.reported {
				row.unreported[k] = stamp.at
			}
		}
	}
	proofs := tr.listedProofsLocked(rows)
	tr.mu.Unlock()

	// A record is never changed once it is encoded, so it is decoded here,
	// off the lock the request path takes.
	listed := make([]listedSession, 0, len(rows))
	for i, row := range rows {
		session := listedSession{reportRow: row}
		if err := json.Unmarshal(row.record, &session.info); err != nil || validSessionID(session.info.SessionID) != nil {
			continue
		}
		session.info.DeliveryProof = proofs[i]
		listed = append(listed, session)
	}
	slices.SortFunc(listed, mostActiveFirst)

	report := &SessionReport{
		tracker:  tr,
		Sessions: make([]SessionInfo, 0, len(listed)),
		entries:  make([]reportEntry, 0, len(listed)),
	}
	for _, row := range listed {
		report.Sessions = append(report.Sessions, row.info)
		for k, kind := range deliveryKinds {
			at := row.unreported[k]
			if at.IsZero() {
				continue
			}
			report.Deliveries = append(report.Deliveries, DeliveryRecord{SessionID: row.id, Kind: kind, AgeMillis: max(now.Sub(at).Milliseconds(), 0)})
			report.stamps = append(report.stamps, deliveryRef{key: deliveryKey{sessionID: row.id, kind: kind}, at: at})
		}
		report.entries = append(report.entries, reportEntry{deliveries: len(report.Deliveries), departedAt: row.departedAt})
	}
	return report
}

// mostActiveFirst orders the sessions of a report so that one too large to
// send whole keeps the sessions the node is serving: those with a request in
// flight, then the others by how recently they were served. A session that
// started long ago is as likely to be playing as one that just started, so the
// start time only breaks ties.
func mostActiveFirst(a, b listedSession) int {
	if a.held != b.held {
		if a.held {
			return -1
		}
		return 1
	}
	if c := b.active.Compare(a.active); c != 0 {
		return c
	}
	if c := startedAt(b.info).Compare(startedAt(a.info)); c != 0 {
		return c
	}
	return strings.Compare(a.id, b.id)
}

// Limit returns the report cut down to its first n sessions and their
// delivery records, for a report that cannot carry them all. The sessions it
// leaves out keep their records for a later report.
func (r *SessionReport) Limit(n int) *SessionReport {
	if n >= len(r.Sessions) {
		return r
	}
	n = max(n, 0)
	end := 0
	if n > 0 {
		end = r.entries[n-1].deliveries
	}
	return &SessionReport{
		Sessions: r.Sessions[:n], Deliveries: r.Deliveries[:end],
		tracker: r.tracker, entries: r.entries[:n], stamps: r.stamps[:end],
	}
}

// Acknowledge tells the tracker that the core accepted a report carrying r.
// The delivery records r lists are not reported again, unless they were
// written again since, and a session that had ended leaves the reports once
// all its records are across. A report that failed is simply not
// acknowledged: the next one lists the same records with their new ages.
func (r *SessionReport) Acknowledge() {
	tr := r.tracker
	if tr == nil {
		return
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	for _, ref := range r.stamps {
		if stamp, ok := tr.delivered[ref.key]; ok && !stamp.reported && stamp.at.Equal(ref.at) {
			stamp.reported = true
			tr.delivered[ref.key] = stamp
		}
	}
	for i, entry := range r.entries {
		if entry.departedAt.IsZero() {
			continue
		}
		id := r.Sessions[i].SessionID
		if gone, ok := tr.departed[id]; ok && gone.at.Equal(entry.departedAt) && !tr.unreportedLocked(id) {
			delete(tr.departed, id)
		}
	}
}

// Snapshot returns the sessions of ReportSnapshot, for a caller that reports
// no delivery records.
func (tr *Tracker) Snapshot() []SessionInfo {
	return tr.ReportSnapshot().Sessions
}

// DeliverySnapshot returns the delivery records of ReportSnapshot. A report
// built from it and a separate Snapshot cannot be acknowledged, so it lists
// each record for as long as its session is listed and an ended session for
// departedFor, and a session that starts between the two calls has its
// records without its session. A report should be built from ReportSnapshot.
func (tr *Tracker) DeliverySnapshot() []DeliveryRecord {
	return tr.ReportSnapshot().Deliveries
}

// noteProofLocked keeps proof as the latest delivery proof of sessionID, on a
// tracker that reports (see SessionInfo.DeliveryProof). A request without
// one keeps the one before. The caller holds the lock.
func (tr *Tracker) noteProofLocked(sessionID, proof string) {
	if proof == "" || !tr.reports {
		return
	}
	tr.proofs[sessionID] = proof
}

// listedProofsLocked returns the delivery proof of each row, parallel to
// rows, and forgets the proofs of sessions the report no longer lists. The
// caller holds the lock.
func (tr *Tracker) listedProofsLocked(rows []reportRow) []string {
	proofs := make([]string, len(rows))
	if len(tr.proofs) == 0 {
		return proofs
	}
	listed := make(map[string]struct{}, len(rows))
	for i, row := range rows {
		proofs[i] = tr.proofs[row.id]
		listed[row.id] = struct{}{}
	}
	for id := range tr.proofs {
		if _, ok := listed[id]; !ok {
			delete(tr.proofs, id)
		}
	}
	return proofs
}

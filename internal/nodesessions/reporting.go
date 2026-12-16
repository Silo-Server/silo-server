package nodesessions

import (
	"cmp"
	"encoding/json"
	"slices"
	"time"

	"github.com/redis/go-redis/v9"
)

// deliveryReportFor is how long DeliverySnapshot lists a delivery record after
// the delivery it records. A node reports every second and is not told which
// reports arrived, so each record is sent in every report for this long: it
// reaches the core unless all of them fail. It is no shorter than
// deliveryWriteInterval, so a session that is still being served, whose record
// is renewed at that interval, is in every report.
const deliveryReportFor = time.Minute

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
// to the core in its reports (Snapshot, DeliverySnapshot), and the core writes
// them where redisStore would have (IngestNodeSessions, IngestDeliveries). Its
// writes therefore settle at once.
type memoryStore struct{}

func (memoryStore) writeSessions(map[string]recordWrite) bool { return false }

func (memoryStore) writeDelivery(deliveryKey) {}

// NewReportingTracker creates a session tracker for a node that has no Redis
// and reports its records to the core. It counts, holds, lingers and expires
// sessions exactly as a tracker from NewTracker does, and records deliveries
// under the same throttle; the records stay in memory for Snapshot and
// DeliverySnapshot. Call StartRefresh as for any tracker: it drops what has
// expired.
//
// A transcode node uses LocalTracker instead, which only keeps the sessions it
// is told to track. A proxy needs this one for the holds, lingers, touches and
// delivery records of the requests it serves.
func NewReportingTracker(nodeURL, nodeName, nodeType string) *Tracker {
	tr := newTracker(nodeURL, nodeName, nodeType)
	tr.store = memoryStore{}
	return tr
}

// Snapshot returns the record of every session the tracker counts (see
// ActiveCount), newest first like LocalTracker.Snapshot, for the node's report
// to the core. These are the records a tracker with Redis keeps there, so both
// kinds of tracker list the same ones: a held or tracked session, a session
// kept by Touch until sessionTTL after its last Touch, and a session a
// lingering release kept until its linger ends. The core deletes the records
// of a node that its report no longer lists (IngestNodeSessions), so a
// reported record ends when the count does.
//
// A record whose session ID the core would refuse is left out, since one such
// record fails the whole report; ListAll does not list a record without a
// session ID either.
func (tr *Tracker) Snapshot() []SessionInfo {
	now := time.Now()
	tr.mu.Lock()
	records := make([][]byte, 0, len(tr.sessions)+len(tr.touched))
	tr.countedRecordsLocked(now, func(_ string, record []byte, _ time.Duration) {
		records = append(records, record)
	})
	tr.mu.Unlock()

	// A record is never changed once it is encoded, so it can be read here,
	// off the lock the request path takes.
	sessions := make([]SessionInfo, 0, len(records))
	for _, record := range records {
		var info SessionInfo
		if err := json.Unmarshal(record, &info); err != nil || validSessionID(info.SessionID) != nil {
			continue
		}
		sessions = append(sessions, info)
	}
	sortNewestFirst(sessions)
	return sessions
}

// DeliverySnapshot returns the delivery records RecordDelivery made in the
// last deliveryReportFor, newest first, each with its age now, for the node's
// report to the core. A record is the one a tracker with Redis writes at that
// moment: it is made under the same throttle, so a session that is being
// served has one media or contact record per deliveryWriteInterval, whose age
// grows until the next. The core writes each with the lifetime it has left
// (IngestDeliveries) and only ever extends a record, so listing a record in
// several reports is harmless.
func (tr *Tracker) DeliverySnapshot() []DeliveryRecord {
	now := time.Now()
	tr.mu.Lock()
	records := make([]DeliveryRecord, 0, len(tr.delivered))
	for key, last := range tr.delivered {
		age := now.Sub(last)
		// The core refuses a report with a session ID that cannot key a record.
		if age >= deliveryReportFor || len(key.sessionID) > maxSessionIDLen {
			continue
		}
		records = append(records, DeliveryRecord{SessionID: key.sessionID, Kind: key.kind, AgeMillis: max(age.Milliseconds(), 0)})
	}
	tr.mu.Unlock()
	slices.SortFunc(records, func(a, b DeliveryRecord) int {
		return cmp.Or(cmp.Compare(a.AgeMillis, b.AgeMillis), cmp.Compare(a.SessionID, b.SessionID), cmp.Compare(a.Kind, b.Kind))
	})
	return records
}

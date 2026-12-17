package nodesessions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	keyPrefix  = "silo:sessions:"
	sessionTTL = 60 * time.Second
	refreshInt = 30 * time.Second
	// recordWriteTimeout bounds one batch of session record writes.
	recordWriteTimeout = 2 * time.Second
	// failedBatchPause is how long the flusher waits after a failed batch
	// before it sends the next. A batch that timed out was abandoned with its
	// connection, but its commands may already be on their way and can still
	// reach Redis; the pause lets such a late write land before the writes
	// that must follow it.
	failedBatchPause = 2 * time.Second
	// maxWriteRetries is how many times a write from a failed batch is sent
	// again when nothing newer replaced it.
	maxWriteRetries = 3
)

// SessionInfo represents an active streaming session stored in Redis.
type SessionInfo struct {
	SessionID         string `json:"session_id"`
	NodeURL           string `json:"node_url"`
	NodeName          string `json:"node_name"`
	UserID            string `json:"user_id,omitempty"`
	MediaItemID       string `json:"media_item_id,omitempty"`
	MediaTitle        string `json:"media_title,omitempty"`
	Type              string `json:"type"` // "direct_play", "remux", "transcode", "download_prepare", "download", "theme_audio"
	CodecVideo        string `json:"codec_video,omitempty"`
	CodecAudio        string `json:"codec_audio,omitempty"`
	Resolution        string `json:"resolution,omitempty"`
	HWAccel           string `json:"hw_accel,omitempty"`
	ToneMapMode       string `json:"tone_map_mode,omitempty"`
	StartedAt         string `json:"started_at"`
	StartedAtUnixNano int64  `json:"started_at_unix_nano,omitempty"`
	StartedAtSource   string `json:"started_at_source,omitempty"`

	// AuthUserID / ProfileID / MediaFileID are the numeric ownership keys the
	// node copies from the verified stream token. They enrich the live admin
	// "active streams" view (served by SCANning these records) so it can answer
	// *who* is watching *what* on each node, not just session id + node + type;
	// the string UserID/MediaItemID/MediaTitle fields remain the display labels.
	AuthUserID  int    `json:"auth_user_id,omitempty"`
	ProfileID   string `json:"profile_id,omitempty"`
	MediaFileID int    `json:"media_file_id,omitempty"`

	// StreamEndSeconds is where an encoded transcode's media ends, once a
	// run of it read the source to the end. A node fills it in each report,
	// and the core lowers the file's stored duration to it
	// (playback.StreamEndRecorder).
	StreamEndSeconds float64 `json:"stream_end_seconds,omitempty"`
	// StreamPlannedSeconds is the stored duration that transcode was planned
	// with; the core lowers the duration only while it is still this.
	StreamPlannedSeconds float64 `json:"stream_planned_seconds,omitempty"`

	// DeliveryProof is the core's proof that the session was assigned to the
	// reporting proxy: the delivery proof of the grant or stream token the
	// proxy last served it under. A proxy's report carries it so the core
	// writes the session's delivery records only for the proxy it assigned
	// the session to. It is never stored: a Tracker keeps it beside the
	// record and adds it only to the reports it builds (ReportSnapshot), and
	// the core drops it before it writes the record (IngestNodeSessions).
	DeliveryProof string `json:"delivery_proof,omitempty"`
}

// Tracker manages the session lifecycle of a single node. It keeps every
// session it counts, and the record of each, in memory, and sends each change
// of a record to its store: Redis (NewTracker), or nowhere for a node that
// reports its records to the core instead (NewReportingTracker).
// ReportSnapshot lists the records in either case.
type Tracker struct {
	// store is where the records go; nil turns the tracker off.
	store recordStore
	// writes says the store takes writes. A memoryStore takes none, so
	// nothing is queued and no goroutine is started for it.
	writes   bool
	nodeURL  string
	nodeName string
	nodeType string
	nodeHash string // first 8 chars of SHA-256 of nodeURL

	mu          sync.Mutex
	sessions    map[string]*trackedSession    // active sessions by ID
	touched     map[string]time.Time          // ephemeral sessions by last-activity time
	delivered   map[deliveryKey]deliveryStamp // last write of each delivery record
	recentMedia map[string]*recentMedia       // media segments served last, by playback session
	lingering   map[string][]byte             // record of a session in touched by a lingering release
	touchedRecs map[string][]byte             // record the first Touch wrote for a session in touched
	// departed holds the sessions that ended with a delivery record no
	// accepted report has carried yet, until one does (see departLocked).
	// Nothing is added before the first ReportSnapshot.
	departed map[string]departedSession
	reports  bool
	// proofs holds the latest delivery proof of each session a reporting
	// tracker lists (see SessionInfo.DeliveryProof).
	proofs map[string]string

	// pending is the latest write of each session record that is not sent yet,
	// by session ID. One flusher sends them, so requests never wait on Redis.
	pending map[string]recordWrite
	// flushing is set while the flusher goroutine runs.
	flushing bool
	// queued numbers the writes in the order they were queued. Every write
	// numbered up to settled has been sent, replaced by a newer write that was
	// sent, or given up on. progress is closed and replaced when settled grows.
	queued, settled uint64
	progress        chan struct{}

	// deliveryWrites counts RecordDelivery's Redis writes in flight, so a test
	// can wait for them.
	deliveryWrites sync.WaitGroup
}

// trackedSession counts the in-flight requests holding one session. A session
// registered with Track and never held has holds == 0 and ends only through
// Remove or Cleanup. record is the latest Redis record a hold wrote, which the
// refresh loop writes back for held sessions.
type trackedSession struct {
	holds  int
	record []byte
	// delivered is set when a lingering hold on this session reported that its
	// request delivered media. The last release then lingers, whichever
	// request it belongs to.
	delivered bool
	// plain says the latest hold on the session was a plain Hold: the session
	// is on a transport whose requests span the stream, so its last release
	// ends it. A lingering hold taken after it makes the session a direct play
	// again.
	plain bool
}

// NewTracker creates a session tracker for the given node that writes its
// records to Redis. rdb may be nil, in which case all operations are no-ops.
func NewTracker(rdb *redis.Client, nodeURL, nodeName, nodeType string) *Tracker {
	tr := newTracker(nodeURL, nodeName, nodeType)
	if rdb != nil {
		tr.store, tr.writes = redisStore{rdb: rdb, nodeHash: tr.nodeHash}, true
	}
	return tr
}

// newTracker returns a tracker with no store.
func newTracker(nodeURL, nodeName, nodeType string) *Tracker {
	h := sha256.Sum256([]byte(nodeURL))
	return &Tracker{
		nodeURL:     nodeURL,
		nodeName:    nodeName,
		nodeType:    nodeType,
		nodeHash:    hex.EncodeToString(h[:4]), // 8 hex chars
		sessions:    make(map[string]*trackedSession),
		touched:     make(map[string]time.Time),
		touchedRecs: make(map[string][]byte),
		delivered:   make(map[deliveryKey]deliveryStamp),
		recentMedia: make(map[string]*recentMedia),
		lingering:   make(map[string][]byte),
		departed:    make(map[string]departedSession),
		proofs:      make(map[string]string),
		pending:     make(map[string]recordWrite),
		progress:    make(chan struct{}),
	}
}

// redisKey returns the full Redis key for a session.
func (tr *Tracker) redisKey(sessionID string) string {
	return sessionKey(tr.nodeHash, sessionID)
}

// sessionKey is the Redis key of a session record a Tracker writes: the node's
// hash, then the session ID.
func sessionKey(nodeHash, sessionID string) string {
	return keyPrefix + nodeHash + ":" + sessionID
}

// NodeHash returns the node's hash prefix used in Redis keys.
func (tr *Tracker) NodeHash() string {
	return tr.nodeHash
}

// NodeURL returns the node's URL.
func (tr *Tracker) NodeURL() string {
	return tr.nodeURL
}

// NodeName returns the node's display name.
func (tr *Tracker) NodeName() string {
	return tr.nodeName
}

// ActiveCount returns the number of active sessions tracked by this node,
// including ephemeral sessions touched within the session TTL.
func (tr *Tracker) ActiveCount() int {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	now := time.Now()
	count := len(tr.sessions)
	for id, last := range tr.touched {
		if _, dup := tr.sessions[id]; dup {
			continue
		}
		if now.Sub(last) <= sessionTTL {
			count++
		}
	}
	return count
}

// Track registers an active session in Redis with a TTL.
func (tr *Tracker) Track(ctx context.Context, info SessionInfo) {
	if tr.store == nil {
		return
	}
	data, err := json.Marshal(info)
	if err != nil {
		slog.DebugContext(ctx, "session track marshal failed", "component", "nodesessions", "error", err)
		return
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	entry, ok := tr.sessions[info.SessionID]
	if !ok {
		entry = &trackedSession{}
		tr.sessions[info.SessionID] = entry
	}
	entry.record = data
	delete(tr.departed, info.SessionID)
	tr.queueWriteLocked(info.SessionID, setRecord(data, sessionTTL, "track"))
}

// Hold registers one in-flight request for a session and returns the func
// that ends it. Overlapping requests for the same session, such as a HEAD
// probe or a second range request while a GET plays, each take a hold, and the
// session stays tracked until the last one is released. Remove and Cleanup
// still end the session outright; a hold taken before them releases as a
// no-op. Calling the returned func more than once has no further effect.
//
// Neither Hold nor its release waits on Redis: they change the session in
// memory and queue its record's write (see queueWriteLocked). The contexts
// are not used for the write, which outlives the request.
func (tr *Tracker) Hold(_ context.Context, info SessionInfo) func(context.Context) {
	entry := tr.hold(info, false)
	if entry == nil {
		return func(context.Context) {}
	}
	var once sync.Once
	return func(context.Context) {
		once.Do(func() { tr.release(info.SessionID, entry, false) })
	}
}

// HoldLingering is Hold for requests that arrive as a series with gaps between
// them, such as the range requests of one direct-play stream. The returned
// func takes whether the request delivered media. When any request holding the
// session did, the last release keeps the session counted for sessionTTL, and
// its record alive until then, so a gap between requests does not end the
// session. When none did, the last release adds no linger: it ends the
// session, unless an earlier linger is still running, which it leaves as it
// was. A plain Hold for the session ends a running linger: the session moved
// to another transport, whose own hold carries it. While holds of both kinds
// overlap, the latest one decides which the session is. The first Touch for the
// session after a lingering release writes its own record. Like Hold, it does
// not wait on Redis.
func (tr *Tracker) HoldLingering(_ context.Context, info SessionInfo) func(ctx context.Context, delivered bool) {
	entry := tr.hold(info, true)
	if entry == nil {
		return func(context.Context, bool) {}
	}
	var once sync.Once
	return func(_ context.Context, delivered bool) {
		once.Do(func() { tr.release(info.SessionID, entry, delivered) })
	}
}

// hold registers one in-flight request for the session and queues its
// record's write. It returns nil when the tracker is off.
func (tr *Tracker) hold(info SessionInfo, lingering bool) *trackedSession {
	if tr.store == nil {
		return nil
	}
	proof := info.DeliveryProof
	info.DeliveryProof = ""
	data, _ := json.Marshal(info) // SessionInfo holds only strings and ints
	tr.mu.Lock()
	tr.noteProofLocked(info.SessionID, proof)
	entry, ok := tr.sessions[info.SessionID]
	if !ok {
		entry = &trackedSession{}
		tr.sessions[info.SessionID] = entry
	}
	entry.holds++
	entry.record = data
	entry.plain = !lingering
	delete(tr.departed, info.SessionID)
	if !lingering {
		entry.delivered = false
		if _, lingers := tr.lingering[info.SessionID]; lingers {
			delete(tr.lingering, info.SessionID)
			delete(tr.touched, info.SessionID)
			delete(tr.touchedRecs, info.SessionID)
		}
	}
	tr.queueWriteLocked(info.SessionID, setRecord(data, sessionTTL, "hold"))
	tr.mu.Unlock()
	return entry
}

// release drops one hold and ends the session when it was the last one. When
// the session is a direct play (its latest hold was a lingering one) and a
// request holding it delivered media, the last release moves it to the touched
// set instead, and its record expires when its count does.
func (tr *Tracker) release(sessionID string, entry *trackedSession, delivered bool) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.sessions[sessionID] != entry {
		// Remove or Cleanup already ended the session this hold belonged to.
		return
	}
	if delivered {
		entry.delivered = true
	}
	entry.holds--
	if entry.holds > 0 {
		return
	}
	delete(tr.sessions, sessionID)
	if record, ttl, ok := tr.lingerAfterLocked(sessionID, entry); ok {
		tr.queueWriteLocked(sessionID, setRecord(record, ttl, "linger"))
		return
	}
	tr.forgetTouchedLocked(sessionID)
	tr.departLocked(sessionID, entry.record)
	tr.queueWriteLocked(sessionID, deleteRecord("release"))
}

// lingerAfterLocked reports whether a session whose last hold was just
// released lingers, with the record to keep and for how long. A direct play
// that delivered media starts a new linger. One that delivered nothing leaves
// an earlier linger as it was: its hold gave the record a full TTL, which goes
// back to the time that linger has left. The caller holds the lock.
func (tr *Tracker) lingerAfterLocked(sessionID string, entry *trackedSession) ([]byte, time.Duration, bool) {
	if entry.plain {
		return nil, 0, false
	}
	if entry.delivered {
		tr.touched[sessionID] = time.Now()
		tr.lingering[sessionID] = entry.record
		delete(tr.touchedRecs, sessionID)
		return entry.record, sessionTTL, true
	}
	record, lingers := tr.lingering[sessionID]
	left := sessionTTL - time.Since(tr.touched[sessionID])
	if !lingers || left <= 0 {
		return nil, 0, false
	}
	return record, left, true
}

// Touch registers or refreshes an ephemeral session that has no explicit end,
// such as HLS manifest/segment fetches flowing through a proxy. The session is
// written to Redis on first touch and drops out of the active count after
// sessionTTL without further touches (pruned by the refresh loop).
func (tr *Tracker) Touch(ctx context.Context, info SessionInfo) {
	if tr.store == nil {
		return
	}
	proof := info.DeliveryProof
	info.DeliveryProof = ""
	tr.mu.Lock()
	defer tr.mu.Unlock()
	// Every Touch keeps the proof, though only the first writes the record:
	// a proof lapses with the credential it came with.
	tr.noteProofLocked(info.SessionID, proof)
	_, known := tr.touched[info.SessionID]
	if _, lingered := tr.lingering[info.SessionID]; lingered {
		// The record in Redis is the lingering release's, not this Touch's.
		known = false
		delete(tr.lingering, info.SessionID)
	}
	tr.touched[info.SessionID] = time.Now()
	if known {
		return
	}
	// Only a session's first Touch writes, so the record is encoded here, under
	// the lock: its write has to be queued in the same step as the change.
	data, err := json.Marshal(info)
	if err != nil {
		slog.DebugContext(ctx, "session touch marshal failed", "component", "nodesessions", "error", err)
		return
	}
	tr.touchedRecs[info.SessionID] = data
	delete(tr.departed, info.SessionID)
	tr.queueWriteLocked(info.SessionID, setRecord(data, sessionTTL, "touch"))
}

// Remove deletes a session from Redis and the in-memory set, regardless of
// any holds on it. The delete is queued behind the session's earlier writes.
func (tr *Tracker) Remove(_ context.Context, sessionID string) {
	if tr.store == nil {
		return
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	record := tr.lingering[sessionID]
	if record == nil {
		record = tr.touchedRecs[sessionID]
	}
	if entry, ok := tr.sessions[sessionID]; ok {
		record = entry.record
	}
	delete(tr.sessions, sessionID)
	tr.forgetTouchedLocked(sessionID)
	tr.departLocked(sessionID, record)
	tr.queueWriteLocked(sessionID, deleteRecord("remove"))
}

// Cleanup deletes all session keys for this node. Called on graceful shutdown,
// it replaces the queued write of each session it ends with a delete and
// waits, until ctx ends, for those deletes to be sent. Writes queued after it
// do not hold it up.
func (tr *Tracker) Cleanup(ctx context.Context) {
	if tr.store == nil {
		return
	}
	tr.mu.Lock()
	for id := range tr.sessions {
		tr.queueWriteLocked(id, deleteRecord("cleanup"))
	}
	for id := range tr.touched {
		tr.queueWriteLocked(id, deleteRecord("cleanup"))
	}
	tr.sessions = make(map[string]*trackedSession)
	tr.touched = make(map[string]time.Time)
	tr.lingering = make(map[string][]byte)
	tr.touchedRecs = make(map[string][]byte)
	// Delivery records stay where they went, in Redis or in the reports sent
	// so far: the deliveries happened, and the records expire on their own
	// within DeliveryWindow.
	tr.delivered = make(map[deliveryKey]deliveryStamp)
	tr.departed = make(map[string]departedSession)
	upTo := tr.queued
	tr.mu.Unlock()

	if upTo > 0 {
		tr.waitSettled(ctx, upTo)
	}
}

// StartRefresh starts a background goroutine that refreshes TTLs for all
// active sessions every 30 seconds. Stops when ctx is cancelled.
func (tr *Tracker) StartRefresh(ctx context.Context) {
	if tr.store == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(refreshInt)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				tr.refreshAll(ctx)
			}
		}
	}()
}

// refreshAll writes the record of every active session again, so a record
// that went missing or was overwritten while the session goes on (a failed
// write, a write that landed out of order after a failed batch, or a Redis
// that lost it) is right again within a refresh interval. A held or tracked
// session gets a full TTL, a session kept by Touch gets the record its first
// Touch wrote with a full TTL, and a lingering session gets its record with
// the time its linger has left. A refresh write never replaces a write that is
// still queued: that write is the tracker's latest decision for the record.
func (tr *Tracker) refreshAll(_ context.Context) {
	now := time.Now()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	for id, last := range tr.touched {
		if now.Sub(last) > sessionTTL {
			// Idle ephemeral session: stop refreshing and let the Redis
			// key expire on its own.
			tr.forgetTouchedLocked(id)
		}
	}
	tr.countedRecordsLocked(now, func(id string, record []byte, ttl time.Duration) {
		tr.queueWriteLocked(id, refreshRecord(record, ttl))
	})
	tr.pruneDeliveredLocked(now)
}

// countedRecordsLocked calls yield with the record of every session the
// tracker counts at now (see ActiveCount) and how long that record is to
// live: a full TTL for a held, tracked or touched session, and the time its
// linger has left for a lingering one. These are the records refresh writes
// again and Snapshot lists. The caller holds the lock; yield must not change
// the session maps.
func (tr *Tracker) countedRecordsLocked(now time.Time, yield func(id string, record []byte, ttl time.Duration)) {
	for id, entry := range tr.sessions {
		if entry.record != nil {
			yield(id, entry.record, sessionTTL)
		}
	}
	for id, last := range tr.touched {
		idle := now.Sub(last)
		if idle > sessionTTL {
			continue
		}
		if _, dup := tr.sessions[id]; dup {
			continue
		}
		if record, lingers := tr.lingering[id]; lingers {
			// A full TTL here would keep a stopped play listed after the
			// node stopped counting it.
			yield(id, record, sessionTTL-idle)
			continue
		}
		if record, ok := tr.touchedRecs[id]; ok {
			yield(id, record, sessionTTL)
		}
	}
}

// forgetTouchedLocked drops a session from the touched set. The caller holds
// the lock.
func (tr *Tracker) forgetTouchedLocked(sessionID string) {
	delete(tr.touched, sessionID)
	delete(tr.lingering, sessionID)
	delete(tr.touchedRecs, sessionID)
}

// recordWrite is one queued write of a session record: a SET of record that
// expires at expires, or a DEL when record is nil. refresh marks a refresh's
// write, which never replaces a queued one.
type recordWrite struct {
	record  []byte
	expires time.Time
	refresh bool
	// cause names what queued the write, for the log of a failed one.
	cause string
	// seq is the write's number in queue order; retries counts how many times
	// it was sent again after a failed batch.
	seq     uint64
	retries int
}

func setRecord(record []byte, ttl time.Duration, cause string) recordWrite {
	return recordWrite{record: record, expires: time.Now().Add(ttl), cause: cause}
}

func deleteRecord(cause string) recordWrite {
	return recordWrite{cause: cause}
}

func refreshRecord(record []byte, ttl time.Duration) recordWrite {
	w := setRecord(record, ttl, "refresh")
	w.refresh = true
	return w
}

// queueWriteLocked queues w as the next write of sessionID's record. The
// caller holds the lock and has just changed the session, so the queue holds
// each record's writes in the order the tracker changed the session, and only
// the latest one is kept: a write that is not sent yet is replaced by a newer
// one rather than sent after it. A refresh's write never replaces a queued
// SET or DEL, which already decide the record.
//
// One flusher goroutine sends the queue as pipelined batches, one batch at a
// time, so while Redis answers, a record's writes reach it in the order the
// tracker decided them. A batch that fails can still reach Redis late on its
// abandoned connection, so the flusher pauses for failedBatchPause before the
// next batch, and sends a failed write again when nothing newer replaced it.
// A write that arrives later than that pause can still land out of order. The
// next refresh writes the record of every session the tracker still counts
// again, so such a record is wrong for at most one refresh interval, and the
// record of a session that ended expires within sessionTTL. The flusher
// starts with the first queued write and exits once the queue is empty.
// Memory is bounded by one queued write per session.
//
// A new session's first record is sent at once unless a batch is already in
// flight, in which case it goes with the next batch, about one Redis round trip
// later. Readers of these records (the admin active-streams view and stream
// telemetry parity) already accept records that are up to a refresh interval
// stale, and the node's own count (ActiveCount) changes at once.
//
// A tracker whose store takes no writes queues nothing: its records leave in
// the node's reports.
func (tr *Tracker) queueWriteLocked(sessionID string, w recordWrite) {
	if !tr.writes {
		return
	}
	if w.refresh {
		if _, queued := tr.pending[sessionID]; queued {
			return
		}
	}
	tr.queued++
	w.seq = tr.queued
	tr.pending[sessionID] = w
	if !tr.flushing {
		tr.flushing = true
		go tr.flushWrites()
	}
}

// flushWrites sends the queued writes until none is left.
func (tr *Tracker) flushWrites() {
	for {
		tr.mu.Lock()
		if len(tr.pending) == 0 {
			tr.flushing = false
			tr.mu.Unlock()
			return
		}
		batch := tr.pending
		tr.pending = make(map[string]recordWrite, len(batch))
		tr.mu.Unlock()

		failed := tr.store.writeSessions(batch)
		tr.finishBatch(batch, failed)
		if failed {
			time.Sleep(failedBatchPause)
		}
	}
}

// finishBatch queues again the writes of a failed batch that nothing newer
// replaced, then records how far the queue has settled.
func (tr *Tracker) finishBatch(batch map[string]recordWrite, failed bool) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	var last uint64
	for id, w := range batch {
		last = max(last, w.seq)
		if !failed || w.retries >= maxWriteRetries {
			continue
		}
		if _, newer := tr.pending[id]; newer {
			continue
		}
		// With nothing newer queued, this write is still what the tracker
		// decided for the record.
		w.retries++
		tr.pending[id] = w
	}
	settled := last
	for _, w := range tr.pending {
		if w.seq <= settled {
			settled = w.seq - 1
		}
	}
	if settled > tr.settled {
		tr.settled = settled
		close(tr.progress)
		tr.progress = make(chan struct{})
	}
}

// writeSessions sends one batch of record writes in one pipeline, logs each
// write that failed, and reports whether the batch failed.
func (s redisStore) writeSessions(batch map[string]recordWrite) bool {
	ctx, cancel := context.WithTimeout(context.Background(), recordWriteTimeout)
	defer cancel()
	now := time.Now()
	ids := make([]string, 0, len(batch))
	pipe := s.rdb.Pipeline()
	for id, w := range batch {
		ids = append(ids, id)
		key := sessionKey(s.nodeHash, id)
		switch ttl := w.expires.Sub(now); {
		case w.record != nil && ttl > 0:
			pipe.Set(ctx, key, w.record, ttl)
		default:
			// A record whose time ran out while it waited is deleted, like
			// one that ended.
			pipe.Del(ctx, key)
		}
	}
	cmds, err := pipe.Exec(ctx)
	if err == nil {
		return false
	}
	logged := false
	for i, cmd := range cmds {
		if cmdErr := cmd.Err(); cmdErr != nil {
			logged = true
			slog.Debug("session record write failed", "component", "nodesessions", "cause", batch[ids[i]].cause, "error", cmdErr, "session", ids[i])
		}
	}
	if !logged {
		slog.Debug("session record batch failed", "component", "nodesessions", "error", err, "writes", len(ids))
	}
	return true
}

// waitWrites waits until no queued write is left unsettled, including writes
// queued while it waits, or ctx ends.
func (tr *Tracker) waitWrites(ctx context.Context) {
	tr.waitSettled(ctx, 0)
}

// waitSettled waits until the writes numbered up to upTo have settled, or ctx
// ends. An upTo of 0 waits for every write queued by then.
func (tr *Tracker) waitSettled(ctx context.Context, upTo uint64) {
	for {
		tr.mu.Lock()
		target := upTo
		if target == 0 {
			target = tr.queued
		}
		if tr.settled >= target {
			tr.mu.Unlock()
			return
		}
		progress := tr.progress
		tr.mu.Unlock()
		select {
		case <-progress:
		case <-ctx.Done():
			return
		}
	}
}

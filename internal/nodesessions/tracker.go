package nodesessions

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"
)

const (
	// keyPrefix is the prefix of the session records the core writes from
	// nodes' reports (IngestNodeSessions) and ListAll reads.
	keyPrefix = "silo:sessions:"
	// sessionTTL is how long a session stays counted after its last request
	// when nothing holds it, and the lifetime of a record the core writes.
	sessionTTL = 60 * time.Second
	// refreshInt is how often a tracker drops what has expired.
	refreshInt = 30 * time.Second
)

// SessionInfo is the record of an active streaming session: what a node
// reports to the core, and what the core stores in Redis.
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
}

// Tracker manages the session lifecycle of a single proxy. It keeps every
// session it counts, and the record of each, in memory; ReportSnapshot lists
// them for the node's reports to the core, which writes them where the API
// servers read them (IngestNodeSessions, IngestDeliveries). A Tracker has no
// Redis client and does no I/O.
type Tracker struct {
	nodeURL  string
	nodeName string
	nodeType string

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
}

// trackedSession counts the in-flight requests holding one session. A session
// registered with Track and never held has holds == 0 and ends only through
// Remove or Cleanup. record is the session's latest record.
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

// Track registers an active session, which stays counted until Remove or
// Cleanup.
func (tr *Tracker) Track(ctx context.Context, info SessionInfo) {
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
}

// Hold registers one in-flight request for a session and returns the func
// that ends it. Overlapping requests for the same session, such as a HEAD
// probe or a second range request while a GET plays, each take a hold, and the
// session stays tracked until the last one is released. Remove and Cleanup
// still end the session outright; a hold taken before them releases as a
// no-op. Calling the returned func more than once has no further effect.
//
// Neither Hold nor its release does I/O: they change the session in memory.
func (tr *Tracker) Hold(_ context.Context, info SessionInfo) func(context.Context) {
	entry := tr.hold(info, false)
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
// session after a lingering release keeps its own record.
func (tr *Tracker) HoldLingering(_ context.Context, info SessionInfo) func(ctx context.Context, delivered bool) {
	entry := tr.hold(info, true)
	var once sync.Once
	return func(_ context.Context, delivered bool) {
		once.Do(func() { tr.release(info.SessionID, entry, delivered) })
	}
}

// hold registers one in-flight request for the session.
func (tr *Tracker) hold(info SessionInfo, lingering bool) *trackedSession {
	data, _ := json.Marshal(info) // SessionInfo holds only strings and ints
	tr.mu.Lock()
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
	tr.mu.Unlock()
	return entry
}

// release drops one hold and ends the session when it was the last one. When
// the session is a direct play (its latest hold was a lingering one) and a
// request holding it delivered media, the last release moves it to the touched
// set instead, where it stays counted for sessionTTL.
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
	if tr.lingerAfterLocked(sessionID, entry) {
		return
	}
	tr.forgetTouchedLocked(sessionID)
	tr.departLocked(sessionID, entry.record)
}

// lingerAfterLocked reports whether a session whose last hold was just
// released lingers. A direct play that delivered media starts a new linger.
// One that delivered nothing leaves an earlier linger as it was, with the
// time it has left. The caller holds the lock.
func (tr *Tracker) lingerAfterLocked(sessionID string, entry *trackedSession) bool {
	if entry.plain {
		return false
	}
	if entry.delivered {
		tr.touched[sessionID] = time.Now()
		tr.lingering[sessionID] = entry.record
		delete(tr.touchedRecs, sessionID)
		return true
	}
	_, lingers := tr.lingering[sessionID]
	return lingers && sessionTTL-time.Since(tr.touched[sessionID]) > 0
}

// Touch registers or refreshes an ephemeral session that has no explicit end,
// such as HLS manifest/segment fetches flowing through a proxy. The session
// keeps the record of its first touch and drops out of the active count after
// sessionTTL without further touches (pruned by the refresh loop).
func (tr *Tracker) Touch(ctx context.Context, info SessionInfo) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	_, known := tr.touched[info.SessionID]
	if _, lingered := tr.lingering[info.SessionID]; lingered {
		// The record kept is the lingering release's, not this Touch's.
		known = false
		delete(tr.lingering, info.SessionID)
	}
	tr.touched[info.SessionID] = time.Now()
	if known {
		return
	}
	// Only a session's first Touch keeps a record.
	data, err := json.Marshal(info)
	if err != nil {
		slog.DebugContext(ctx, "session touch marshal failed", "component", "nodesessions", "error", err)
		return
	}
	tr.touchedRecs[info.SessionID] = data
	delete(tr.departed, info.SessionID)
}

// Remove ends a session, regardless of any holds on it.
func (tr *Tracker) Remove(_ context.Context, sessionID string) {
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
}

// Cleanup ends every session of this node. Called on graceful shutdown, so
// the node's last report lists none and the core drops its records.
func (tr *Tracker) Cleanup(context.Context) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.sessions = make(map[string]*trackedSession)
	tr.touched = make(map[string]time.Time)
	tr.lingering = make(map[string][]byte)
	tr.touchedRecs = make(map[string][]byte)
	// Delivery records stay where the reports sent so far put them: the
	// deliveries happened, and the records expire on their own within
	// DeliveryWindow.
	tr.delivered = make(map[deliveryKey]deliveryStamp)
	tr.departed = make(map[string]departedSession)
}

// StartRefresh starts a background goroutine that drops what has expired
// every 30 seconds. Stops when ctx is canceled.
func (tr *Tracker) StartRefresh(ctx context.Context) {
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

// refreshAll forgets the sessions kept by Touch or a linger that have been
// idle for sessionTTL, and the delivery records that have expired.
func (tr *Tracker) refreshAll(_ context.Context) {
	now := time.Now()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	for id, last := range tr.touched {
		if now.Sub(last) > sessionTTL {
			tr.forgetTouchedLocked(id)
		}
	}
	tr.pruneDeliveredLocked(now)
}

// countedRecordsLocked calls yield with the record of every session the
// tracker counts at now (see ActiveCount): the records the snapshots list.
// The caller holds the lock; yield must not change the session maps.
func (tr *Tracker) countedRecordsLocked(now time.Time, yield func(id string, record []byte)) {
	for id, entry := range tr.sessions {
		if entry.record != nil {
			yield(id, entry.record)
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
			yield(id, record)
			continue
		}
		if record, ok := tr.touchedRecs[id]; ok {
			yield(id, record)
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

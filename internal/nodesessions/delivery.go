package nodesessions

import (
	"context"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/httpstream"
)

const (
	// Keep the old TTL separate. A record's remaining lifetime tells us
	// when delivery happened, so changing it under the same key would
	// age a live stream by half an hour during an upgrade.
	legacyDeliveryKeyPrefix = "silo:playback-delivery:"
	legacyDeliveryWindow    = 6 * time.Minute
	deliveryKeyPrefix       = "silo:playback-progress:"

	// contactKeyPrefix names the record of any other playback response: a
	// playlist, an init segment, or a segment the client fetched before. The
	// client is there, but nothing says it is playing.
	contactKeyPrefix = "silo:playback-contact:"

	// DeliveryWindow outlasts both the paused contact grace and the shared
	// progress grace. After a restart the first lookup for a session with
	// no local copy can be 31 minutes after its last saved progress.
	DeliveryWindow = 36 * time.Minute

	// deliveryWriteInterval throttles writes per session: the proxy reports
	// every chunk of media it sends, and one write per interval is enough to
	// keep the key alive.
	deliveryWriteInterval = 20 * time.Second

	deliveryWriteTimeout = 2 * time.Second
)

// Delivery is when nodes last served a session's client: anything for its
// playback, and media that is playback progress. Media can be zero.
type Delivery struct {
	Contact time.Time
	Media   time.Time
}

// recentMedia is the media segments a session's client was served last.
type recentMedia struct {
	segments httpstream.RecentSegments
	seen     time.Time
}

// RecordDelivery notes that this node just served sessionID's client part of
// segment, or httpstream.WholeStream or httpstream.NotMedia. The API's idle
// sweep reads these records so a session whose bytes this node serves stays
// alive while the client is still pulling media, even when nothing reports
// progress (a Cast receiver whose sender phone went to sleep). Media the client
// fetches again is recorded as contact, not as progress, as it is for media
// the API serves itself.
//
// The proxy calls it for every chunk a client receives. Writes are throttled
// per session and record and run off the request path, so a slow or unavailable
// Redis never delays media. The tracker keeps the time of each record's last
// write, which ReportSnapshot lists for a node that reports its records.
//
// A session kept by Touch is touched again by every chunk: its requests are
// touched only when they start, and a response that takes longer than
// sessionTTL would otherwise drop out of the count while its media flows.
func (tr *Tracker) RecordDelivery(sessionID string, segment int) {
	if tr == nil || tr.store == nil || sessionID == "" {
		return
	}
	now := time.Now()
	record := deliveryKey{sessionID: sessionID, kind: DeliveryKindMedia}
	tr.mu.Lock()
	if _, kept := tr.touchedRecs[sessionID]; kept {
		tr.touched[sessionID] = now
	}
	if !tr.mediaProgressLocked(sessionID, segment, now) {
		// A media record is contact too.
		if last, ok := tr.delivered[record]; ok && now.Sub(last.at) < deliveryWriteInterval {
			tr.mu.Unlock()
			return
		}
		record.kind = DeliveryKindContact
	}
	if last, ok := tr.delivered[record]; ok && now.Sub(last.at) < deliveryWriteInterval {
		tr.mu.Unlock()
		return
	}
	tr.delivered[record] = deliveryStamp{at: now}
	tr.mu.Unlock()

	if tr.writes {
		tr.deliveryWrites.Go(func() { tr.store.writeDelivery(record) })
	}
}

// deliveryKey names one delivery record: a session's media record or its
// contact record (DeliveryKindMedia, DeliveryKindContact).
type deliveryKey struct {
	sessionID string
	kind      string
}

// deliveryStamp is the last write of one delivery record.
type deliveryStamp struct {
	at time.Time
	// reported is set once the core accepted a report that carried this
	// write (SessionReport.Acknowledge); such a write is not reported again.
	reported bool
}

// writeDelivery writes one delivery record with a full lifetime.
func (s redisStore) writeDelivery(record deliveryKey) {
	ctx, cancel := context.WithTimeout(context.Background(), deliveryWriteTimeout)
	defer cancel()
	// A failed write is retried after the interval like any other: the record
	// outlives several missed writes, and retrying on every chunk of media
	// would flood a Redis that is already failing.
	pipe := s.rdb.Pipeline()
	if record.kind == DeliveryKindContact {
		pipe.Set(ctx, contactKeyPrefix+record.sessionID, 1, DeliveryWindow)
	} else {
		pipe.Set(ctx, deliveryKeyPrefix+record.sessionID, 1, DeliveryWindow)
		// An older API still relies on this record during a rolling upgrade.
		// Mirror media only, since new readers treat the old key as progress.
		pipe.Set(ctx, legacyDeliveryKeyPrefix+record.sessionID, 1, legacyDeliveryWindow)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		slog.Debug("playback delivery record failed", "component", "nodesessions", "error", err, "session", record.sessionID)
	}
}

// mediaProgressLocked reports whether serving segment is playback progress.
func (tr *Tracker) mediaProgressLocked(sessionID string, segment int, now time.Time) bool {
	if segment < 0 {
		return segment == httpstream.WholeStream
	}
	recent := tr.recentMedia[sessionID]
	if recent == nil {
		recent = &recentMedia{}
		tr.recentMedia[sessionID] = recent
	}
	recent.seen = now
	return recent.segments.Progress(segment)
}

// pruneDeliveredLocked drops throttle entries whose record has expired, the
// segments of sessions not served for DeliveryWindow, and ended sessions no
// report carried within departedFor.
func (tr *Tracker) pruneDeliveredLocked(now time.Time) {
	for key, last := range tr.delivered {
		if now.Sub(last.at) > DeliveryWindow {
			delete(tr.delivered, key)
		}
	}
	for id, gone := range tr.departed {
		if now.Sub(gone.at) > departedFor {
			delete(tr.departed, id)
		}
	}
	for id, recent := range tr.recentMedia {
		if now.Sub(recent.seen) > DeliveryWindow {
			delete(tr.recentMedia, id)
		}
	}
}

// RecentDeliveries reports when nodes last recorded serving each of
// sessionIDs, omitting sessions with no record within DeliveryWindow.
//
// Each time comes from the record's remaining TTL, which Redis counts on its own
// clock, so node and API clocks never need to agree. It is accurate to within
// the write throttle.
//
// The API's idle sweep waits on this lookup, so rdb should honor ctx's deadline
// on its sockets (cache.NewDeadlineRedisClientForRole); otherwise a Redis that
// stops answering holds the sweep for the client's read timeout.
func RecentDeliveries(ctx context.Context, rdb *redis.Client, sessionIDs []string) (map[string]Delivery, error) {
	if rdb == nil || len(sessionIDs) == 0 {
		return nil, nil
	}
	pipe := rdb.Pipeline()
	legacy := make([]*redis.DurationCmd, len(sessionIDs))
	media := make([]*redis.DurationCmd, len(sessionIDs))
	contact := make([]*redis.DurationCmd, len(sessionIDs))
	for i, id := range sessionIDs {
		legacy[i] = pipe.PTTL(ctx, legacyDeliveryKeyPrefix+id)
		media[i] = pipe.PTTL(ctx, deliveryKeyPrefix+id)
		contact[i] = pipe.PTTL(ctx, contactKeyPrefix+id)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, err
	}
	now := time.Now()
	recorded := func(cmd *redis.DurationCmd, window time.Duration) time.Time {
		// PTTL is negative for a missing key or one without an expiry; neither
		// is a delivery record this package wrote.
		remaining := cmd.Val()
		if remaining <= 0 {
			return time.Time{}
		}
		return now.Add(-max(window-remaining, 0))
	}
	recent := make(map[string]Delivery)
	for i, id := range sessionIDs {
		delivery := Delivery{Media: recorded(media[i], DeliveryWindow), Contact: recorded(contact[i], DeliveryWindow)}
		if at := recorded(legacy[i], legacyDeliveryWindow); at.After(delivery.Media) {
			delivery.Media = at
		}
		if delivery.Media.After(delivery.Contact) {
			delivery.Contact = delivery.Media
		}
		if !delivery.Contact.IsZero() {
			recent[id] = delivery
		}
	}
	return recent, nil
}

package streamtelemetry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// NodeSnapshot is a transcode node's telemetry as it travels in the node's
// report to the core. Sessions and transfers are the codec's own records, the
// bytes a publisher would store, so the core stores exactly what an in-process
// publisher would have. The node's publisher identity, epoch, sequence and
// capture time are not on the wire: the core supplies all four.
type NodeSnapshot struct {
	Truncated                bool              `json:"truncated,omitempty"`
	DroppedObservations      int64             `json:"dropped_observations,omitempty"`
	DroppedBytes             int64             `json:"dropped_bytes,omitempty"`
	UnattributedObservations int64             `json:"unattributed_observations,omitempty"`
	UnattributedBytes        int64             `json:"unattributed_bytes,omitempty"`
	Sessions                 []json.RawMessage `json:"sessions,omitempty"`
	Transfers                []json.RawMessage `json:"transfers,omitempty"`
}

// ErrInvalidNodeSnapshot is reported telemetry the core refuses.
var ErrInvalidNodeSnapshot = errors.New("streamtelemetry: invalid node snapshot")

// EncodeNodeSnapshot puts a node's swept snapshot on the wire, keeping the
// maxSessions sessions and maxTransfers transfers with the most recent
// activity. omitted reports whether any were left out; Truncated is set then
// too, so the stored view says it is partial.
func EncodeNodeSnapshot(snapshot Snapshot, maxSessions, maxTransfers int) (wire NodeSnapshot, omitted bool, err error) {
	sessions := slices.Clone(snapshot.Sessions)
	transfers := slices.Clone(snapshot.Transfers)
	if len(sessions) > maxSessions {
		sort.SliceStable(sessions, func(i, j int) bool {
			return sessionActivity(sessions[i]).After(sessionActivity(sessions[j]))
		})
		sessions, omitted = sessions[:max(maxSessions, 0)], true
	}
	if len(transfers) > maxTransfers {
		sort.SliceStable(transfers, func(i, j int) bool {
			return latestOf(transfers[i].LastByteAccepted, transfers[i].LastObservationEnd).
				After(latestOf(transfers[j].LastByteAccepted, transfers[j].LastObservationEnd))
		})
		transfers, omitted = transfers[:max(maxTransfers, 0)], true
	}
	wire = NodeSnapshot{
		Truncated:           snapshot.Truncated || omitted,
		DroppedObservations: snapshot.DroppedObservations, DroppedBytes: snapshot.DroppedBytes,
		UnattributedObservations: snapshot.UnattributedObservations, UnattributedBytes: snapshot.UnattributedBytes,
	}
	for _, session := range sessions {
		encoded, encodeErr := encodeSession(session)
		if encodeErr != nil {
			return NodeSnapshot{}, false, fmt.Errorf("encode session %q: %w", session.SessionID, encodeErr)
		}
		wire.Sessions = append(wire.Sessions, encoded)
	}
	for _, transfer := range transfers {
		encoded, encodeErr := encodeTransfer(transfer)
		if encodeErr != nil {
			return NodeSnapshot{}, false, fmt.Errorf("encode transfer %q: %w", transfer.ID, encodeErr)
		}
		wire.Transfers = append(wire.Transfers, encoded)
	}
	return wire, omitted, nil
}

func sessionActivity(s SessionView) time.Time {
	return latestOf(latestOf(s.LastByteAccepted, s.LastObservationEnd), s.StartedAt)
}

func latestOf(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// NodeSnapshotStore returns the store a core ingests transcode nodes'
// telemetry into: registry's Redis store, where every publisher's snapshot
// lives. It is nil when telemetry is off or not distributed; a node's
// telemetry then has nowhere a reader would find it.
func NodeSnapshotStore(registry *Registry) *RedisStore {
	if !registry.Enabled() {
		return nil
	}
	store, _ := registry.Store().(*RedisStore)
	return store
}

// ingestedSnapshot is what this API replica last wrote for one transcode
// node's publisher: the report's epoch and sequence, its metadata value, and a
// digest of every other field. An entry is never changed once stored; a later
// write replaces it.
type ingestedSnapshot struct {
	epoch    int64
	sequence uint64
	meta     []byte
	digests  map[string][16]byte
	// writes counts this replica's writes of the publisher, for
	// FullResyncEvery.
	writes uint64
	at     time.Time
}

// ingestDeltaScript applies a delta to a node's snapshot hash only while Redis
// still holds the metadata value and field count this replica last wrote. If
// another replica wrote in between, or the key expired or was evicted, it
// returns 0 without changing anything and the caller rewrites the whole hash.
var ingestDeltaScript = redis.NewScript(`
local curMeta = redis.call('HGET', KEYS[1], ARGV[1])
if curMeta ~= ARGV[2] then
  return 0
end
if redis.call('HLEN', KEYS[1]) ~= tonumber(ARGV[3]) then
  return 0
end
local delCount = tonumber(ARGV[9])
local idx = 10
for i = 1, delCount do
  redis.call('HDEL', KEYS[1], ARGV[idx])
  idx = idx + 1
end
while idx <= #ARGV do
  redis.call('HSET', KEYS[1], ARGV[idx], ARGV[idx + 1])
  idx = idx + 2
end
redis.call('PEXPIRE', KEYS[1], tonumber(ARGV[4]))
redis.call('ZADD', KEYS[2], ARGV[5], ARGV[6])
redis.call('ZREMRANGEBYSCORE', KEYS[2], '-inf', ARGV[7])
redis.call('PEXPIRE', KEYS[2], tonumber(ARGV[8]))
return 1
`)

func (s *RedisStore) lastIngested(publisherID string) *ingestedSnapshot {
	s.ingestMu.Lock()
	defer s.ingestMu.Unlock()
	return s.ingested[publisherID]
}

// recordIngested stores entry as publisherID's last write, unless a newer
// report's write was recorded meanwhile, which leaves Redis holding an
// unknown one of the two: the entry is dropped then, so the next report
// rewrites the whole hash.
func (s *RedisStore) recordIngested(publisherID string, entry *ingestedSnapshot) {
	s.ingestMu.Lock()
	defer s.ingestMu.Unlock()
	if s.ingested == nil {
		s.ingested = make(map[string]*ingestedSnapshot)
	}
	if cur := s.ingested[publisherID]; cur != nil &&
		(entry.epoch < cur.epoch || (entry.epoch == cur.epoch && entry.sequence < cur.sequence)) {
		delete(s.ingested, publisherID)
		return
	}
	s.ingested[publisherID] = entry
	if len(s.ingested) > max(s.cfg.MaxPublishers, 64) {
		cutoff := entry.at.Add(-2 * s.cfg.MembershipTTL)
		for id, cached := range s.ingested {
			if cached.at.Before(cutoff) {
				delete(s.ingested, id)
			}
		}
	}
}

func (s *RedisStore) forgetIngested(publisherID string) {
	s.ingestMu.Lock()
	delete(s.ingested, publisherID)
	s.ingestMu.Unlock()
}

// IngestNodeSnapshot stores a transcode node's reported telemetry as the
// complete snapshot of publisher publisherID, replacing whatever that
// publisher had. It uses only the store's client and configuration, never the
// state Publish keeps for this process's own publisher, so any API replica can
// ingest any report.
//
// Identity and time belong to the core: publisherID, nodeName (the snapshot's
// node id), epoch and sequence are the caller's, the capture time and roster
// score are now, and every reported timestamp later than latest is moved back
// to latest. A node can therefore neither write another publisher's key nor
// push the roster cutoff forward to evict other publishers.
func (s *RedisStore) IngestNodeSnapshot(ctx context.Context, publisherID, nodeName string, epoch int64, sequence uint64, wire NodeSnapshot, now, latest time.Time) error {
	if s == nil || s.client == nil {
		return errors.New("stream telemetry redis client is nil")
	}
	if wire.DroppedObservations < 0 || wire.DroppedBytes < 0 || wire.UnattributedObservations < 0 || wire.UnattributedBytes < 0 {
		return fmt.Errorf("%w: negative counter", ErrInvalidNodeSnapshot)
	}
	snapshot := Snapshot{PublisherID: publisherID, NodeID: nodeName, PublisherEpoch: epoch, Sequence: sequence, CapturedAt: now,
		Truncated: wire.Truncated, DroppedObservations: wire.DroppedObservations, DroppedBytes: wire.DroppedBytes,
		UnattributedObservations: wire.UnattributedObservations, UnattributedBytes: wire.UnattributedBytes}
	seenSessions := make(map[string]bool, len(wire.Sessions))
	for _, raw := range wire.Sessions {
		session, err := decodeSession(raw)
		if err != nil {
			return fmt.Errorf("%w: session: %w", ErrInvalidNodeSnapshot, err)
		}
		if seenSessions[session.SessionID] {
			return fmt.Errorf("%w: duplicate session %q", ErrInvalidNodeSnapshot, session.SessionID)
		}
		seenSessions[session.SessionID] = true
		clampSession(&session, latest)
		snapshot.Sessions = append(snapshot.Sessions, session)
	}
	seenTransfers := make(map[string]bool, len(wire.Transfers))
	for _, raw := range wire.Transfers {
		transfer, err := decodeTransfer(raw)
		if err != nil {
			return fmt.Errorf("%w: transfer: %w", ErrInvalidNodeSnapshot, err)
		}
		if seenTransfers[transfer.ID] {
			return fmt.Errorf("%w: duplicate transfer %q", ErrInvalidNodeSnapshot, transfer.ID)
		}
		seenTransfers[transfer.ID] = true
		transfer.LastByteAccepted = clampTime(transfer.LastByteAccepted, latest)
		transfer.LastObservationEnd = clampTime(transfer.LastObservationEnd, latest)
		snapshot.Transfers = append(snapshot.Transfers, transfer)
	}
	fields, err := snapshotHashFields(snapshot)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidNodeSnapshot, err)
	}
	key := s.snapshotKey(publisherID)
	cutoff := now.Add(-2 * s.cfg.MembershipTTL).UnixNano()
	entry := &ingestedSnapshot{epoch: epoch, sequence: sequence, meta: fields[publisherMetaField],
		digests: make(map[string][16]byte, len(fields)-1), writes: 1, at: now}
	for field, value := range fields {
		if field != publisherMetaField {
			entry.digests[field] = digest128(value)
		}
	}

	prev := s.lastIngested(publisherID)
	if prev != nil {
		entry.writes = prev.writes + 1
	}
	if s.deltaApplies(prev, epoch, sequence) {
		applied, err := s.ingestDelta(ctx, key, publisherID, fields, entry.digests, prev, now, cutoff)
		if err != nil {
			s.forgetIngested(publisherID)
			return err
		}
		if applied {
			s.recordIngested(publisherID, entry)
			return nil
		}
	}

	names := make([]string, 0, len(fields))
	for field := range fields {
		if field != publisherMetaField {
			names = append(names, field)
		}
	}
	sort.Strings(names)
	_, err = s.client.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		pipe.Del(ctx, key)
		for start := 0; start < len(names); start += redisFieldChunk {
			end := min(start+redisFieldChunk, len(names))
			values := make([]any, 0, (end-start)*2)
			for _, field := range names[start:end] {
				values = append(values, field, fields[field])
			}
			pipe.HSet(ctx, key, values...)
		}
		pipe.HSet(ctx, key, publisherMetaField, fields[publisherMetaField])
		pipe.PExpire(ctx, key, s.cfg.MembershipTTL)
		pipe.ZAdd(ctx, s.rosterKey(), redis.Z{Score: float64(now.UnixNano()), Member: publisherID})
		pipe.ZRemRangeByScore(ctx, s.rosterKey(), "-inf", "("+strconv.FormatInt(cutoff, 10))
		pipe.PExpire(ctx, s.rosterKey(), 10*s.cfg.MembershipTTL)
		return nil
	})
	if err != nil {
		s.forgetIngested(publisherID)
		return err
	}
	s.recordIngested(publisherID, entry)
	return nil
}

// deltaApplies reports whether a report may be written as a delta of prev:
// it is the report right after prev's, from the same node boot, and not one
// FullResyncEvery asks to rewrite whole. A sequence gap means another replica
// took the reports in between, or one was lost; the hash then no longer holds
// prev, so the delta script would only refuse.
func (s *RedisStore) deltaApplies(prev *ingestedSnapshot, epoch int64, sequence uint64) bool {
	return prev != nil && prev.epoch == epoch && prev.sequence+1 == sequence &&
		(s.cfg.FullResyncEvery <= 0 || prev.writes%uint64(s.cfg.FullResyncEvery) != 0)
}

// ingestDelta writes the fields whose digest differs from prev's and deletes
// the ones gone since, in one script run. It reports false, having written
// nothing, when Redis no longer holds prev's write, and when every field
// changed or more than redisFieldChunk did: the full rewrite then sends no
// more, and the script's argument list stays bounded.
func (s *RedisStore) ingestDelta(ctx context.Context, key, publisherID string, fields map[string][]byte, digests map[string][16]byte, prev *ingestedSnapshot, now time.Time, cutoff int64) (bool, error) {
	var setNames []string
	for field, digest := range digests {
		if old, ok := prev.digests[field]; !ok || old != digest {
			setNames = append(setNames, field)
		}
	}
	var dels []string
	for field := range prev.digests {
		if _, ok := digests[field]; !ok {
			dels = append(dels, field)
		}
	}
	if (len(digests) > 0 && len(setNames) == len(digests)) || len(dels)+len(setNames)+1 > redisFieldChunk {
		return false, nil
	}
	sort.Strings(dels)
	sort.Strings(setNames)

	args := make([]any, 0, 9+len(dels)+(len(setNames)+1)*2)
	args = append(args,
		publisherMetaField,
		prev.meta,
		len(prev.digests)+1,
		s.cfg.MembershipTTL.Milliseconds(),
		strconv.FormatFloat(float64(now.UnixNano()), 'f', -1, 64),
		publisherID,
		"("+strconv.FormatInt(cutoff, 10),
		(10 * s.cfg.MembershipTTL).Milliseconds(),
		len(dels),
	)
	for _, field := range dels {
		args = append(args, field)
	}
	for _, field := range setNames {
		args = append(args, field, fields[field])
	}
	args = append(args, publisherMetaField, fields[publisherMetaField])

	applied, err := ingestDeltaScript.Run(ctx, s.client, []string{key, s.rosterKey()}, args...).Int()
	if err != nil {
		return false, err
	}
	return applied == 1, nil
}

func clampSession(session *SessionView, latest time.Time) {
	session.StartedAt = clampTime(session.StartedAt, latest)
	session.LastByteAccepted = clampTime(session.LastByteAccepted, latest)
	session.LastObservationEnd = clampTime(session.LastObservationEnd, latest)
	for i := range session.Routes {
		session.Routes[i].LastByteAccepted = clampTime(session.Routes[i].LastByteAccepted, latest)
		session.Routes[i].LastObservationEnd = clampTime(session.Routes[i].LastObservationEnd, latest)
	}
	for i := range session.TokenIssuedAts {
		session.TokenIssuedAts[i] = clampTime(session.TokenIssuedAts[i], latest)
	}
	for i := range session.IdentityConflicts {
		session.IdentityConflicts[i].ObservedAt = clampTime(session.IdentityConflicts[i].ObservedAt, latest)
	}
}

// clampTime moves t back to latest when it is later; a zero time stays zero.
func clampTime(t, latest time.Time) time.Time {
	if t.After(latest) {
		return latest
	}
	return t
}

package nodesessions

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// Kinds of a reported delivery record: media that is playback progress, or
// any other playback response (contact). They name the two records
// Tracker.RecordDelivery writes.
const (
	DeliveryKindMedia   = "media"
	DeliveryKindContact = "contact"
)

// DeliveryRecord is one delivery record a node reports instead of writing it:
// the node served SessionID's client (Kind) AgeMillis milliseconds before it
// built the report. The age is measured on the node's own clock and the core
// subtracts it from the record's lifetime on its Redis's clock, so the two
// clocks never need to agree.
type DeliveryRecord struct {
	SessionID string `json:"session_id"`
	Kind      string `json:"kind" enum:"media,contact"`
	AgeMillis int64  `json:"age_ms"`
}

// ErrInvalidDelivery is a reported delivery record the core refuses.
var ErrInvalidDelivery = errors.New("nodesessions: invalid delivery record")

// ValidateDeliveries checks reported delivery records as IngestDeliveries
// does, without writing them: each names a session id that can key a record
// and a known kind. A negative age is not refused; ingest reads it as zero.
func ValidateDeliveries(records []DeliveryRecord) error {
	for _, record := range records {
		if record.SessionID == "" || len(record.SessionID) > maxSessionIDLen {
			return fmt.Errorf("%w: session id must be 1-%d bytes", ErrInvalidDelivery, maxSessionIDLen)
		}
		if record.Kind != DeliveryKindMedia && record.Kind != DeliveryKindContact {
			return fmt.Errorf("%w: kind must be %q or %q", ErrInvalidDelivery, DeliveryKindMedia, DeliveryKindContact)
		}
	}
	return nil
}

// extendDeliveries sets each key in KEYS to 1 with the lifetime in
// ARGV[i+1], unless the key already has at least that much left: a record
// that another node, or a later report, wrote more recently is never made to
// look older. A key without an expiry (PTTL -1) counts as existing. A missing
// key (PTTL -2) is created only while fewer than ARGV[1] keys have been
// created in this call; the rest are skipped. It returns {created, skipped}.
var extendDeliveries = redis.NewScript(`
local max_new = tonumber(ARGV[1])
local created, skipped = 0, 0
for i = 1, #KEYS do
  local ttl = tonumber(ARGV[i + 1])
  local current = redis.call('PTTL', KEYS[i])
  if current < ttl then
    if current == -2 and created >= max_new then
      skipped = skipped + 1
    else
      if current == -2 then created = created + 1 end
      redis.call('SET', KEYS[i], 1, 'PX', ttl)
    end
  end
end
return {created, skipped}
`)

// DeliveryIngest is what IngestDeliveriesBudgeted wrote: the delivery keys it
// created, and the ones it skipped because creating them would have passed
// its budget. Extending a key that exists is neither.
type DeliveryIngest struct {
	Created int
	Skipped int
}

// ScopeDeliveries keeps the delivery records of the sessions a report lists
// and drops the rest, so a node can only date the sessions it reports serving,
// at most two records (media and contact) for each of them. Of several records
// for one session and kind it keeps the newest. dropped counts the records of
// sessions the report does not list.
func ScopeDeliveries(records []DeliveryRecord, sessions []SessionInfo) (kept []DeliveryRecord, dropped int) {
	if len(records) == 0 {
		return nil, 0
	}
	listed := make(map[string]struct{}, len(sessions))
	for _, session := range sessions {
		listed[session.SessionID] = struct{}{}
	}
	type recordKey struct{ session, kind string }
	at := make(map[recordKey]int, len(records))
	for _, record := range records {
		if _, ok := listed[record.SessionID]; !ok {
			dropped++
			continue
		}
		key := recordKey{record.SessionID, record.Kind}
		if i, seen := at[key]; seen {
			if record.AgeMillis < kept[i].AgeMillis {
				kept[i] = record
			}
			continue
		}
		at[key] = len(kept)
		kept = append(kept, record)
	}
	return kept, dropped
}

// IngestDeliveries is IngestDeliveriesBudgeted with no cap on the keys it
// creates, for a caller whose records are already bounded.
func IngestDeliveries(ctx context.Context, rdb *redis.Client, records []DeliveryRecord) error {
	_, err := IngestDeliveriesBudgeted(ctx, rdb, records, math.MaxInt32)
	return err
}

// IngestDeliveriesBudgeted writes reported delivery records to the keys
// Tracker.RecordDelivery writes, each with the lifetime it would have left had
// the node written it when it served the client: the record's window less its
// age. RecentDeliveries derives the delivery time from that remaining
// lifetime, so it reads the same time as for a record the node wrote itself.
// A media record also writes the legacy record an older API reads, as
// RecordDelivery does. An age below zero counts as zero; a record older than
// its window writes nothing, since it would already have expired.
//
// A record is only ever extended, never shortened, so a report cannot make a
// session another node served since look older, and sending the same record
// again is harmless. At most maxNew keys that do not exist yet are created;
// each lives up to DeliveryWindow, so this cap is what bounds how many keys a
// node can leave behind. It keeps no process state, so any API replica can
// ingest any report.
func IngestDeliveriesBudgeted(ctx context.Context, rdb *redis.Client, records []DeliveryRecord, maxNew int) (DeliveryIngest, error) {
	if rdb == nil || len(records) == 0 {
		return DeliveryIngest{}, nil
	}
	if err := ValidateDeliveries(records); err != nil {
		return DeliveryIngest{}, err
	}
	keys, args := deliveryWrites(records, maxNew)
	if len(keys) == 0 {
		return DeliveryIngest{}, nil
	}
	counts, err := extendDeliveries.Run(ctx, rdb, keys, args...).Int64Slice()
	if err != nil {
		return DeliveryIngest{}, fmt.Errorf("write node deliveries: %w", err)
	}
	if len(counts) != 2 {
		return DeliveryIngest{}, fmt.Errorf("write node deliveries: unexpected answer %v", counts)
	}
	return DeliveryIngest{Created: int(counts[0]), Skipped: int(counts[1])}, nil
}

// deliveryWrites is the script arguments of records: the key of each record
// that is still within its window, a media record's legacy key included, and
// ARGV of maxNew followed by each key's remaining lifetime in milliseconds.
func deliveryWrites(records []DeliveryRecord, maxNew int) (keys []string, args []any) {
	keys = make([]string, 0, len(records)+1)
	args = make([]any, 1, len(records)+2)
	args[0] = strconv.Itoa(max(maxNew, 0))
	// In whole milliseconds, so no age, however large, overflows a Duration.
	add := func(key string, window time.Duration, ageMillis int64) {
		if remaining := window.Milliseconds() - ageMillis; remaining > 0 {
			keys = append(keys, key)
			args = append(args, strconv.FormatInt(remaining, 10))
		}
	}
	for _, record := range records {
		age := max(record.AgeMillis, 0)
		if record.Kind == DeliveryKindContact {
			add(contactKeyPrefix+record.SessionID, DeliveryWindow, age)
			continue
		}
		add(deliveryKeyPrefix+record.SessionID, DeliveryWindow, age)
		add(legacyDeliveryKeyPrefix+record.SessionID, legacyDeliveryWindow, age)
	}
	return keys, args
}

package nodesessions

import (
	"context"
	"errors"
	"fmt"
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

// extendDeliveries sets each key in KEYS to 1 with the lifetime in ARGV at
// the same position, unless the key already has at least that much left: a
// record that another node, or a later report, wrote more recently is never
// made to look older. A missing key (PTTL -2) or one without an expiry (-1)
// is always written.
var extendDeliveries = redis.NewScript(`
for i = 1, #KEYS do
  local ttl = tonumber(ARGV[i])
  if redis.call('PTTL', KEYS[i]) < ttl then
    redis.call('SET', KEYS[i], 1, 'PX', ttl)
  end
end
return #KEYS
`)

// IngestDeliveries writes reported delivery records to the keys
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
// again is harmless. It keeps no process state, so any API replica can ingest
// any report.
func IngestDeliveries(ctx context.Context, rdb *redis.Client, records []DeliveryRecord) error {
	if rdb == nil || len(records) == 0 {
		return nil
	}
	if err := ValidateDeliveries(records); err != nil {
		return err
	}
	keys := make([]string, 0, len(records)+1)
	args := make([]any, 0, len(records)+1)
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
	if len(keys) == 0 {
		return nil
	}
	if err := extendDeliveries.Run(ctx, rdb, keys, args...).Err(); err != nil {
		return fmt.Errorf("write node deliveries: %w", err)
	}
	return nil
}

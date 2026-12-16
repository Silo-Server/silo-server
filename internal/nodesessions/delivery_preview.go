package nodesessions

import (
	"context"
	"fmt"

	"github.com/redis/go-redis/v9"
)

// previewDeliveries is extendDeliveries without the writes: it reads each
// key's PTTL and returns {created, skipped} as extendDeliveries would have,
// for the same ARGV.
var previewDeliveries = redis.NewScript(`
local max_new = tonumber(ARGV[1])
local created, skipped = 0, 0
for i = 1, #KEYS do
  local ttl = tonumber(ARGV[i + 1])
  local current = redis.call('PTTL', KEYS[i])
  if current < ttl and current == -2 then
    if created >= max_new then
      skipped = skipped + 1
    else
      created = created + 1
    end
  end
end
return {created, skipped}
`)

// PreviewDeliveriesBudgeted reports what IngestDeliveriesBudgeted would write
// for records with a budget of maxNew new keys, and writes nothing: the keys
// it would create, and those it would skip past the budget. It reads only the
// keys' remaining lifetimes, for a shadow report the core checks but does not
// ingest.
func PreviewDeliveriesBudgeted(ctx context.Context, rdb *redis.Client, records []DeliveryRecord, maxNew int) (DeliveryIngest, error) {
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
	counts, err := previewDeliveries.Run(ctx, rdb, keys, args...).Int64Slice()
	if err != nil {
		return DeliveryIngest{}, fmt.Errorf("preview node deliveries: %w", err)
	}
	if len(counts) != 2 {
		return DeliveryIngest{}, fmt.Errorf("preview node deliveries: unexpected answer %v", counts)
	}
	return DeliveryIngest{Created: int(counts[0]), Skipped: int(counts[1])}, nil
}

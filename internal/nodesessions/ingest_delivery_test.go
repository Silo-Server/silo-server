package nodesessions

import (
	"context"
	"fmt"
	"math"
	"testing"

	"github.com/redis/go-redis/v9"
)

// ingestDeliveries is IngestDeliveriesBudgeted with no cap on the keys it
// creates.
func ingestDeliveries(ctx context.Context, rdb *redis.Client, records []DeliveryRecord) error {
	_, err := IngestDeliveriesBudgeted(ctx, rdb, records, math.MaxInt32)
	return err
}

// A report can date only the sessions it lists, once per session and kind.
func TestScopeDeliveriesKeepsListedSessionsOnly(t *testing.T) {
	kept, dropped := ScopeDeliveries([]DeliveryRecord{
		{SessionID: "mine", Kind: DeliveryKindMedia, AgeMillis: 9_000},
		{SessionID: "someone-elses", Kind: DeliveryKindMedia},
		{SessionID: "mine", Kind: DeliveryKindMedia, AgeMillis: 2_000},
		{SessionID: "mine", Kind: DeliveryKindContact, AgeMillis: 5_000},
	}, []SessionInfo{{SessionID: "mine"}})
	if dropped != 1 || fmt.Sprint(kept) != fmt.Sprint([]DeliveryRecord{
		{SessionID: "mine", Kind: DeliveryKindMedia, AgeMillis: 2_000},
		{SessionID: "mine", Kind: DeliveryKindContact, AgeMillis: 5_000},
	}) {
		t.Fatalf("kept %v, dropped %d; want mine's newest media and its contact, one dropped", kept, dropped)
	}
}

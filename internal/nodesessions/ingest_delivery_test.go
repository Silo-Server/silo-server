package nodesessions

import (
	"context"
	"fmt"
	"math"
	"testing"

	"github.com/alicebob/miniredis/v2"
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

// Keys that do not exist yet are created only within the budget; extending a
// key that exists costs nothing, so a budget of zero still keeps a served
// session dated.
func TestIngestDeliveriesBudgetsNewKeys(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	contact := func(ids ...string) []DeliveryRecord {
		records := make([]DeliveryRecord, len(ids))
		for i, id := range ids {
			records[i] = DeliveryRecord{SessionID: id, Kind: DeliveryKindContact, AgeMillis: 60_000}
		}
		return records
	}
	got, err := IngestDeliveriesBudgeted(t.Context(), rdb, contact("a", "b", "c"), 2)
	if err != nil || got != (DeliveryIngest{Created: 2, Skipped: 1}) {
		t.Fatalf("ingest = %+v, %v; want 2 created and 1 skipped", got, err)
	}
	if mr.Exists(contactKeyPrefix + "c") {
		t.Fatal("a key past the budget was created")
	}
	fresher := contact("a")
	fresher[0].AgeMillis = 0
	if got, err := IngestDeliveriesBudgeted(t.Context(), rdb, fresher, 0); err != nil || got != (DeliveryIngest{}) {
		t.Fatalf("extending with no budget = %+v, %v", got, err)
	}
	if ttl := mr.TTL(contactKeyPrefix + "a"); ttl != DeliveryWindow {
		t.Fatalf("extended record lives %v, want %v", ttl, DeliveryWindow)
	}
}

package streamtelemetry

import (
	"context"
	"encoding/json"
	"log/slog"
	"reflect"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func nodeReportSnapshot(at time.Time) Snapshot {
	return Snapshot{
		PublisherID: "node:5", NodeID: "gpu-1", PublisherEpoch: 77, Sequence: 9, CapturedAt: at,
		DroppedObservations: 2, UnattributedBytes: 10,
		Sessions: []SessionView{
			{SessionID: "s1", Subject: UserSubject(3), ProfileID: "p", MediaFileID: 9, PlayMethod: "transcode",
				StartedAt: at.Add(-time.Hour), StartedAtSource: StartedAtSourceClaim, BytesAccepted: 4096,
				LastByteAccepted: at.Add(-time.Second), RequestCount: 4,
				Routes: []RouteActivityView{{Method: "GET", Pattern: "/transcode/{session_id}/segment/{name}", Requests: 4, BytesAccepted: 4096, LastByteAccepted: at.Add(-time.Second)}}},
			{SessionID: "s2", Subject: UserSubject(4), LastObservationEnd: at.Add(-2 * time.Second)},
		},
		Transfers: []TransferView{{ID: "t1", Subject: UserSubject(3), MediaFileID: 9, Method: "GET", Pattern: "/downloads/artifacts/{artifact_id}", BytesAccepted: 10, LastByteAccepted: at}},
	}
}

// What the core stores from a transcode node's report is exactly what the
// node's own Redis publisher stores: the same hash fields under the same key
// and the same roster entry. Telemetry readers cannot tell the two apart.
func TestIngestNodeSnapshotStoresWhatPublishWould(t *testing.T) {
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()
	cfg := testRedisStoreConfig("node:5")
	at := time.Unix(0, time.Now().UnixNano())
	snapshot := nodeReportSnapshot(at)

	publisher := NewRedisStore(client, cfg, slog.New(slog.DiscardHandler))
	if err := publisher.Publish(ctx, snapshot); err != nil {
		t.Fatalf("publish: %v", err)
	}
	key := publisher.snapshotKey("node:5")
	want := client.HGetAll(ctx, key).Val()
	wantScore := client.ZScore(ctx, publisher.rosterKey(), "node:5").Val()
	client.Del(ctx, key, publisher.rosterKey())

	wire, omitted, err := EncodeNodeSnapshot(snapshot, 2000, 2000)
	if err != nil || omitted {
		t.Fatalf("encode: omitted=%v err=%v", omitted, err)
	}
	// Through JSON, as the report travels.
	encoded, err := json.Marshal(wire)
	if err != nil {
		t.Fatal(err)
	}
	var received NodeSnapshot
	if err := json.Unmarshal(encoded, &received); err != nil {
		t.Fatal(err)
	}
	ingestCfg := testRedisStoreConfig("")
	ingestCfg.KeyPrefix = cfg.KeyPrefix
	ingester := NewRedisStore(client, ingestCfg, slog.New(slog.DiscardHandler))
	if err := ingester.IngestNodeSnapshot(ctx, "node:5", "gpu-1", 77, 9, received, at, at.Add(30*time.Second)); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if got := client.HGetAll(ctx, key).Val(); !reflect.DeepEqual(got, want) {
		t.Fatalf("ingested hash\n%v\nwant the publisher's\n%v", got, want)
	}
	if got := client.ZScore(ctx, publisher.rosterKey(), "node:5").Val(); got != wantScore {
		t.Fatalf("roster score = %v, want %v", got, wantScore)
	}
	set, err := ingester.LoadAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Errors) != 0 || len(set.Snapshots) != 1 || len(set.Snapshots[0].Sessions) != 2 {
		t.Fatalf("readers see %+v", set)
	}
}

// Steady and partially updated reports use the atomic delta script instead of
// DEL + full rewrite, refreshing TTLs, and self-heal immediately when another
// API replica writes or the key is evicted between reports.
func TestIngestNodeSnapshotDeltaAndSelfHeal(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()

	cfg := testRedisStoreConfig("")
	cfg.FullResyncEvery = 100
	replicaA := NewRedisStore(client, cfg, slog.New(slog.DiscardHandler))
	replicaB := NewRedisStore(client, cfg, slog.New(slog.DiscardHandler))

	at := time.Unix(0, time.Now().UnixNano())
	snap := nodeReportSnapshot(at)
	toWire := func(s Snapshot) NodeSnapshot {
		t.Helper()
		w, omitted, err := EncodeNodeSnapshot(s, 2000, 2000)
		if err != nil || omitted {
			t.Fatalf("encode: omitted=%v err=%v", omitted, err)
		}
		return w
	}

	// Seq 1 on replica A: initial full write.
	if err := replicaA.IngestNodeSnapshot(ctx, "node:5", "gpu-1", 77, 1, toWire(snap), at, at.Add(30*time.Second)); err != nil {
		t.Fatalf("seq 1: %v", err)
	}
	key := replicaA.snapshotKey("node:5")

	// Seq 2 on replica A: steady snapshot (only sequence/timestamp change) applies
	// via delta and refreshes TTL.
	mr.FastForward(10 * time.Second)
	at2 := at.Add(time.Second)
	if err := replicaA.IngestNodeSnapshot(ctx, "node:5", "gpu-1", 77, 2, toWire(snap), at2, at2.Add(30*time.Second)); err != nil {
		t.Fatalf("seq 2: %v", err)
	}
	if ttl := mr.TTL(key); ttl < cfg.MembershipTTL-time.Second {
		t.Fatalf("TTL not refreshed after steady delta: got %v, want ~%v", ttl, cfg.MembershipTTL)
	}

	// Seq 3 on replica A: one session changed, one removed -> delta HSET + HDEL.
	snap3 := cloneSnapshot(snap)
	snap3.Sessions[0].BytesAccepted += 2048
	snap3.Sessions = snap3.Sessions[:1]
	at3 := at.Add(2 * time.Second)
	if err := replicaA.IngestNodeSnapshot(ctx, "node:5", "gpu-1", 77, 3, toWire(snap3), at3, at3.Add(30*time.Second)); err != nil {
		t.Fatalf("seq 3: %v", err)
	}
	set, err := replicaA.LoadAll(ctx)
	if err != nil || len(set.Errors) != 0 || len(set.Snapshots) != 1 || len(set.Snapshots[0].Sessions) != 1 || set.Snapshots[0].Sessions[0].BytesAccepted != 6144 {
		t.Fatalf("after seq 3 delta: set=%+v err=%v", set, err)
	}

	// Seq 4 arrives at replica B (different replica, adds session s3).
	snap4 := cloneSnapshot(snap3)
	snap4.Sessions = append(snap4.Sessions, SessionView{SessionID: "s3", Subject: UserSubject(9), BytesAccepted: 99})
	at4 := at.Add(3 * time.Second)
	if err := replicaB.IngestNodeSnapshot(ctx, "node:5", "gpu-1", 77, 4, toWire(snap4), at4, at4.Add(30*time.Second)); err != nil {
		t.Fatalf("seq 4 on replica B: %v", err)
	}

	// Seq 5 returns to replica A with only s1 (s3 ended): replica A's cached meta
	// does not match Redis, so ingestDeltaScript returns 0 and replica A falls
	// back to a full replacement without leaving stale s3 behind.
	at5 := at.Add(4 * time.Second)
	if err := replicaA.IngestNodeSnapshot(ctx, "node:5", "gpu-1", 77, 5, toWire(snap3), at5, at5.Add(30*time.Second)); err != nil {
		t.Fatalf("seq 5 on replica A: %v", err)
	}
	if client.HExists(ctx, key, "s:s3").Val() {
		t.Fatal("stale session s3 survived cross-replica handoff")
	}

	// Evict the key out-of-band: next report on replica A must detect missing key
	// and restore the full hash immediately.
	client.Del(ctx, key)
	at6 := at.Add(5 * time.Second)
	if err := replicaA.IngestNodeSnapshot(ctx, "node:5", "gpu-1", 77, 6, toWire(snap3), at6, at6.Add(30*time.Second)); err != nil {
		t.Fatalf("seq 6 after eviction: %v", err)
	}
	set, err = replicaA.LoadAll(ctx)
	if err != nil || len(set.Errors) != 0 || len(set.Snapshots) != 1 || len(set.Snapshots[0].Sessions) != 1 || len(set.Snapshots[0].Transfers) != 1 {
		t.Fatalf("after eviction recovery: set=%+v err=%v", set, err)
	}
}

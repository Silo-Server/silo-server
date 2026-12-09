package streamtelemetry

import (
	"context"
	"encoding/json"
	"log/slog"
	"reflect"
	"strconv"
	"sync/atomic"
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

// A report that follows this replica's last one is written as a delta. A
// sequence gap, left by reports another replica took, goes straight to the
// whole-hash rewrite, and a delta the script refuses because Redis no longer
// holds this replica's write is rewritten whole, so readers never see a mix.
func TestIngestNodeSnapshotWritesDeltasOnlyOverItsOwnWrite(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	hook := &ingestPathHook{}
	client.AddHook(hook)
	ctx := context.Background()

	cfg := testRedisStoreConfig("")
	replicaA := NewRedisStore(client, cfg, slog.New(slog.DiscardHandler))
	replicaB := NewRedisStore(client, cfg, slog.New(slog.DiscardHandler))
	key := replicaA.snapshotKey("node:5")
	base := time.Unix(0, time.Now().UnixNano())
	snap := nodeReportSnapshot(base)
	oneSession := cloneSnapshot(snap)
	oneSession.Sessions[0].BytesAccepted += 2048
	oneSession.Sessions = oneSession.Sessions[:1]
	twoSessions := cloneSnapshot(oneSession)
	twoSessions.Sessions = append(twoSessions.Sessions, SessionView{SessionID: "s3", Subject: UserSubject(9), BytesAccepted: 99})
	otherBytes := cloneSnapshot(oneSession)
	otherBytes.Sessions[0].BytesAccepted = 1

	ingest := func(store *RedisStore, seq uint64, snapshot Snapshot, want string) {
		t.Helper()
		wire, omitted, err := EncodeNodeSnapshot(snapshot, 2000, 2000)
		if err != nil || omitted {
			t.Fatalf("seq %d: encode: omitted=%v err=%v", seq, omitted, err)
		}
		scripts, rewrites := hook.scripts.Load(), hook.rewrites.Load()
		at := base.Add(time.Duration(seq) * time.Second)
		if err := store.IngestNodeSnapshot(ctx, "node:5", "gpu-1", 77, seq, wire, at, at.Add(30*time.Second)); err != nil {
			t.Fatalf("seq %d: %v", seq, err)
		}
		got := map[[2]bool]string{{true, false}: "delta", {false, true}: "rewrite", {true, true}: "refused delta, rewrite"}[[2]bool{hook.scripts.Load() > scripts, hook.rewrites.Load() > rewrites}]
		if got != want {
			t.Fatalf("seq %d took %q, want %q", seq, got, want)
		}
	}
	sessionsStored := func() []string {
		t.Helper()
		set, err := replicaA.LoadAll(ctx)
		if err != nil || len(set.Errors) != 0 || len(set.Snapshots) != 1 {
			t.Fatalf("LoadAll = %+v, err=%v", set, err)
		}
		var stored []string
		for _, session := range set.Snapshots[0].Sessions {
			stored = append(stored, session.SessionID+":"+strconv.FormatInt(session.BytesAccepted, 10))
		}
		return stored
	}

	ingest(replicaA, 1, snap, "rewrite")
	mr.FastForward(10 * time.Second)
	ingest(replicaA, 2, snap, "delta")
	if ttl := mr.TTL(key); ttl < cfg.MembershipTTL-time.Second {
		t.Fatalf("TTL after a steady delta = %v, want ~%v", ttl, cfg.MembershipTTL)
	}
	ingest(replicaA, 3, oneSession, "delta")
	if got := sessionsStored(); !reflect.DeepEqual(got, []string{"s1:6144"}) {
		t.Fatalf("after a delta that changed s1 and removed s2: %v", got)
	}

	// Replica B takes report 4; replica A, back at 5, sees the gap.
	ingest(replicaB, 4, twoSessions, "rewrite")
	ingest(replicaA, 5, oneSession, "rewrite")
	if got := sessionsStored(); !reflect.DeepEqual(got, []string{"s1:6144"}) {
		t.Fatalf("after the handoff back to replica A: %v", got)
	}

	// The key is evicted between two reports replica A takes in a row.
	client.Del(ctx, key)
	ingest(replicaA, 6, oneSession, "refused delta, rewrite")
	if got := sessionsStored(); !reflect.DeepEqual(got, []string{"s1:6144"}) {
		t.Fatalf("after eviction: %v", got)
	}

	// Two replicas pass the fence for reports 7 and 8 and write them in the
	// opposite order. Replica B's write has as many fields as replica A's last
	// one, so only its metadata tells replica A's delta for 7 to stand down.
	ingest(replicaB, 8, otherBytes, "rewrite")
	ingest(replicaA, 7, oneSession, "refused delta, rewrite")
	if got := sessionsStored(); !reflect.DeepEqual(got, []string{"s1:6144"}) {
		t.Fatalf("after the reordered write: %v", got)
	}
}

// ingestPathHook counts delta script runs and whole-hash rewrites.
type ingestPathHook struct{ scripts, rewrites atomic.Int32 }

func (h *ingestPathHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *ingestPathHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if name := cmd.Name(); name == "evalsha" || name == "eval" {
			h.scripts.Add(1)
		}
		return next(ctx, cmd)
	}
}
func (h *ingestPathHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			if cmd.Name() == "del" {
				h.rewrites.Add(1)
				break
			}
		}
		return next(ctx, cmds)
	}
}

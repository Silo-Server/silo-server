package nodesessions

import (
	"context"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

type cmdCountHook struct {
	gets  atomic.Int32
	mgets atomic.Int32
}

func (h *cmdCountHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *cmdCountHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		switch cmd.Name() {
		case "get":
			h.gets.Add(1)
		case "mget":
			h.mgets.Add(1)
		}
		return next(ctx, cmd)
	}
}
func (h *cmdCountHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func TestListAllUsesBatchedMGetAndPreservesSemantics(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	hook := &cmdCountHook{}
	rdb.AddHook(hook)

	ctx := t.Context()
	tr := NewTracker(rdb, "http://proxy-1:8080", "proxy-1", "proxy")
	const count = 40
	for i := range count {
		tr.Track(ctx, SessionInfo{
			SessionID: "sess-" + strconv.Itoa(i),
			NodeURL:   "http://proxy-1:8080",
			NodeName:  "proxy-1",
			Type:      "direct_play",
			StartedAt: time.Now().UTC().Format(time.RFC3339),
		})
	}
	// One undecodable record under the session prefix.
	rdb.Set(ctx, keyPrefix+tr.NodeHash()+":corrupt", "{not-json", time.Minute)

	res, err := ListAll(ctx, rdb, 100)
	if err != nil {
		t.Fatalf("ListAll: %v", err)
	}
	if len(res.Sessions) != count || res.Undecodable != 1 || res.Truncated {
		t.Fatalf("ListAll = %d sessions, %d undecodable, truncated=%v; want %d/1/false", len(res.Sessions), res.Undecodable, res.Truncated, count)
	}
	if hook.gets.Load() != 0 {
		t.Fatalf("ListAll issued %d serial GET commands, want 0", hook.gets.Load())
	}
	if hook.mgets.Load() == 0 || hook.mgets.Load() > 2 {
		t.Fatalf("ListAll issued %d MGET commands for %d keys, want 1-2", hook.mgets.Load(), count+1)
	}

	// Limit truncation stops at limit and reports Truncated=true.
	capped, err := ListAll(ctx, rdb, 10)
	if err != nil {
		t.Fatalf("ListAll capped: %v", err)
	}
	if len(capped.Sessions) != 10 || !capped.Truncated {
		t.Fatalf("capped = %d sessions, truncated=%v; want 10/true", len(capped.Sessions), capped.Truncated)
	}
}

func TestListForNodeScopesScanToTargetNodePrefixes(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	ctx := t.Context()

	// Seed 20 sessions on an unrelated proxy and 20 on an unrelated transcode node.
	otherProxy := NewTracker(rdb, "http://proxy-other:8080", "proxy-other", "proxy")
	for i := range 20 {
		otherProxy.Track(ctx, SessionInfo{SessionID: "op-" + strconv.Itoa(i), NodeURL: "http://proxy-other:8080", NodeName: "proxy-other", Type: "direct_play"})
	}
	otherTC := make([]SessionInfo, 20)
	for i := range otherTC {
		otherTC[i] = SessionInfo{SessionID: "otc-" + strconv.Itoa(i), Type: "transcode"}
	}
	if err := IngestNodeSessions(ctx, rdb, 99, "http://tc-other:8082", "tc-other", otherTC, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	// Seed 2 sessions on target transcode node 7 and 2 on target proxy.
	if err := IngestNodeSessions(ctx, rdb, 7, "http://tc-7:8082", "tc-7", []SessionInfo{
		{SessionID: "tc7-a", Type: "transcode"},
		{SessionID: "tc7-b", Type: "transcode"},
	}, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	targetProxy := NewTracker(rdb, "http://proxy-target:8080", "proxy-target", "proxy")
	targetProxy.Track(ctx, SessionInfo{SessionID: "tp-a", NodeURL: "http://proxy-target:8080", NodeName: "proxy-target", Type: "direct_play"})
	targetProxy.Track(ctx, SessionInfo{SessionID: "tp-b", NodeURL: "http://proxy-target:8080", NodeName: "proxy-target", Type: "direct_play"})

	// Track exact keys passed to MGET to confirm other nodes' keys are never fetched.
	var fetchedKeys []string
	rdb.AddHook(&keyCaptureHook{onMGet: func(keys []string) { fetchedKeys = append(fetchedKeys, keys...) }})

	tcRes, err := ListForNode(ctx, rdb, 7, "http://tc-7:8082", 100)
	if err != nil {
		t.Fatalf("ListForNode transcode: %v", err)
	}
	if len(tcRes.Sessions) != 2 || len(fetchedKeys) != 2 {
		t.Fatalf("transcode ListForNode got %d sessions from %d fetched keys, want 2/2", len(tcRes.Sessions), len(fetchedKeys))
	}

	fetchedKeys = nil
	proxyRes, err := ListForNode(ctx, rdb, 0, "http://proxy-target:8080", 100)
	if err != nil {
		t.Fatalf("ListForNode proxy: %v", err)
	}
	if len(proxyRes.Sessions) != 2 || len(fetchedKeys) != 2 {
		t.Fatalf("proxy ListForNode got %d sessions from %d fetched keys, want 2/2", len(proxyRes.Sessions), len(fetchedKeys))
	}
}

type keyCaptureHook struct {
	onMGet func(keys []string)
}

func (h *keyCaptureHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *keyCaptureHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "mget" {
			args := cmd.Args()
			keys := make([]string, 0, len(args)-1)
			for _, a := range args[1:] {
				if s, ok := a.(string); ok {
					keys = append(keys, s)
				}
			}
			h.onMGet(keys)
		}
		return next(ctx, cmd)
	}
}
func (h *keyCaptureHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

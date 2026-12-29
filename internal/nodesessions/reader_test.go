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

// readerNodeID is the node whose reported sessions the tests store.
const readerNodeID = 1

// storeSessions writes count session records as the core does from a node's
// report.
func storeSessions(t *testing.T, rdb *redis.Client, count int) {
	t.Helper()
	sessions := make([]SessionInfo, count)
	for i := range sessions {
		sessions[i] = SessionInfo{SessionID: "sess-" + strconv.Itoa(i), Type: "direct_play", StartedAt: time.Now().UTC().Format(time.RFC3339)}
	}
	if err := IngestNodeSessions(t.Context(), rdb, readerNodeID, "http://proxy-1:8080", "proxy-1", sessions, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
}

func TestListAllUsesBatchedMGetAndPreservesSemantics(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	hook := &cmdCountHook{}
	rdb.AddHook(hook)

	ctx := t.Context()
	const count = 40
	storeSessions(t, rdb, count)
	// One undecodable record under the session prefix.
	rdb.Set(ctx, nodeKeyPrefix(readerNodeID)+"corrupt", "{not-json", time.Minute)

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

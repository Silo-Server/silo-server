package nodesessions

import (
	"context"
	"errors"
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

// When an MGET fails, ListAll reads that page one GET at a time and still
// lists every record it can read, skipping only a key whose GET fails.
func TestListAllFallsBackToGetWhenMGetFails(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	ctx := t.Context()

	tr := NewTracker(rdb, "http://proxy-1:8080", "proxy-1", "proxy")
	for i := range 5 {
		tr.Track(ctx, SessionInfo{SessionID: "sess-" + strconv.Itoa(i), NodeURL: "http://proxy-1:8080", NodeName: "proxy-1", Type: "direct_play"})
	}
	unreadable := keyPrefix + tr.NodeHash() + ":sess-0"
	rdb.AddHook(&failingReadHook{key: unreadable})

	res, err := ListAll(ctx, rdb, 100)
	if err != nil {
		t.Fatalf("ListAll: %v", err)
	}
	if len(res.Sessions) != 4 || res.Undecodable != 0 || res.Truncated {
		t.Fatalf("ListAll = %d sessions, %d undecodable, truncated=%v; want 4/0/false", len(res.Sessions), res.Undecodable, res.Truncated)
	}
}

// failingReadHook fails every MGET, and the GET of key.
type failingReadHook struct{ key string }

func (h *failingReadHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *failingReadHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		args := cmd.Args()
		if cmd.Name() == "mget" || (cmd.Name() == "get" && len(args) == 2 && args[1] == h.key) {
			err := errors.New("injected read failure")
			cmd.SetErr(err)
			return err
		}
		return next(ctx, cmd)
	}
}
func (h *failingReadHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

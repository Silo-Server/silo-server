package handlers

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/nodesessions"
)

type stubNodeLookup map[int]*nodepool.Node

func (m stubNodeLookup) GetByID(_ context.Context, id int) (*nodepool.Node, error) {
	n, ok := m[id]
	if !ok {
		return nil, nodepool.ErrNodeNotFound
	}
	return n, nil
}

// A read filtered to one node still counts unreadable records on every node,
// so the same request reports the same diagnostics on every API replica.
func TestAdminNodeSessionsServiceCountsEveryNodesUndecodableRecords(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	ctx := t.Context()

	nodes := stubNodeLookup{
		1: {ID: 1, Name: "tc-1", Type: nodepool.NodeTypeTranscode, URL: "http://tc-1:8082"},
		2: {ID: 2, Name: "tc-2", Type: nodepool.NodeTypeTranscode, URL: "http://tc-2:8082"},
	}
	for id, session := range map[int]string{1: "s-tc-1", 2: "s-tc-2"} {
		if err := nodesessions.IngestNodeSessions(ctx, rdb, id, nodes[id].URL, nodes[id].Name, []nodesessions.SessionInfo{
			{SessionID: session, Type: "transcode"},
		}, time.Now().Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if err := rdb.Set(ctx, "silo:sessions:n2:corrupt", "{not-json", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}

	svc := &AdminNodeSessionsService{Redis: rdb, Nodes: nodes}
	got, err := svc.Read(ctx, 1)
	if err != nil || len(got.Sessions) != 1 || got.Sessions[0].SessionID != "s-tc-1" || got.Undecodable != 1 {
		t.Fatalf("Read(1) = %+v, err=%v; want s-tc-1 and 1 undecodable", got, err)
	}
}

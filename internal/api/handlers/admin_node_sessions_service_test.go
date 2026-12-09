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

func TestAdminNodeSessionsServiceScopesByNode(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	ctx := t.Context()

	nodes := stubNodeLookup{
		1: {ID: 1, Name: "tc-1", Type: nodepool.NodeTypeTranscode, URL: "http://tc-1:8082"},
		2: {ID: 2, Name: "proxy-2", Type: nodepool.NodeTypeProxy, URL: "http://proxy-2:8080"},
	}
	if err := nodesessions.IngestNodeSessions(ctx, rdb, 1, nodes[1].URL, nodes[1].Name, []nodesessions.SessionInfo{
		{SessionID: "s-tc-1", Type: "transcode"},
	}, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	proxyTracker := nodesessions.NewTracker(rdb, nodes[2].URL, nodes[2].Name, nodepool.NodeTypeProxy)
	proxyTracker.Track(ctx, nodesessions.SessionInfo{SessionID: "s-proxy-2", NodeURL: nodes[2].URL, NodeName: nodes[2].Name, Type: "direct_play"})

	svc := &AdminNodeSessionsService{Redis: rdb, Nodes: nodes}

	tcRes, err := svc.Read(ctx, 1)
	if err != nil || len(tcRes.Sessions) != 1 || tcRes.Sessions[0].SessionID != "s-tc-1" {
		t.Fatalf("Read(1) = %+v, err=%v", tcRes, err)
	}
	proxyRes, err := svc.Read(ctx, 2)
	if err != nil || len(proxyRes.Sessions) != 1 || proxyRes.Sessions[0].SessionID != "s-proxy-2" {
		t.Fatalf("Read(2) = %+v, err=%v", proxyRes, err)
	}
	allRes, err := svc.Read(ctx, 0)
	if err != nil || len(allRes.Sessions) != 2 {
		t.Fatalf("Read(0) = %+v, err=%v", allRes, err)
	}
}

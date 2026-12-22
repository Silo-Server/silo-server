package handlers

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/database/workpoll"
	"github.com/Silo-Server/silo-server/internal/nodepool"
)

// deletableNodeStore holds one transcode node until it is deleted.
type deletableNodeStore struct {
	AdminNodeConfigurationStore
	deleted atomic.Bool
}

func onlyTranscodeNode() *nodepool.Node {
	return &nodepool.Node{ID: 1, Type: nodepool.NodeTypeTranscode, URL: "http://node", Enabled: true}
}

func (s *deletableNodeStore) Snapshot(context.Context) ([]*nodepool.Node, int64, error) {
	if s.deleted.Load() {
		return nil, 2, nil
	}
	return []*nodepool.Node{onlyTranscodeNode()}, 1, nil
}

// An event read that began before the last node was deleted can put the node
// back right after the pass that removed it. No row is left then to signal the
// next pass, which still comes at the usual interval.
func TestLateReadOfTheLastDeletedNodeIsUndone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, pool := &deletableNodeStore{}, nodepool.NewTranscodePool()
		h := NewNodeHandler(nil, nil, pool, nil, nil, nil, nil)
		h.SetConfigurationStore(store)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		h.StartConfigurationReconciliation(ctx, &workpoll.Poller{}) // never signals
		time.Sleep(12 * time.Second)                                //nolint:forbidigo // synctest's fake clock drives the passes.
		store.deleted.Store(true)
		time.Sleep(4 * time.Second) //nolint:forbidigo // synctest's fake clock drives the passes.
		synctest.Wait()
		if n := len(pool.Nodes()); n != 0 {
			t.Fatalf("%d nodes left after the pass that saw none", n)
		}
		pool.SetNodes([]*nodepool.Node{onlyTranscodeNode()})
		time.Sleep(6 * time.Second) //nolint:forbidigo // synctest's fake clock drives the passes.
		synctest.Wait()
		if n := len(pool.Nodes()); n != 0 {
			t.Fatal("the deleted node is still in the pool after the next interval")
		}
	})
}

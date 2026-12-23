package trickplay

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodepool/nodepooltest"

	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"

	"github.com/Silo-Server/silo-server/internal/nodepool"
)

type plannedNodes struct {
	*nodepool.Planner
	*nodepool.TranscodePool
}

func TestNodeExtractorReleasesCapacityOnCancellation(t *testing.T) {
	started, finishServer := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(started)
		select {
		case <-r.Context().Done():
		case <-finishServer:
		}
	}))
	t.Cleanup(server.Close)
	defer close(finishServer)
	node := &nodepool.Node{URL: server.URL, Enabled: true, Healthy: true, MaxJobs: new(1), Capabilities: trickplayCapabilities}
	planner := plannerForNodes(node)
	extractor := NewNodeExtractor(&countingExtractor{}, planner, fakeSettings{ExecutionSetting: ExecutionTranscodeNodesOnly}, nodeauthtest.NodeKey("secret"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := extractor.Extract(ctx, nil, nodeRequest())
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("remote extraction did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled request error=%v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled request did not finish")
	}
	reserved, release := planner.ReserveTranscodeWork("download-after-cancellation", nodepool.JobKindVideoTranscode)
	defer release()
	if reserved == nil {
		t.Fatal("canceled request retained capacity")
	}
}

func plannerForNodes(nodes ...*nodepool.Node) plannedNodes {
	pool := nodepooltest.NewTranscodePool()
	pool.SetNodes(nodes)
	return plannedNodes{nodepool.NewPlanner(nil, pool), pool}
}

package trickplay

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"

	"github.com/Silo-Server/silo-server/internal/nodepool"
)

// droppingNode accepts /trickplay/extract and closes the connection without
// answering, as a node that dies mid-request does.
func droppingNode(t *testing.T) (*nodepool.Node, *atomic.Int32) {
	t.Helper()
	calls := &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	t.Cleanup(server.Close)
	return &nodepool.Node{Name: server.URL, URL: server.URL, Enabled: true, Healthy: true, Capabilities: trickplayCapabilities}, calls
}

func TestNodeExtractorFailureClassification(t *testing.T) {
	failed := finishCall{Failed, 0}
	noNode := finishCall{Released, time.Minute}
	for name, tc := range map[string]struct {
		nodes func(t *testing.T) fixedNodes
		want  finishCall
	}{
		"every node busy or unavailable": {func(t *testing.T) fixedNodes {
			busy, _ := fakeNode(t, http.StatusServiceUnavailable, ExtractError{Reason: NodeBusyReason})
			draining, _ := fakeNode(t, http.StatusServiceUnavailable, ExtractError{Reason: NodeUnavailableReason})
			return fixedNodes{busy, draining}
		}, noNode},
		"node dies mid-request": {func(t *testing.T) fixedNodes {
			dead, _ := droppingNode(t)
			return fixedNodes{dead}
		}, noNode},
		"every node ran the file and failed": {func(t *testing.T) fixedNodes {
			first, _ := fakeNode(t, http.StatusUnprocessableEntity, ExtractError{Reason: "failed", Message: "empty"})
			second, _ := fakeNode(t, http.StatusUnprocessableEntity, ExtractError{Reason: "failed", Message: "empty"})
			return fixedNodes{first, second}
		}, failed},
		"one node failed the file, another died": {func(t *testing.T) fixedNodes {
			failed, _ := fakeNode(t, http.StatusUnprocessableEntity, ExtractError{Reason: "failed"})
			dead, _ := droppingNode(t)
			return fixedNodes{failed, dead}
		}, failed},
		"one node lacks a capability, another refuses the path": {func(t *testing.T) fixedNodes {
			lacking, _ := fakeNode(t, http.StatusUnprocessableEntity, ExtractError{Reason: "unsupported"})
			refusing, _ := fakeNode(t, http.StatusBadRequest, nil)
			return fixedNodes{lacking, refusing}
		}, failed},
		"one node lacks a capability, another was busy": {func(t *testing.T) fixedNodes {
			lacking, _ := fakeNode(t, http.StatusUnprocessableEntity, ExtractError{Reason: "unsupported"})
			busy, _ := fakeNode(t, http.StatusServiceUnavailable, ExtractError{Reason: NodeBusyReason})
			return fixedNodes{lacking, busy}
		}, noNode},
		"one node cannot read the input, another refuses the path": {func(t *testing.T) fixedNodes {
			blind, _ := fakeNode(t, http.StatusUnprocessableEntity, ExtractError{Reason: InputUnreadableReason})
			refusing, _ := fakeNode(t, http.StatusBadRequest, nil)
			return fixedNodes{blind, refusing}
		}, noNode},
	} {
		t.Run(name, func(t *testing.T) {
			settings := fakeSettings{ExecutionSetting: ExecutionTranscodeNodesOnly}
			extractor := NewNodeExtractor(&countingExtractor{}, tc.nodes(t), settings, nodeauthtest.NodeKey("secret"))
			queue := newFakeQueue()
			service := newService(queue, &fakeStore{}, settings, extractor, "api")
			service.logger = slog.New(slog.DiscardHandler)
			service.process(t.Context(), testJob(1, 10))
			if got := queue.finished[1]; got != tc.want {
				t.Fatalf("finished %+v, want %+v", got, tc.want)
			}
		})
	}
}

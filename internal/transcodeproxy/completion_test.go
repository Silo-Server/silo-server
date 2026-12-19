package transcodeproxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
)

func TestAcknowledgeSurvivesCompletedDownstreamRequest(t *testing.T) {
	const (
		nodeKey    = "snk1_1_test-key"
		generation = "incarnation:generation"
	)

	acknowledged := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %q, want POST", r.Method)
		}
		if !nodeauthtest.Signed(r, nodeKey) {
			t.Errorf("acknowledgement is not signed: Authorization = %q", r.Header.Get("Authorization"))
		}
		if got := r.Header.Get(GenerationHeader); got != generation {
			t.Errorf("generation = %q, want %q", got, generation)
		}
		acknowledged <- struct{}{}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)

	requestCtx, cancelRequest := context.WithCancel(context.Background())
	cancelRequest()
	if err := Acknowledge(requestCtx, server.Client(), server.URL, "/segment", nodeauthtest.NodeKey(nodeKey), generation); err != nil {
		t.Fatalf("Acknowledge() error = %v", err)
	}
	select {
	case <-acknowledged:
	default:
		t.Fatal("acknowledgement request was not delivered")
	}
}

// A relay permit's signature covers the generation an acknowledgement
// answers, so Acknowledge sets it before it signs: a node that verifies the
// permit sees the generation that was signed. A key-only proxy acknowledges
// with the permit keyring of its relay.
func TestAcknowledgeSignsTheGenerationUnderARelayPermit(t *testing.T) {
	const (
		nodeKey     = "snk1_1_test-key"
		generation  = "incarnation:generation"
		segmentPath = "/transcode/transport-1/segment/seg_00007.ts"
	)
	if GenerationHeader != nodeauth.RelayGenerationHeader {
		t.Fatalf("GenerationHeader = %q, but a relay signature covers %q", GenerationHeader, nodeauth.RelayGenerationHeader)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		permit, err := nodeauth.VerifyRelay(r, nodeKey, 1)
		if err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if got := r.Header.Get(GenerationHeader); got != generation || permit.Transport != "transport-1" {
			t.Errorf("generation = %q for transport %q, want %q for transport-1", got, permit.Transport, generation)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)

	keys := nodeauthtest.RelayKeyring(t, nodeKey, server.URL, nodeauth.RelayPermit{
		NodeID: 1, Transport: "transport-1", Ops: []string{nodeauth.RelayOpSegmentAck},
	})
	if err := Acknowledge(context.Background(), server.Client(), server.URL, segmentPath, keys, generation); err != nil {
		t.Fatalf("Acknowledge() under a relay permit: %v", err)
	}
}

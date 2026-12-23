package trickplay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Silo-Server/silo-server/internal/mediasample"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/nodesource"
	"github.com/Silo-Server/silo-server/internal/nodesource/nodesourcetest"
)

type fixedNodes []*nodepool.Node

func (n fixedNodes) ReserveTranscodeWorkWith(workID string, kind nodepool.JobKind, eligible func(*nodepool.Node) bool) (*nodepool.Node, func()) {
	return plannerForNodes(n...).ReserveTranscodeWorkWith(workID, kind, eligible)
}

func (n fixedNodes) TranscodeNodeWith(eligible func(*nodepool.Node) bool) bool {
	return plannerForNodes(n...).TranscodeNodeWith(eligible)
}

var trickplayCapabilities = []byte(`{"transport_features":["prepared_tracks_v1","trickplay_extract_v1","trickplay_extract_v2"]}`)

// fakeNode answers /trickplay/extract with status and body, counting calls.
func fakeNode(t *testing.T, status int, body any) (*nodepool.Node, *atomic.Int32) {
	t.Helper()
	calls := &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/trickplay/extract" || !nodeauthtest.Signed(r, "secret") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req mediasample.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Attempts) != 2 || !req.Attempts[0].Hardware {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(server.Close)
	return &nodepool.Node{Name: server.URL, URL: server.URL, Enabled: true, Healthy: true, Capabilities: trickplayCapabilities}, calls
}

type countingExtractor struct{ calls int }

func (c *countingExtractor) Extract(context.Context, *Job, mediasample.Request) (mediasample.Result, error) {
	c.calls++
	return mediasample.Result{Decoder: "local"}, nil
}

func nodeRequest() mediasample.Request {
	return mediasample.Request{Input: "/m.mkv", Samples: &mediasample.Samples{Seconds: []float64{5}},
		Sheets: &mediasample.SheetsOutput{TileWidth: 64, TileHeight: 36, Columns: 1, Rows: 1, Quality: 80}}
}

// A run sent to a node carries a source grant naming that node; a node its
// source cannot be granted to is unavailable for the run.
func TestNodeExtractorGrantsTheNodeItsSource(t *testing.T) {
	ok := mediasample.Result{Decoder: "hardware:vaapi", SheetTileHeight: 284, Sheets: []mediasample.Sheet{{Index: 0, Thumbnails: 1, JPEG: []byte("jpeg")}}}
	var grant atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req mediasample.Request
		_ = json.NewDecoder(r.Body).Decode(&req)
		grant.Store(req.SourceGrant)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ok)
	}))
	t.Cleanup(server.Close)
	node := &nodepool.Node{ID: 9, Name: "gpu", URL: server.URL, Enabled: true, Healthy: true, Capabilities: trickplayCapabilities}
	job := &Job{FileID: 42, FilePath: "/m.mkv"}

	extractor := NewNodeExtractor(&countingExtractor{}, fixedNodes{node}, fakeSettings{ExecutionSetting: ExecutionTranscodeNodesOnly}, nodeauthtest.NodeKey("secret"))
	extractor.SetSourceGrants(nodesourcetest.Granter{})
	if _, err := extractor.Extract(t.Context(), job, nodeRequest()); err != nil {
		t.Fatal(err)
	}
	if got, want := grant.Load(), nodesourcetest.Grant(9, 42, "/m.mkv"); got != want {
		t.Fatalf("source grant = %v, want %q", got, want)
	}

	grant.Store("")
	local := &countingExtractor{}
	extractor = NewNodeExtractor(local, fixedNodes{node}, fakeSettings{ExecutionSetting: ExecutionPreferTranscodeNodes}, nodeauthtest.NodeKey("secret"))
	extractor.SetSourceGrants(nodesourcetest.Granter{Err: nodesource.ErrSourceGone})
	if result, err := extractor.Extract(t.Context(), job, nodeRequest()); err != nil || result.Decoder != "local" || local.calls != 1 || grant.Load() != "" {
		t.Fatalf("%+v %v local %d; want the run made here without asking the node", result, err, local.calls)
	}
}

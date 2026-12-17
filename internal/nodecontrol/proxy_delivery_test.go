package nodecontrol

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/nodesessions"
)

// proofFor is a delivery proof stating that proxy proxyID was assigned
// playback session sessionID; deliveryProofs accepts exactly those.
func proofFor(proxyID int, sessionID string) string {
	return "proof:" + strconv.Itoa(proxyID) + ":" + sessionID
}

// addKeyedProxies registers proxy rows, each with a key RequireNode
// accepts, and returns the keys by id.
func addKeyedProxies(f *controlFixture, names map[int]string) map[int]string {
	f.t.Helper()
	keys := make(map[int]string, len(names))
	for id, name := range names {
		f.nodes.add(f.t, nodepool.Node{ID: id, Name: name, Type: nodepool.NodeTypeProxy, URL: "http://" + name + ":8090", Enabled: true})
		key, err := nodepool.GenerateNodeKey(id)
		if err != nil {
			f.t.Fatal(err)
		}
		keys[id] = key
	}
	f.handler = mountForTest(f.server, keyedProxies{fakeNodes: f.nodes, proxyKeys: keys})
	return keys
}

type deliveryProofs struct{}

func (deliveryProofs) VerifyDeliveryProof(proof string, proxyID int, sessionID string) error {
	if proof != proofFor(proxyID, sessionID) {
		return errors.New("not this proxy's session")
	}
	return nil
}

// A keyed proxy dates only the sessions the core assigned to it: a listed
// session whose delivery proof names another proxy, names another session or
// is missing keeps its records out of Redis, while the assigned proxy's
// records are written. The proof never reaches the stored session record.
func TestForeignProxyCannotExtendDeliveryWindow(t *testing.T) {
	f := newControlFixture(t)
	f.server.opts.Proxy.Deliveries = deliveryProofs{}
	keys := addKeyedProxies(f, map[int]string{3: "edge-3", 4: "edge-4"})
	assigned, foreign := keys[3], keys[4]
	dropped := func(node string) float64 {
		return testutil.ToFloat64(nodeDeliveriesDropped.WithLabelValues(node, deliveryUnassignedSession))
	}
	foreignBefore, assignedBefore := dropped("4"), dropped("3")

	// The foreign proxy lists the session with the proof it does not have,
	// with a proof of its own for another session, and with none.
	steal := testReport("1800000000000000000", 1, "play-1", "play-2", "play-3")
	steal.Sessions[0].DeliveryProof = proofFor(3, "play-1")
	steal.Sessions[1].DeliveryProof = proofFor(4, "play-other")
	steal.Deliveries = []nodesessions.DeliveryRecord{
		{SessionID: "play-1", Kind: nodesessions.DeliveryKindMedia},
		{SessionID: "play-2", Kind: nodesessions.DeliveryKindMedia},
		{SessionID: "play-3", Kind: nodesessions.DeliveryKindContact},
	}
	if got := f.serve(4, foreign, http.MethodPost, PathReport, steal, nil); got.Code != http.StatusNoContent {
		t.Fatalf("foreign report: %d %s", got.Code, got.Body.String())
	}
	recent, err := nodesessions.RecentDeliveries(t.Context(), f.redis, []string{"play-1", "play-2", "play-3"})
	if err != nil {
		t.Fatal(err)
	}
	if len(recent) != 0 {
		t.Fatalf("the foreign proxy dated sessions it was not assigned: %v", recent)
	}
	if got := dropped("4") - foreignBefore; got != 3 {
		t.Fatalf("unassigned_session drops of node 4 = %v, want 3", got)
	}

	// The assigned proxy's proof is accepted, and only its record is
	// written.
	own := testReport("1800000000000000000", 1, "play-1")
	own.Sessions[0].DeliveryProof = proofFor(3, "play-1")
	own.Deliveries = []nodesessions.DeliveryRecord{{SessionID: "play-1", Kind: nodesessions.DeliveryKindMedia, AgeMillis: 2000}}
	if got := f.serve(3, assigned, http.MethodPost, PathReport, own, nil); got.Code != http.StatusNoContent {
		t.Fatalf("assigned report: %d %s", got.Code, got.Body.String())
	}
	recent, err = nodesessions.RecentDeliveries(t.Context(), f.redis, []string{"play-1"})
	if err != nil {
		t.Fatal(err)
	}
	if age := time.Since(recent["play-1"].Media); age < time.Second || age > 4*time.Second {
		t.Fatalf("assigned proxy's media delivery %v ago, want 2s", age)
	}
	if got := dropped("3") - assignedBefore; got != 0 {
		t.Fatalf("the assigned proxy's record was dropped (%v)", got)
	}
	stored, err := f.redis.Get(t.Context(), "silo:sessions:n3:play-1").Result()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, "delivery_proof") || strings.Contains(stored, "proof:") {
		t.Fatalf("the stored session record keeps the proof: %s", stored)
	}
}

// Without a verifier the core keeps the earlier rule: a listed session is
// enough, with or without a proof.
func TestDeliveriesWithoutAVerifierNeedOnlyAListedSession(t *testing.T) {
	f := newControlFixture(t)
	key := f.addKeyedProxy(3, "edge-3")
	report := testReport("1800000000000000000", 1, "play-1")
	report.Deliveries = []nodesessions.DeliveryRecord{{SessionID: "play-1", Kind: nodesessions.DeliveryKindMedia}}
	if got := f.serve(3, key, http.MethodPost, PathReport, report, nil); got.Code != http.StatusNoContent {
		t.Fatalf("report: %d %s", got.Code, got.Body.String())
	}
	if recent, err := nodesessions.RecentDeliveries(t.Context(), f.redis, []string{"play-1"}); err != nil || len(recent) != 1 {
		t.Fatalf("listed session's record not written: %v %v", recent, err)
	}
}

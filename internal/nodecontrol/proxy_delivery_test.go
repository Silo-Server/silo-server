package nodecontrol

import (
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/nodesessions"
)

// A proxy's delivery records are written for the sessions its report lists.
func TestProxyDeliveriesNeedOnlyAListedSession(t *testing.T) {
	f := newControlFixture(t)
	key := f.addKeyedProxy(3, "edge-3")
	report := testReport("1800000000000000000", 1, "play-1")
	report.Deliveries = []nodesessions.DeliveryRecord{
		{SessionID: "play-1", Kind: nodesessions.DeliveryKindMedia},
		{SessionID: "play-unlisted", Kind: nodesessions.DeliveryKindMedia},
	}
	if got := f.serve(3, key, http.MethodPost, PathReport, report, nil); got.Code != http.StatusNoContent {
		t.Fatalf("report: %d %s", got.Code, got.Body.String())
	}
	recent, err := nodesessions.RecentDeliveries(t.Context(), f.redis, []string{"play-1", "play-unlisted"})
	if err != nil {
		t.Fatal(err)
	}
	if _, listed := recent["play-1"]; !listed || len(recent) != 1 {
		t.Fatalf("delivery records written = %v, want the listed session's alone", recent)
	}
}

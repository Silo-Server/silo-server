package nodesessions

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// A reporting tracker lists each session with the latest delivery proof a
// request of it carried, a request without one keeping the one before; a
// report cut to fit carries the proofs of the sessions it keeps only.
func TestTruncatedReportCarriesProofOnlyForIncludedSessions(t *testing.T) {
	tr := NewReportingTracker("http://proxy", "proxy", "proxy")
	ctx := context.Background()
	held := tr.Hold(ctx, SessionInfo{SessionID: "held", Type: "remux", DeliveryProof: "proof-held"})
	defer held(ctx)
	tr.Touch(ctx, SessionInfo{SessionID: "touched", Type: "transcode", DeliveryProof: "proof-1"})
	tr.Touch(ctx, SessionInfo{SessionID: "touched", Type: "transcode", DeliveryProof: "proof-2"})
	tr.Touch(ctx, SessionInfo{SessionID: "touched", Type: "transcode"})

	report := tr.ReportSnapshot()
	proofs := map[string]string{}
	for _, session := range report.Sessions {
		proofs[session.SessionID] = session.DeliveryProof
	}
	if proofs["held"] != "proof-held" || proofs["touched"] != "proof-2" {
		t.Fatalf("proofs %v, want held's and touched's latest", proofs)
	}

	cut := report.Limit(1)
	if len(cut.Sessions) != 1 || cut.Sessions[0].SessionID != "held" || cut.Sessions[0].DeliveryProof != "proof-held" {
		t.Fatalf("truncated report %+v, want the held session with its proof alone", cut.Sessions)
	}

	// A session that left the reports takes its proof with it.
	tr.Remove(ctx, "touched")
	tr.ReportSnapshot()
	tr.mu.Lock()
	_, kept := tr.proofs["touched"]
	tr.mu.Unlock()
	if kept {
		t.Fatal("the proof of a session no report lists is kept")
	}
}

// A delivery proof is for the report only: a tracker with Redis never
// writes it into the session record, and the core never stores it.
func TestDeliveryProofIsNeverStored(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	ctx := context.Background()

	tr := NewTracker(rdb, "http://proxy", "proxy", "proxy")
	release := tr.Hold(ctx, SessionInfo{SessionID: "play-1", Type: "remux", DeliveryProof: "secret-proof"})
	defer release(ctx)
	tr.Touch(ctx, SessionInfo{SessionID: "play-2", Type: "transcode", DeliveryProof: "secret-proof"})
	tr.waitWrites(ctx)

	err := IngestNodeSessions(ctx, rdb, 3, "http://edge", "edge",
		[]SessionInfo{{SessionID: "play-3", Type: "direct_play", DeliveryProof: "secret-proof", StartedAt: time.Now().Format(time.RFC3339)}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	keys := mr.Keys()
	if len(keys) == 0 {
		t.Fatal("nothing written")
	}
	for _, key := range keys {
		if value, err := mr.Get(key); err == nil && strings.Contains(value, "secret-proof") {
			t.Fatalf("%s stores the proof: %s", key, value)
		}
	}
}

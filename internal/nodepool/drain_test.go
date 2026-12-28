package nodepool

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func drainingNode(id int, url string, activeJobs int) *Node {
	n := transcodeNode(id, url, nil, activeJobs)
	n.DrainRequested = true
	return n
}

// A drained node's sessions finish while new ones go elsewhere, including when
// the drained node is the least loaded.
func TestDrainingNodeTakesNoNewSession(t *testing.T) {
	f := newFixture([]*Node{proxyNode(1, "http://proxy", nil)}, []*Node{
		drainingNode(2, "http://tc-draining", 0),
		transcodeNode(3, "http://tc-busy", nil, 5),
	})

	plan := f.planner.PlanSession("s1", "", true, 0)
	if plan.TranscodeNode == nil || plan.TranscodeNode.URL != "http://tc-busy" {
		t.Fatalf("new session placed on %+v, want tc-busy", plan.TranscodeNode)
	}
	local := f.planner.PlanTranscodeSessionWithLocalEgress("s2", "", nil)
	if local.TranscodeNode == nil || local.TranscodeNode.URL != "http://tc-busy" {
		t.Fatalf("local-egress session placed on %+v, want tc-busy", local.TranscodeNode)
	}
}

// Planning a session again (a Jellyfin client re-requesting its master
// playlist) must keep it on the draining node that runs it; with no other node
// available, excluding it would tear the stream down.
func TestDrainingNodeKeepsItsCurrentSession(t *testing.T) {
	f := newFixture([]*Node{proxyNode(1, "http://proxy", nil)}, []*Node{drainingNode(2, "http://tc-draining/", 1)})

	plan := f.planner.PlanSession("s1", "http://tc-draining/", true, 0)
	if plan.TranscodeNode == nil || plan.TranscodeNode.URL != "http://tc-draining" {
		t.Fatalf("current session planned onto %+v, want its draining node", plan.TranscodeNode)
	}
	if other := f.planner.PlanSession("s2", "http://tc-elsewhere", true, 0); other.TranscodeNode != nil {
		t.Fatalf("a session from another node was placed on the draining node: %+v", other.TranscodeNode)
	}
}

// newStatsHealthNodeFunc is newStatsHealthNode with a body read per request,
// so a test can change what the node answers between checks.
func newStatsHealthNodeFunc(t *testing.T, body func() string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/health" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body()))
	}))
	t.Cleanup(server.Close)
	return server.URL
}

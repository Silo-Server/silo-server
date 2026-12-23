package nodepool

import (
	"encoding/json"
	"testing"
)

// withJobsByKind gives a node a health report that breaks its jobs down by
// kind, the way CheckNode stores one. A nil breakdown is a node from before job
// kinds that reports only its total.
func withJobsByKind(t *testing.T, n *Node, total int, jobs map[JobKind]int) *Node {
	t.Helper()
	n.ActiveJobs = total
	if jobs != nil {
		stats, err := json.Marshal(map[string]any{"active_jobs_by_kind": jobs})
		if err != nil {
			t.Fatal(err)
		}
		n.LastStats = stats
	}
	return n
}

func TestTranscodeSelectionBalancesEachJobKind(t *testing.T) {
	cases := []struct {
		name   string
		aTotal int
		a      map[JobKind]int
		bTotal int
		b      map[JobKind]int
		kind   JobKind
		want   string
	}{
		{
			name:   "a video encode goes to the node with fewer encodes, though it runs more jobs",
			aTotal: 3, a: map[JobKind]int{JobKindVideoTranscode: 3},
			bTotal: 5, b: map[JobKind]int{JobKindRemux: 5},
			kind: JobKindVideoTranscode, want: "http://b",
		},
		{
			name:   "a remux goes to the node with fewer remuxes",
			aTotal: 3, a: map[JobKind]int{JobKindVideoTranscode: 3},
			bTotal: 5, b: map[JobKind]int{JobKindRemux: 5},
			kind: JobKindRemux, want: "http://a",
		},
		{
			name:   "level on the kind, the node with fewer jobs in all wins",
			aTotal: 3, a: map[JobKind]int{JobKindVideoTranscode: 1, JobKindAudioTranscode: 2},
			bTotal: 1, b: map[JobKind]int{JobKindVideoTranscode: 1},
			kind: JobKindVideoTranscode, want: "http://b",
		},
		{
			name:   "a node that reports no breakdown makes the pick fall back to total jobs",
			aTotal: 3, a: nil,
			bTotal: 5, b: map[JobKind]int{JobKindRemux: 5},
			kind: JobKindVideoTranscode, want: "http://a",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := withJobsByKind(t, transcodeNode(1, "http://a", nil, 0), tc.aTotal, tc.a)
			b := withJobsByKind(t, transcodeNode(2, "http://b", nil, 0), tc.bTotal, tc.b)
			f := newFixture(nil, []*Node{a, b})

			plan := f.planner.PlanRoute(RouteRequest{SessionID: "s", NeedsTranscode: true, JobKind: tc.kind})
			if plan.TranscodeNode == nil || plan.TranscodeNode.URL != tc.want {
				t.Fatalf("picked %+v, want %s", plan.TranscodeNode, tc.want)
			}
		})
	}
}

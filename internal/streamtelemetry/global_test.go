package streamtelemetry

import (
	"reflect"
	"slices"
	"testing"
	"time"
)

func globalTestParams() ViewParams {
	cfg := DefaultConfig("node")
	return ViewParams{Freshness: cfg.Freshness, MembershipTTL: cfg.MembershipTTL, MaxMergedSessions: cfg.MaxMergedSessions, MaxMergedTransfers: cfg.MaxMergedTransfers,
		MaxViewerIPsPerSession: cfg.MaxViewerIPsPerSession, MaxDeviceIDsPerSession: cfg.MaxDeviceIDsPerSession,
		MaxClientVariantsPerSession: cfg.MaxClientVariantsPerSession, MaxUserAgentsPerSession: cfg.MaxClientVariantsPerSession,
		MaxMediaFileIDsPerSession: cfg.MaxMediaFileIDsPerSession, MaxPlayMethodsPerSession: cfg.MaxPlayMethodsPerSession,
		MaxTokenIssuedAtPerSession: cfg.MaxTokenIssuedAtPerSession, MaxRoutesPerSession: cfg.MaxRoutesPerSession,
		MaxIdentityConflictsPerSession: cfg.MaxIdentityConflictsPerSession}
}

func globalSet(at time.Time, snapshots ...Snapshot) PublisherSet {
	set := PublisherSet{Snapshots: snapshots}
	for _, snapshot := range snapshots {
		set.Members = append(set.Members, Member{PublisherID: snapshot.PublisherID, LastHeartbeat: at})
	}
	return set
}

func viewerRoute(bytes int64) RouteActivityView {
	return RouteActivityView{Method: "GET", Pattern: "/stream", Role: RoleViewerEgress, BytesAccepted: bytes}
}

func TestBuildGlobalViewMergeRules(t *testing.T) {
	at := time.Unix(1_700_000_000, 0)
	claim := at.Add(-time.Minute)
	firstSeen := at.Add(-2 * time.Minute)
	one := Snapshot{PublisherID: "p1", NodeID: "n1", PublisherEpoch: 1, Sequence: 1, CapturedAt: at,
		Sessions: []SessionView{{SessionID: "session", Subject: UserSubject(1), ProfileID: "profile", MediaFileID: 10, PlayMethod: "direct",
			StartedAt: firstSeen, StartedAtSource: StartedAtSourceFirstSeen, StartedAtDegraded: true, ViewerIPs: []string{"192.0.2.1"}, OpenObservations: 2, RequestCount: 3,
			Routes:       []RouteActivityView{viewerRoute(100), {Method: "GET", Pattern: "/relay", Role: RoleInternalRelay, BytesAccepted: 50}},
			MediaFileIDs: []int{10}, PlayMethods: []string{"direct"}}}}
	two := Snapshot{PublisherID: "p2", NodeID: "n2", PublisherEpoch: 2, Sequence: 2, CapturedAt: at,
		Sessions: []SessionView{{SessionID: "session", Subject: UserSubject(1), ProfileID: "profile", MediaFileID: 10, PlayMethod: "remux",
			StartedAt: claim, StartedAtSource: StartedAtSourceClaim, ViewerIPs: []string{"192.0.2.2"}, OpenObservations: 4, RequestCount: 5,
			Routes: []RouteActivityView{viewerRoute(200)}, MediaFileIDs: []int{10, 11}, PlayMethods: []string{"remux"}}}}
	view := BuildGlobalView(globalSet(at, one, two), at, globalTestParams())
	if !view.Complete || len(view.Sessions) != 1 {
		t.Fatalf("view = %+v", view)
	}
	session := view.Sessions[0]
	if !reflect.DeepEqual(session.ViewerIPs, []string{"192.0.2.1", "192.0.2.2"}) {
		t.Fatalf("viewer IPs = %v", session.ViewerIPs)
	}
	if session.OpenObservations != 6 || session.RequestCount != 8 {
		t.Fatalf("counts = open %d requests %d", session.OpenObservations, session.RequestCount)
	}
	if session.ViewerBytesAccepted != 300 || session.RelayBytesAccepted != 50 {
		t.Fatalf("bytes = viewer %d relay %d", session.ViewerBytesAccepted, session.RelayBytesAccepted)
	}
	if !session.StartedAt.Equal(claim) || session.StartedAtSource != StartedAtSourceClaim {
		t.Fatalf("started = %v %s", session.StartedAt, session.StartedAtSource)
	}
	if !session.StartedAtDegraded {
		t.Fatal("degraded first_seen contributor was not carried")
	}
	if !reflect.DeepEqual(session.PlayMethods, []string{"direct", "remux"}) {
		t.Fatalf("play methods = %v", session.PlayMethods)
	}
}

func TestBuildGlobalViewCompleteness(t *testing.T) {
	at := time.Now()
	params := globalTestParams()
	fresh := Snapshot{PublisherID: "p", NodeID: "n", CapturedAt: at}
	tests := []struct {
		name     string
		set      PublisherSet
		reason   string
		complete bool
	}{
		{name: "fresh", set: globalSet(at, fresh), complete: true},
		{name: "stale", set: PublisherSet{Members: []Member{{PublisherID: "p", LastHeartbeat: at}}, Snapshots: []Snapshot{{PublisherID: "p", NodeID: "n", CapturedAt: at.Add(-params.Freshness - time.Second)}}}, reason: "missing_publisher"},
		{name: "never published", set: PublisherSet{Members: []Member{{PublisherID: "p", LastHeartbeat: at}}}, reason: "missing_publisher"},
		{name: "departed", set: PublisherSet{Members: []Member{{PublisherID: "p", LastHeartbeat: at.Add(-params.MembershipTTL - time.Second)}}}, complete: true},
		{name: "publisher truncated", set: globalSet(at, func() Snapshot { value := fresh; value.Truncated = true; return value }()), reason: "publisher_truncated"},
		{name: "reader truncated", set: PublisherSet{Members: globalSet(at, fresh).Members, Snapshots: []Snapshot{fresh}, Truncated: true}, reason: "truncated"},
		{name: "decode errors", set: PublisherSet{Members: globalSet(at, fresh).Members, Snapshots: []Snapshot{fresh}, Errors: []PublisherError{{PublisherID: "p", DecodeErrors: 1, Reason: "decode"}}}, reason: "decode_errors"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			view := BuildGlobalView(test.set, at, params)
			if view.Complete != test.complete {
				t.Fatalf("complete = %v, reasons %v", view.Complete, view.IncompleteReasons)
			}
			if test.reason != "" && !slices.Contains(view.IncompleteReasons, test.reason) {
				t.Fatalf("reasons = %v", view.IncompleteReasons)
			}
			if (test.name == "stale" || test.name == "never published") && len(view.MissingPublishers) != 1 {
				t.Fatalf("missing = %+v", view.MissingPublishers)
			}
		})
	}
}

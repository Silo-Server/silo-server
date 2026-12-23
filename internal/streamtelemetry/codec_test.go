package streamtelemetry

import (
	"reflect"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/httpstream"
)

func populatedSessionView() SessionView {
	t1 := time.Unix(1_700_000_000, 123)
	t2 := time.Unix(1_700_000_100, 456)
	return SessionView{
		Subject: Subject{Kind: SubjectUser, ID: "42"}, ProfileID: "家庭", SessionID: "session-1", MediaFileID: 7, PlayMethod: "direct",
		MediaFileIDs: []int{7, 8}, MediaFileIDsOverflowed: true, PlayMethods: []string{"direct", "remux"}, PlayMethodsOverflowed: true,
		StartedAt: t1, StartedAtSource: StartedAtSourceClaim, StartedAtDegraded: true, BytesAccepted: 99,
		LastByteAccepted: t2, LastObservationEnd: time.Time{}, OpenObservations: 2, RealtimeConnectionAlive: true, RequestCount: 3,
		Routes: []RouteActivityView{{Method: "GET", Pattern: "/媒体/{id}", Role: RoleViewerEgress, Class: ClassPlayback, CapRelevant: true, Open: 1, Requests: 2, BytesAccepted: 90, LastByteAccepted: t2}}, RoutesOverflowed: true,
		ViewerIPs: []string{"192.0.2.1"}, ViewerIPsOverflowed: true, DeviceIDs: []string{"device"}, DeviceIDsOverflowed: true,
		ClientVariants: []ClientVariant{{Name: "客户端", Version: "1", Build: "2", Channel: "beta"}}, ClientVariantsOverflowed: true,
		Transports: []Transport{{PathKind: PathKindDirect, Class: "direct", HostID: "api", AddressFamily: "ipv6", LocalPort: 8094, PeerPort: 41641, PathGeneration: 1<<63 + 5}}, TransportsOverflowed: true,
		UserAgents: []string{"播放器/日本語 🚀"}, UserAgentsOverflowed: true, TokenIssuedAts: []time.Time{t1, {}}, TokenIssuedAtsOverflowed: true,
		TokenIssuedAtSources: map[TokenIssuedAtSource]int64{TokenIssuedAtSourceVerified: 2, TokenIssuedAtSource("future"): 1},
		Outcomes:             map[httpstream.StreamOutcome]int64{httpstream.OutcomeCompleted: 1, httpstream.StreamOutcome("future_outcome"): 2},
		HasIdentityConflict:  true, IdentityConflicts: []IdentityConflict{{Field: "profile_id", Existing: "a", Offered: "b", ObservedAt: t2}}, IdentityConflictsOverflowed: true,
	}
}

func TestSessionCodecRoundTrip(t *testing.T) {
	want := populatedSessionView()
	encoded, err := encodeSession(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeSession(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip mismatch\n got: %#v\nwant: %#v", got, want)
	}
}

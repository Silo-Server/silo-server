package streamtelemetry

import (
	"bytes"
	"errors"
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

func TestTransferCodecRoundTrip(t *testing.T) {
	want := TransferView{ID: "transfer", Subject: Subject{Kind: SubjectIP, ID: "203.0.113.4"}, ProfileID: "p", MediaFileID: 5,
		Method: "GET", Pattern: "/download", Role: RoleViewerEgress, BytesAccepted: 12, LastByteAccepted: time.Unix(10, 11),
		OpenObservations: 1, RequestCount: 2, ViewerIP: "203.0.113.4", DeviceID: "d", Client: ClientVariant{Name: "c"}, UserAgent: "ua",
		Outcomes: map[httpstream.StreamOutcome]int64{httpstream.OutcomeCompleted: 1}}
	encoded, err := encodeTransfer(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeTransfer(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip mismatch\n got: %#v\nwant: %#v", got, want)
	}
}

func TestCodecRejectsMalformedAndUnsupportedWithoutPanic(t *testing.T) {
	for name, data := range map[string][]byte{"truncated": []byte(`{"v":1`), "unsupported": []byte(`{"v":999}`)} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recovered := recover(); recovered != nil {
					t.Fatalf("decode panicked: %v", recovered)
				}
			}()
			_, err := decodeSession(data)
			if err == nil {
				t.Fatal("decode succeeded")
			}
			if name == "unsupported" {
				var unsupported errUnsupportedCodecVersion
				if !errors.As(err, &unsupported) {
					t.Fatalf("error = %T %v", err, err)
				}
			}
		})
	}
}

func TestCodecRejectsNegativeCounter(t *testing.T) {
	if _, err := decodeSession([]byte(`{"v":1,"ba":-1}`)); err == nil {
		t.Fatal("negative counter accepted")
	}
	if _, err := decodeMeta([]byte(`{"v":1,"do":-1}`)); err == nil {
		t.Fatal("negative metadata counter accepted")
	}
}

func TestCodecOmitsZeroDefaultFieldsAndDecodesLegacyPayload(t *testing.T) {
	minimal := SessionView{
		Subject:          UserSubject(42),
		SessionID:        "sess-1",
		MediaFileID:      7,
		PlayMethod:       "direct",
		BytesAccepted:    1024,
		OpenObservations: 1,
		RequestCount:     2,
	}
	encoded, err := encodeSession(minimal)
	if err != nil {
		t.Fatal(err)
	}
	// None of the zero-default overflow flags or empty slices/maps should be emitted.
	for _, unexpected := range []string{`"mfido":`, `"pmo":`, `"ro":`, `"ipso":`, `"hic":`, `"ics":`, `"out":`, `"tis":`} {
		if bytes.Contains(encoded, []byte(unexpected)) {
			t.Fatalf("encoded session still contains zero field %s: %s", unexpected, encoded)
		}
	}
	decoded, err := decodeSession(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.SessionID != minimal.SessionID || decoded.BytesAccepted != minimal.BytesAccepted || decoded.HasIdentityConflict {
		t.Fatalf("decoded minimal session = %+v", decoded)
	}
	// A legacy payload with explicit zero/false/null fields must still decode cleanly.
	legacy := []byte(`{"v":1,"sub":{"k":"user","id":"42"},"pid":"","sid":"sess-1","mfid":7,"pm":"direct","mfids":null,"mfido":false,"pms":null,"pmo":false,"st":0,"sts":"","std":false,"ba":1024,"lb":0,"le":0,"oo":1,"rt":false,"rc":2,"routes":null,"ro":false,"ips":null,"ipso":false,"dids":null,"didso":false,"clients":null,"clientso":false,"tps":null,"tpso":false,"uas":null,"uaso":false,"tiats":null,"tiatso":false,"tis":null,"out":null,"hic":false,"ics":null,"icso":false}`)
	fromLegacy, err := decodeSession(legacy)
	if err != nil {
		t.Fatalf("decode legacy session: %v", err)
	}
	if !reflect.DeepEqual(fromLegacy, decoded) {
		t.Fatalf("legacy decode mismatch:\ngot:  %#v\nwant: %#v", fromLegacy, decoded)
	}
}

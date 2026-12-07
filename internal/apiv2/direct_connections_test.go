package apiv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/directconn"
)

// manyPeers lists three direct devices on two accounts.
type manyPeers struct{ fakeDirectConnections }

func (manyPeers) Peers(context.Context) ([]directconn.Peer, bool) {
	endpoint := netip.MustParseAddrPort("203.0.113.9:41641")
	return []directconn.Peer{
		{UserID: 7, DeviceID: "device-tv", Endpoint: endpoint, LocalPort: 8094, Since: fixedTime()},
		{UserID: 7, DeviceID: "device-settings-only", Endpoint: endpoint, LocalPort: 8094, Since: fixedTime()},
		{UserID: 8, DeviceID: "device-tv", Endpoint: endpoint, LocalPort: 8094, Since: fixedTime()},
	}, true
}

func TestAdminDirectConnectionsCapabilities(t *testing.T) {
	deps := pilotDeps(nil, nil)
	deps.DirectConnections = fakeDirectConnections{}
	h := newTestHandler(t, deps)
	path := Prefix + "/admin/direct-connections/capabilities"
	requireProblem(t, do(t, h, http.MethodGet, path, "", nil), TypeAuthenticationRequired)
	requireProblem(t, do(t, h, http.MethodGet, path, "", bearer(memberToken)), TypePermissionDenied)
	requireProblem(t, do(t, h, http.MethodGet, path, "", with(bearer(adminToken), "X-Profile-Id", "p-owner")), TypePermissionDenied)
	rec := do(t, h, http.MethodGet, path, "", actingRequestAdmin)
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Code, rec.Body.String())
	}
	var got struct {
		Revision string `json:"revision"`
		State    string `json:"state"`
		Allowed  bool   `json:"allowed"`
		Status   bool   `json:"status"`
		Refresh  bool   `json:"refresh"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Revision == "" || got.State != StateAvailable || !got.Allowed || !got.Status || !got.Refresh {
		t.Fatalf("capabilities = %+v", got)
	}
	deps.DirectConnections = nil
	rec = do(t, newTestHandler(t, deps), http.MethodGet, path, "", actingRequestAdmin)
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.State != StateNotConfigured || got.Allowed || !got.Status || !got.Refresh {
		t.Fatalf("unconfigured capabilities = %+v", got)
	}
}

func TestAdminDirectConnectionsStatus(t *testing.T) {
	h := newTestHandler(t, pilotDeps(nil, nil))
	rec := do(t, h, http.MethodGet, Prefix+"/admin/direct-connections/status", "", actingRequestAdmin)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
}

type failingDirectConnections struct{}

func (failingDirectConnections) Status(context.Context, bool) (directconn.Status, error) {
	return directconn.Status{}, errors.New("settings read: connection refused")
}

func (failingDirectConnections) Peers(context.Context) ([]directconn.Peer, bool) { return nil, false }

// A failed settings read is a temporary dependency failure, not an internal error.
func TestAdminDirectConnectionsStatusSettingsFailure(t *testing.T) {
	deps := pilotDeps(nil, nil)
	deps.DirectConnections = failingDirectConnections{}
	rec := do(t, newTestHandler(t, deps), http.MethodGet, Prefix+"/admin/direct-connections/status", "", actingRequestAdmin)
	requireProblem(t, rec, TypeDependencyUnavailable)
	if rec.Header().Get("Retry-After") == "" {
		t.Fatalf("503 without Retry-After: %v", rec.Header())
	}
}

// TestAdminDirectConnectionPeers: only the acting administrator reads the peers,
// since they carry observed addresses and ports.
func TestAdminDirectConnectionPeers(t *testing.T) {
	deps := pilotDeps(nil, nil)
	deps.DirectConnections = fakeDirectConnections{}
	h := newTestHandler(t, deps)
	path := Prefix + "/admin/direct-connections/peers"
	requireProblem(t, do(t, h, http.MethodGet, path, "", nil), TypeAuthenticationRequired)
	requireProblem(t, do(t, h, http.MethodGet, path, "", bearer(memberToken)), TypePermissionDenied)
	requireProblem(t, do(t, h, http.MethodGet, path, "", with(bearer(adminToken), "X-Profile-Id", "p-owner")), TypePermissionDenied)
	rec := do(t, h, http.MethodGet, path, "", actingRequestAdmin)
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Code, rec.Body.String())
	}
	var got DirectConnectionPeerCollection
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Items) != 1 {
		t.Fatalf("peers = %+v, want one", got.Items)
	}
	peer := got.Items[0]
	if peer.Host.ID != "api" || peer.UserID != "7" || peer.DeviceID != "living-room-tv" || peer.Class != "direct" ||
		peer.AddressFamily != "ipv4" || peer.PeerEndpoint != "127.0.0.1:41641" || peer.LocalPort != 8094 {
		t.Fatalf("peer = %+v", peer)
	}
	deps.DirectConnections = nil
	requireProblem(t, do(t, newTestHandler(t, deps), http.MethodGet, path, "", actingRequestAdmin), TypeDependencyUnavailable)
}

// noEnginePeers is a replica that does not run the engine: it holds no devices.
type noEnginePeers struct{ fakeDirectConnections }

func (noEnginePeers) Peers(context.Context) ([]directconn.Peer, bool) { return nil, false }

// TestPeersSayWhetherTheReplicaRunsTheEngine: every page carries engine_running,
// true from a replica that runs the engine and false, with no rows, from one that
// does not, for the first page, a search and a page read with a cursor. The key is
// present in both states, so a client can tell false from a server that omits it.
func TestPeersSayWhetherTheReplicaRunsTheEngine(t *testing.T) {
	// A cursor from a replica that runs the engine, read on both replicas below: the
	// replicas share the cursor secret.
	cursor := getPeers(t, fivePeerHandler(t, &peerNameReads{}), "limit=2").Page.NextCursor
	for _, tc := range []struct {
		name    string
		service DirectConnectionsService
		running bool
	}{
		{"a replica that runs the engine", fivePeers{}, true},
		{"a replica without the engine", noEnginePeers{}, false},
	} {
		deps := pilotDeps(nil, nil)
		deps.CursorSecret = []byte("synthetic-direct-peers-cursor-key")
		deps.DirectConnections = tc.service
		deps.AdminAccountDevices = &peerNameReads{}
		h := newTestHandler(t, deps)
		for _, query := range []string{"", "q=zz", "limit=2&cursor=" + url.QueryEscape(cursor)} {
			rec := do(t, h, http.MethodGet, Prefix+"/admin/direct-connections/peers?"+query, "", actingRequestAdmin)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s, peers?%s = %d: %s", tc.name, query, rec.Code, rec.Body.String())
			}
			var raw map[string]json.RawMessage
			if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
				t.Fatal(err)
			}
			if got := string(raw["engine_running"]); got != strconv.FormatBool(tc.running) {
				t.Fatalf("%s, peers?%s: engine_running = %q, want %t in %s", tc.name, query, got, tc.running, rec.Body.String())
			}
			var page DirectConnectionPeerCollection
			if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
				t.Fatal(err)
			}
			if !tc.running && (len(page.Items) != 0 || page.Total != 0 || page.Page.HasMore) {
				t.Fatalf("%s, peers?%s: %+v, want an empty page with a total of 0", tc.name, query, page)
			}
		}
	}
}

// TestAdminDirectConnectionPeerNames: the read lists each account's devices once,
// however many of its devices are peers, and names each peer from that list.
func TestAdminDirectConnectionPeerNames(t *testing.T) {
	deps := pilotDeps(nil, nil)
	deps.DirectConnections = manyPeers{}
	accountDevices := &fakeAdminAccountDevices{rows: fixtureAdminUserDevices()}
	for i := range accountDevices.rows {
		accountDevices.rows[i].Username = "alice"
	}
	deps.AdminAccountDevices = accountDevices
	rec := do(t, newTestHandler(t, deps), http.MethodGet, Prefix+"/admin/direct-connections/peers", "", actingRequestAdmin)
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Code, rec.Body.String())
	}
	var got DirectConnectionPeerCollection
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if accountDevices.calls != 2 {
		t.Fatalf("account device reads = %d for three peers on two accounts, want 2", accountDevices.calls)
	}
	names := make([][2]string, len(got.Items))
	for i, item := range got.Items {
		names[i] = [2]string{item.Username, item.DeviceName}
	}
	want := [][2]string{{"alice", "Apple TV"}, {"alice", "Living Room"}, {"alice", "Apple TV"}}
	if len(names) != len(want) || names[0] != want[0] || names[1] != want[1] || names[2] != want[2] {
		t.Fatalf("peer names = %v, want %v", names, want)
	}
}

func TestAdminDirectConnectionPeerAccountNameWithoutInventory(t *testing.T) {
	deps := pilotDeps(nil, nil)
	deps.DirectConnections = fakeDirectConnections{}
	deps.AdminAccountDevices = &fakeAdminAccountDevices{rows: []handlers.AdminUserDeviceView{}, usernames: map[int]string{7: "sample"}}
	rec := do(t, newTestHandler(t, deps), http.MethodGet, Prefix+"/admin/direct-connections/peers", "", actingRequestAdmin)
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Code, rec.Body.String())
	}
	var got DirectConnectionPeerCollection
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Items) != 1 {
		t.Fatalf("peers = %d, want one", len(got.Items))
	}
	if got.Items[0].Username != "sample" {
		t.Fatalf("peer username = %q, want sample without device inventory", got.Items[0].Username)
	}
}

// observedFeatures answers a status with a reachability row that carries a time
// and an ipv4 row that does not.
type observedFeatures struct{ fakeDirectConnections }

func (observedFeatures) Status(context.Context, bool) (directconn.Status, error) {
	return directconn.Status{CheckedAt: fixedTime(), Knobs: []directconn.Knob{}, Features: []directconn.Feature{
		{Feature: "reachability", Kind: "network", State: "on", ObservedAt: time.Date(2026, 11, 1, 10, 0, 0, 400_000_000, time.UTC)},
		{Feature: "ipv4", Kind: "network", State: "on", Detail: "203.0.113.5:41641"},
	}}, nil
}

// The status shows when an outside device last reached the server on the row
// that has one, and no observed_at key on any other row.
func TestAdminDirectConnectionsStatusObservedAt(t *testing.T) {
	deps := pilotDeps(nil, nil)
	deps.DirectConnections = observedFeatures{}
	rec := do(t, newTestHandler(t, deps), http.MethodGet, Prefix+"/admin/direct-connections/status", "", actingRequestAdmin)
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Code, rec.Body.String())
	}
	var got struct {
		Hosts []struct {
			Features []map[string]json.RawMessage `json:"features"`
		} `json:"hosts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Hosts) != 1 || len(got.Hosts[0].Features) != 2 {
		t.Fatalf("hosts = %s", rec.Body.String())
	}
	reachability, ipv4 := got.Hosts[0].Features[0], got.Hosts[0].Features[1]
	if string(reachability["observed_at"]) != `"2026-11-01T10:00:00.400Z"` {
		t.Fatalf("reachability observed_at = %s, want \"2026-11-01T10:00:00.400Z\"; body %s", reachability["observed_at"], rec.Body.String())
	}
	if _, ok := ipv4["observed_at"]; ok {
		t.Fatalf("the ipv4 row has an observed_at key: %s", rec.Body.String())
	}
}

// threeAccountPeers lists four direct devices on three accounts.
type threeAccountPeers struct{ fakeDirectConnections }

func (threeAccountPeers) Peers(context.Context) ([]directconn.Peer, bool) {
	endpoint := netip.MustParseAddrPort("203.0.113.9:41641")
	return []directconn.Peer{
		{UserID: 7, DeviceID: "device-tv", Endpoint: endpoint, LocalPort: 8094, Since: fixedTime()},
		{UserID: 7, DeviceID: "device-phone", Endpoint: endpoint, LocalPort: 8094, Since: fixedTime()},
		{UserID: 8, DeviceID: "device-tv", Endpoint: endpoint, LocalPort: 8094, Since: fixedTime()},
		{UserID: 9, DeviceID: "device-tv", Endpoint: endpoint, LocalPort: 8094, Since: fixedTime()},
	}, true
}

// peerNameReads is an account device service that records each name read and
// the account IDs it holds.
type peerNameReads struct {
	fakeAdminAccountDevices
	reads [][]int
}

func (f *peerNameReads) ReadAdminPeerNames(_ context.Context, users []int) (map[int]handlers.AdminAccountPeerNames, error) {
	f.reads = append(f.reads, slices.Clone(users))
	names := make(map[int]handlers.AdminAccountPeerNames, len(users))
	for _, user := range users {
		names[user] = handlers.AdminAccountPeerNames{
			Username:    fmt.Sprintf("account-%d", user),
			DeviceNames: map[string]string{"device-tv": fmt.Sprintf("tv-%d", user)},
		}
	}
	return names, nil
}

// TestPeerNamesReadOncePerPoll: the peer list reads every name in one call that
// holds all the accounts of the page, however many accounts there are, and
// shows what the call returns.
func TestPeerNamesReadOncePerPoll(t *testing.T) {
	deps := pilotDeps(nil, nil)
	deps.DirectConnections = threeAccountPeers{}
	reads := &peerNameReads{}
	deps.AdminAccountDevices = reads
	rec := do(t, newTestHandler(t, deps), http.MethodGet, Prefix+"/admin/direct-connections/peers", "", actingRequestAdmin)
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Code, rec.Body.String())
	}
	var got DirectConnectionPeerCollection
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(reads.reads) != 1 {
		t.Fatalf("name reads = %d (%v) for four peers on three accounts, want 1 holding all three account IDs", len(reads.reads), reads.reads)
	}
	if ids := slices.Sorted(slices.Values(reads.reads[0])); !slices.Equal(ids, []int{7, 8, 9}) {
		t.Fatalf("the name read held account IDs %v, want [7 8 9]", ids)
	}
	if reads.calls != 0 {
		t.Fatalf("per-account device reads = %d, want 0", reads.calls)
	}
	names := make([][2]string, len(got.Items))
	for i, item := range got.Items {
		names[i] = [2]string{item.Username, item.DeviceName}
	}
	want := [][2]string{{"account-7", "tv-7"}, {"account-7", ""}, {"account-8", "tv-8"}, {"account-9", "tv-9"}}
	if !slices.Equal(names, want) {
		t.Fatalf("peer names = %v, want %v", names, want)
	}
}

// failingPeerNameReads is an account device service whose name read fails.
type failingPeerNameReads struct {
	fakeAdminAccountDevices
}

func (*failingPeerNameReads) ReadAdminPeerNames(context.Context, []int) (map[int]handlers.AdminAccountPeerNames, error) {
	return nil, errors.New("names unavailable")
}

// TestPeerNamesReadFailureBlanksTheWholePoll: when the one name read fails, the
// list still answers 200 with every peer and no username or device name.
func TestPeerNamesReadFailureBlanksTheWholePoll(t *testing.T) {
	deps := pilotDeps(nil, nil)
	deps.DirectConnections = threeAccountPeers{}
	deps.AdminAccountDevices = &failingPeerNameReads{}
	rec := do(t, newTestHandler(t, deps), http.MethodGet, Prefix+"/admin/direct-connections/peers", "", actingRequestAdmin)
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Code, rec.Body.String())
	}
	var got DirectConnectionPeerCollection
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Items) != 4 {
		t.Fatalf("peers = %d, want 4 despite the failed name read", len(got.Items))
	}
	for i, item := range got.Items {
		if item.Username != "" || item.DeviceName != "" {
			t.Errorf("peer %d names = %q, %q after a failed name read, want both empty", i, item.Username, item.DeviceName)
		}
	}
}

// candidateStatus answers an enabled status with the given endpoint candidates.
type candidateStatus struct {
	fakeDirectConnections
	candidates []directconn.EndpointCandidate
}

func (c candidateStatus) Status(ctx context.Context, refresh bool) (directconn.Status, error) {
	status, err := c.fakeDirectConnections.Status(ctx, refresh)
	status.Enabled = true
	status.EndpointCandidates = c.candidates
	return status, err
}

// The status shows the engine's addresses with their sources, in the engine's
// order, and no endpoint_candidates key when the service has none.
func TestAdminDirectConnectionsStatusEndpointCandidates(t *testing.T) {
	read := func(candidates []directconn.EndpointCandidate) map[string]json.RawMessage {
		deps := pilotDeps(nil, nil)
		deps.DirectConnections = candidateStatus{candidates: candidates}
		rec := do(t, newTestHandler(t, deps), http.MethodGet, Prefix+"/admin/direct-connections/status", "", actingRequestAdmin)
		if rec.Code != http.StatusOK {
			t.Fatal(rec.Code, rec.Body.String())
		}
		var got struct {
			Hosts []map[string]json.RawMessage `json:"hosts"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Hosts) != 1 {
			t.Fatalf("hosts = %s, err %v", rec.Body.String(), err)
		}
		return got.Hosts[0]
	}
	host := read([]directconn.EndpointCandidate{{Endpoint: "198.51.100.7:51820", Source: "announced"}, {Endpoint: "[2001:db8::9]:41641", Source: "stun"}})
	const want = `{"items":[{"endpoint":"198.51.100.7:51820","source":"announced"},{"endpoint":"[2001:db8::9]:41641","source":"stun"}]}`
	var compact bytes.Buffer
	if err := json.Compact(&compact, host["endpoint_candidates"]); err != nil || compact.String() != want {
		t.Fatalf("endpoint_candidates = %s, want %s", host["endpoint_candidates"], want)
	}
	if _, ok := read(nil)["endpoint_candidates"]; ok {
		t.Fatal("a status with no candidates carries an endpoint_candidates key")
	}
}

// fivePeers lists five direct devices on three accounts, in list order.
type fivePeers struct{ fakeDirectConnections }

func (fivePeers) Peers(context.Context) ([]directconn.Peer, bool) {
	endpoint := netip.MustParseAddrPort("127.0.0.1:41641")
	return []directconn.Peer{
		{UserID: 7, DeviceID: "device-phone", Endpoint: endpoint, LocalPort: 8094, Since: fixedTime()},
		{UserID: 7, DeviceID: "device-tv", Endpoint: endpoint, LocalPort: 8094, Since: fixedTime()},
		{UserID: 8, DeviceID: "device-tv", Endpoint: endpoint, LocalPort: 8094, Since: fixedTime()},
		{UserID: 9, DeviceID: "device-tv", Endpoint: endpoint, LocalPort: 8094, Since: fixedTime()},
		{UserID: 9, DeviceID: "device-zz", Endpoint: endpoint, LocalPort: 8094, Since: fixedTime()},
	}, true
}

// incompletePeerNameReads returns the names it read together with the incomplete
// read error, as the per-account provider does when an account cannot be read.
type incompletePeerNameReads struct{ peerNameReads }

func (f *incompletePeerNameReads) ReadAdminPeerNames(ctx context.Context, users []int) (map[int]handlers.AdminAccountPeerNames, error) {
	names, _ := f.peerNameReads.ReadAdminPeerNames(ctx, users)
	return names, handlers.ErrPeerNamesIncomplete
}

func fivePeerHandler(t *testing.T, names AdminAccountDeviceService) http.Handler {
	t.Helper()
	deps := pilotDeps(nil, nil)
	deps.CursorSecret = []byte("synthetic-direct-peers-cursor-key")
	deps.DirectConnections = fivePeers{}
	deps.AdminAccountDevices = names
	return newTestHandler(t, deps)
}

// getPeers reads the peer list with a raw query and requires a 200 page.
func getPeers(t *testing.T, h http.Handler, query string) DirectConnectionPeerCollection {
	t.Helper()
	rec := do(t, h, http.MethodGet, Prefix+"/admin/direct-connections/peers?"+query, "", actingRequestAdmin)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET peers?%s = %d: %s", query, rec.Code, rec.Body.String())
	}
	var got DirectConnectionPeerCollection
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func peerKeys(items []DirectConnectionPeer) []string {
	keys := make([]string, len(items))
	for i, item := range items {
		keys[i] = string(item.UserID) + "/" + item.DeviceID
	}
	return keys
}

// TestPeersPagesJoinWithoutGapOrRepeat: the pages joined by next_cursor give every
// row once, in order, and every page counts all five.
func TestPeersPagesJoinWithoutGapOrRepeat(t *testing.T) {
	h := fivePeerHandler(t, &peerNameReads{})
	var joined []string
	query := "limit=2"
	for i, wantMore := range []bool{true, true, false} {
		page := getPeers(t, h, query)
		if page.Total != 5 || page.Page.HasMore != wantMore || (page.Page.NextCursor != "") != wantMore {
			t.Fatalf("page %d: total %d, page %+v, want total 5 and has_more %t with a cursor only then", i, page.Total, page.Page, wantMore)
		}
		joined = append(joined, peerKeys(page.Items)...)
		query = "limit=2&cursor=" + url.QueryEscape(page.Page.NextCursor)
	}
	want := []string{"7/device-phone", "7/device-tv", "8/device-tv", "9/device-tv", "9/device-zz"}
	if !slices.Equal(joined, want) {
		t.Fatalf("joined pages = %v, want %v", joined, want)
	}
}

// TestPeersFirstPageReadsOnlyItsAccounts: a page names only its own accounts.
func TestPeersFirstPageReadsOnlyItsAccounts(t *testing.T) {
	reads := &peerNameReads{}
	getPeers(t, fivePeerHandler(t, reads), "limit=2")
	if len(reads.reads) != 1 || !slices.Equal(reads.reads[0], []int{7}) {
		t.Fatalf("name reads = %v, want one read of account 7 alone", reads.reads)
	}
}

// TestPeersSearchMatchesNameOrID: q matches a username in any case, a device
// name, or a device ID fragment, and total counts the matches.
func TestPeersSearchMatchesNameOrID(t *testing.T) {
	h := fivePeerHandler(t, &peerNameReads{})
	for _, tc := range []struct {
		q    string
		want []string
	}{
		{"Account-8", []string{"8/device-tv"}},
		{"tv-9", []string{"9/device-tv"}},
		{"zz", []string{"9/device-zz"}},
		{"device-tv", []string{"7/device-tv", "8/device-tv", "9/device-tv"}},
		{"%20zz%20", []string{"9/device-zz"}},
		{"nomatch", []string{}},
	} {
		page := getPeers(t, h, "q="+tc.q)
		if got := peerKeys(page.Items); !slices.Equal(got, tc.want) || page.Total != len(tc.want) || page.Page.HasMore {
			t.Fatalf("q=%s: rows %v, total %d, page %+v; want rows %v, total %d, no next page", tc.q, got, page.Total, page.Page, tc.want, len(tc.want))
		}
	}
}

// TestPeersCursorFromAnotherQueryIsInvalid: a cursor binds the query, and a bad
// one costs no name read.
func TestPeersCursorFromAnotherQueryIsInvalid(t *testing.T) {
	reads := &peerNameReads{}
	h := fivePeerHandler(t, reads)
	first := getPeers(t, h, "q=a&limit=2")
	if first.Page.NextCursor == "" {
		t.Fatalf("q=a&limit=2 gave no next cursor: %+v", first.Page)
	}
	before := len(reads.reads)
	rec := do(t, h, http.MethodGet, Prefix+"/admin/direct-connections/peers?q=b&limit=2&cursor="+url.QueryEscape(first.Page.NextCursor), "", actingRequestAdmin)
	requireProblem(t, rec, TypeInvalidCursor)
	if len(reads.reads) != before {
		t.Fatalf("name reads = %d after the bad cursor, want %d", len(reads.reads), before)
	}
}

// TestPeersSearchWithoutNamesIsUnavailable: a search that cannot read every name
// answers 503; the unfiltered list still answers with the names it has.
func TestPeersSearchWithoutNamesIsUnavailable(t *testing.T) {
	searchPath := Prefix + "/admin/direct-connections/peers?q=a"
	requireProblem(t, do(t, fivePeerHandler(t, &failingPeerNameReads{}), http.MethodGet, searchPath, "", actingRequestAdmin), TypeDependencyUnavailable)
	incomplete := fivePeerHandler(t, &incompletePeerNameReads{})
	requireProblem(t, do(t, incomplete, http.MethodGet, searchPath, "", actingRequestAdmin), TypeDependencyUnavailable)
	page := getPeers(t, incomplete, "")
	if len(page.Items) != 5 || page.Items[0].Username != "account-7" {
		t.Fatalf("the unfiltered read after an incomplete name read = %+v, want 5 rows with the names it returned", page.Items)
	}
}

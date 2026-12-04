package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/directconn"
)

// manyPeers lists three direct devices on two accounts.
type manyPeers struct{ fakeDirectConnections }

func (manyPeers) Peers(context.Context) []directconn.Peer {
	endpoint := netip.MustParseAddrPort("203.0.113.9:41641")
	return []directconn.Peer{
		{UserID: 7, DeviceID: "device-tv", Endpoint: endpoint, LocalPort: 8094, Since: fixedTime()},
		{UserID: 7, DeviceID: "device-settings-only", Endpoint: endpoint, LocalPort: 8094, Since: fixedTime()},
		{UserID: 8, DeviceID: "device-tv", Endpoint: endpoint, LocalPort: 8094, Since: fixedTime()},
	}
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

func (failingDirectConnections) Peers(context.Context) []directconn.Peer { return nil }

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

func (threeAccountPeers) Peers(context.Context) []directconn.Peer {
	endpoint := netip.MustParseAddrPort("203.0.113.9:41641")
	return []directconn.Peer{
		{UserID: 7, DeviceID: "device-tv", Endpoint: endpoint, LocalPort: 8094, Since: fixedTime()},
		{UserID: 7, DeviceID: "device-phone", Endpoint: endpoint, LocalPort: 8094, Since: fixedTime()},
		{UserID: 8, DeviceID: "device-tv", Endpoint: endpoint, LocalPort: 8094, Since: fixedTime()},
		{UserID: 9, DeviceID: "device-tv", Endpoint: endpoint, LocalPort: 8094, Since: fixedTime()},
	}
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
// holds all the accounts of the peer set, however many accounts there are, and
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

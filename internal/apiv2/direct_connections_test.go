package apiv2

import (
	"context"
	"fmt"
	"net/netip"
	"slices"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/directconn"
)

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

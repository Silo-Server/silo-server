package apiv2

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/directconn"
)

// peerHostRole is the role of the API host in a peer row.
const peerHostRole = "api"

// DirectConnectionPeer is one device with a direct path to the API host now.
type DirectConnectionPeer struct {
	Host          NetworkAccessHostRef `json:"host"`
	UserID        ID                   `json:"user_id"`
	Username      string               `json:"username" doc:"Empty when the account's name could not be read"`
	DeviceID      string               `json:"device_id"`
	DeviceName    string               `json:"device_name,omitempty" doc:"Absent when the device has no registered name"`
	Class         string               `json:"class" enum:"direct" doc:"The path class; only direct exists today. A client treats an unknown value as direct"`
	AddressFamily string               `json:"address_family" enum:"ipv4,ipv6"`
	PeerEndpoint  string               `json:"peer_endpoint" doc:"The device's observed UDP address as host:port; not validated as a URI"`
	LocalPort     int                  `json:"local_port" doc:"The API host's UDP port"`
	ConnectedAt   Instant              `json:"connected_at" doc:"When the device's path last became direct"`
}

// DirectConnectionPeerCollection is the whole list: it is bounded by the host's
// peer cache, so it has no pagination.
type DirectConnectionPeerCollection struct {
	Items []DirectConnectionPeer `json:"items"`
}

type DirectConnectionPeerCollectionOutput struct {
	Body DirectConnectionPeerCollection
}

func registerDirectConnectionPeers(reg *Registry) {
	op := humaOp(http.MethodGet, Prefix+"/admin/direct-connections/peers", "listAdminDirectConnectionPeers", "direct-connections", "List the devices that have a direct path to the API host now, with their observed addresses and ports. Needs the acting administrator; no other caller sees an endpoint.")
	Register(reg, Operation{Operation: op, Class: ClassActingAdmin, ServiceBacked: true}, reg.listAdminDirectConnectionPeers)
}

// peerNames reads the names the peer rows show, for every account in the peer
// set at once, so the number of reads does not grow with the accounts. An
// account the read does not return has an empty username and no device names,
// as does every account when the names cannot be read.
func (reg *Registry) peerNames(ctx context.Context, peers []directconn.Peer) map[int]handlers.AdminAccountPeerNames {
	if reg.deps.AdminAccountDevices == nil || len(peers) == 0 {
		return nil
	}
	seen := make(map[int]struct{}, len(peers))
	userIDs := make([]int, 0, len(peers))
	for _, peer := range peers {
		if _, ok := seen[peer.UserID]; !ok {
			seen[peer.UserID] = struct{}{}
			userIDs = append(userIDs, peer.UserID)
		}
	}
	names, err := reg.deps.AdminAccountDevices.ReadAdminPeerNames(ctx, userIDs)
	if err != nil {
		// The list is an admin display and the next poll recovers, so the
		// whole poll shows empty names rather than failing.
		slog.WarnContext(ctx, "reading the names for the direct connection peer list failed", logComponentKey, "apiv2", "error", err)
		return nil
	}
	return names
}

func (reg *Registry) listAdminDirectConnectionPeers(ctx context.Context, _ *struct{}) (*DirectConnectionPeerCollectionOutput, error) {
	if reg.deps.DirectConnections == nil {
		return nil, unavailable("direct connections")
	}
	host := NetworkAccessHostRef{ID: directconn.CapabilityHostID, Role: peerHostRole, Name: "API"}
	peers := reg.deps.DirectConnections.Peers(ctx)
	items := make([]DirectConnectionPeer, 0, len(peers))
	names := reg.peerNames(ctx, peers)
	for _, peer := range peers {
		family := "ipv6"
		if peer.Endpoint.Addr().Unmap().Is4() {
			family = "ipv4"
		}
		item := DirectConnectionPeer{Host: host, UserID: IDFromInt(int64(peer.UserID)), DeviceID: peer.DeviceID, Class: "direct", AddressFamily: family,
			PeerEndpoint: peer.Endpoint.String(), LocalPort: int(peer.LocalPort), ConnectedAt: NewInstant(peer.Since)}
		account := names[peer.UserID]
		item.Username, item.DeviceName = account.Username, account.DeviceNames[peer.DeviceID]
		items = append(items, item)
	}
	return &DirectConnectionPeerCollectionOutput{Body: DirectConnectionPeerCollection{Items: items}}, nil
}

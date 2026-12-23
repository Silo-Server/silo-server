package apiv2

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/directconn"
)

// peerHostRole is the role of the API host in a peer row.
const peerHostRole = "api"

const listAdminDirectConnectionPeersOperation = "listAdminDirectConnectionPeers"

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

// DirectConnectionPeerCollection is one page of the peer list, with the count of
// all devices that match the search.
type DirectConnectionPeerCollection struct {
	Items         []DirectConnectionPeer `json:"items"`
	Page          PageInfo               `json:"page"`
	Total         int                    `json:"total" minimum:"0" doc:"Separate live count; not a snapshot of the page."`
	EngineRunning bool                   `json:"engine_running" doc:"Whether the replica that answered runs the direct connection engine, with its coordination service attached, now. When false the page is empty and says nothing about the devices on other replicas. When true, an empty page means no device past the cursor or matching the search has a direct path to that engine now"`
}

type DirectConnectionPeerCollectionOutput struct {
	Body DirectConnectionPeerCollection
}

// DirectConnectionPeersInput is the peer list's query.
type DirectConnectionPeersInput struct {
	LimitParam
	Cursor string `query:"cursor" maxLength:"8192" doc:"Opaque cursor from page.next_cursor"`
	Query  string `query:"q" maxLength:"200" doc:"Matches the account's username, the device's name or the device ID as a case-insensitive substring; empty after trimming means no search"`
}

// peerPosition is the keyset position of a peer page: the last row it ended on.
type peerPosition struct {
	UserID   int    `json:"u"`
	DeviceID string `json:"d"`
}

func registerDirectConnectionPeers(reg *Registry) {
	op := humaOp(http.MethodGet, Prefix+"/admin/direct-connections/peers", listAdminDirectConnectionPeersOperation, "direct-connections", "List the devices that have a direct path to the API host now, with their observed addresses and ports, as keyset pages ordered by account and device with a separate count. A search reads every account's names and answers 503 when they cannot be read. Needs the acting administrator; no other caller sees an endpoint.")
	cursors := NewCursors(reg.deps.CursorSecret)
	Register(reg, Operation{Operation: op, Class: ClassActingAdmin, ServiceBacked: true}, func(ctx context.Context, in *DirectConnectionPeersInput) (*DirectConnectionPeerCollectionOutput, error) {
		return reg.listAdminDirectConnectionPeers(ctx, cursors, in)
	})
}

// peerNames reads the names the peer rows show for the accounts of peers in one
// call, so the number of reads does not grow with the accounts. It returns the
// names the read gave, which on handlers.ErrPeerNamesIncomplete are the names it
// could read.
func (reg *Registry) peerNames(ctx context.Context, peers []directconn.Peer) (map[int]handlers.AdminAccountPeerNames, error) {
	if len(peers) == 0 {
		return nil, nil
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
	if err != nil && !errors.Is(err, handlers.ErrPeerNamesIncomplete) {
		slog.WarnContext(ctx, "reading the names for the direct connection peer list failed", logComponentKey, "apiv2", "error", err)
		return nil, err
	}
	return names, err
}

func (reg *Registry) listAdminDirectConnectionPeers(ctx context.Context, cursors *Cursors, in *DirectConnectionPeersInput) (*DirectConnectionPeerCollectionOutput, error) {
	if reg.deps.DirectConnections == nil {
		return nil, unavailable("direct connections")
	}
	query := strings.TrimSpace(in.Query)
	scope := CursorScope{OperationID: listAdminDirectConnectionPeersOperation, Security: strconv.Itoa(claimsFrom(ctx).UserID) + "/" + profileFrom(ctx), Filter: "v1/q=" + strconv.Quote(query) + "/limit=" + strconv.Itoa(in.Limit), Sort: "user_id:asc", Tiebreaker: "device_id:asc"}
	var after *peerPosition
	if in.Cursor != "" {
		after = new(peerPosition)
		if p := cursors.Decode(scope, in.Cursor, after); p != nil {
			return nil, p
		}
	}
	list, engineRunning := reg.deps.DirectConnections.Peers(ctx)
	var names map[int]handlers.AdminAccountPeerNames
	if query != "" {
		// A search matches names, so it needs every account's names; without them
		// it cannot tell a missing match from a name it could not read.
		if reg.deps.AdminAccountDevices == nil {
			return nil, unavailable("account device")
		}
		var err error
		if names, err = reg.peerNames(ctx, list); err != nil {
			return nil, unavailable("account device")
		}
		needle := strings.ToLower(query)
		list = slices.DeleteFunc(slices.Clone(list), func(p directconn.Peer) bool {
			account := names[p.UserID]
			return !strings.Contains(strings.ToLower(account.Username), needle) &&
				!strings.Contains(strings.ToLower(account.DeviceNames[p.DeviceID]), needle) &&
				!strings.Contains(strings.ToLower(p.DeviceID), needle)
		})
	}
	total := len(list)
	start := 0
	if after != nil {
		start = len(list)
		if i := slices.IndexFunc(list, func(p directconn.Peer) bool {
			return cmp.Or(cmp.Compare(p.UserID, after.UserID), cmp.Compare(p.DeviceID, after.DeviceID)) > 0
		}); i >= 0 {
			start = i
		}
	}
	end := min(start+in.Limit, len(list))
	page := list[start:end]
	if query == "" && reg.deps.AdminAccountDevices != nil {
		// The unfiltered read is an admin display and the next poll recovers: a
		// failed read blanks the names, an incomplete one keeps those it read.
		names, _ = reg.peerNames(ctx, page)
	}
	next := ""
	if end < len(list) {
		last := page[len(page)-1]
		var err error
		if next, err = cursors.Encode(scope, peerPosition{UserID: last.UserID, DeviceID: last.DeviceID}); err != nil {
			return nil, err
		}
	}
	host := NetworkAccessHostRef{ID: directconn.CapabilityHostID, Role: peerHostRole, Name: "API"}
	items := make([]DirectConnectionPeer, 0, len(page))
	for _, peer := range page {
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
	return &DirectConnectionPeerCollectionOutput{Body: DirectConnectionPeerCollection{Items: items, Page: PageInfo{NextCursor: next, HasMore: next != ""}, Total: total, EngineRunning: engineRunning}}, nil
}

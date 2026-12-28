// Package streamlocation classifies a playback request using the server's
// trusted client-IP and network-access middleware results.
package streamlocation

import (
	"context"
	"net"

	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/netaccess"
)

type Location string

const (
	Local  Location = "local"
	Remote Location = "remote"
)

// FromMetadata uses the same classification for persisted playback observations
// as for the start request. A provider path or unknown address is remote. An
// address is local in the built-in private ranges and in the administrator's
// local networks (ReloadLocalNetworks).
func FromMetadata(clientIP, provider string) Location {
	if provider != "" {
		return Remote
	}
	ip := net.ParseIP(clientIP)
	if ip == nil {
		return Remote
	}
	if isPrivate(ip) || inLocalNetworks(ip) {
		return Local
	}
	return Remote
}

// IsPrivateAddress reports whether clientIP is in the built-in private ranges.
// It ignores the administrator's local networks, whose clients need not share
// one link: a VPN range covers a phone at home and away.
func IsPrivateAddress(clientIP string) bool {
	ip := net.ParseIP(clientIP)
	return ip != nil && isPrivate(ip)
}

func isPrivate(ip net.IP) bool {
	return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()
}

// IsRemote fails closed to remote when the resolved client address is absent
// or invalid. A validated network-access provider is remote even when its
// proxy connects from a private address. N4 direct paths are also remote.
func IsRemote(ctx context.Context) bool {
	return FromContext(ctx) == Remote
}

// FromContext classifies the trusted network metadata on a playback request.
// A request forwarded for a client the client-IP resolver could not identify
// is remote: its resolved address is the forwarder's, and a forwarder Silo
// does not trust may pass on clients from anywhere. A direct path is remote
// regardless of its observed address.
func FromContext(ctx context.Context) Location {
	if netaccess.PathFromContext(ctx).Direct != nil || clientip.ForwardedClientUnknown(ctx) {
		return Remote
	}
	return FromMetadata(clientip.FromContext(ctx), netaccess.PathFromContext(ctx).Provider)
}

// BitrateCap selects the administrator ceiling for this request's network
// location. The caller persists the selected value with the playback session.
func BitrateCap(ctx context.Context, localKbps, remoteKbps int) int {
	if IsRemote(ctx) {
		return remoteKbps
	}
	return localKbps
}

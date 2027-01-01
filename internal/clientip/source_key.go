package clientip

import "net/netip"

// nat64Prefixes hold the IPv6 addresses that NAT64 and SIIT translators give
// IPv4 clients: the well-known prefix (RFC 6052) and the local-use range
// (RFC 8215). Each address there is a separate IPv4 client.
var nat64Prefixes = []netip.Prefix{
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
}

// SourceKey is the part of a client address that per-address budgets count
// and that an account's known addresses are kept by. A public IPv6 client counts by its /64: one home line or server
// usually holds a whole /64, so counting each address would give it billions
// of budgets. Every other address counts on its own: IPv4, IPv4 written as
// IPv6, unique local and link-local IPv6, which only come from the local
// network the way private IPv4 addresses do, and anything that does not
// parse as an address.
func SourceKey(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil || !addr.Is6() || addr.Is4In6() || !addr.IsGlobalUnicast() || addr.IsPrivate() || isNAT64(addr) {
		return ip
	}
	prefix, _ := addr.Prefix(64) // cannot fail: an IPv6 address has 128 bits
	return prefix.String()
}

func isNAT64(addr netip.Addr) bool {
	for _, prefix := range nat64Prefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

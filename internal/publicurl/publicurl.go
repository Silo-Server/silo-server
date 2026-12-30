// Package publicurl says who can open an address an administrator gives as
// the server's own, and whether Silo may build links on it. It judges the text
// of the address only: it never resolves a name, because a public name often
// resolves to a private address on the server's own network.
package publicurl

import (
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// Reach is who can open an address.
type Reach string

const (
	// ReachUnset is a blank address.
	ReachUnset Reach = "unset"
	// ReachUnusable is an address no link can be built on: not an http(s)
	// URL, an unspecified, wildcard or malformed host, or one that carries
	// credentials, a query or a fragment.
	ReachUnusable Reach = "unusable"
	// ReachThisMachine is a loopback address, which only the server itself
	// can open.
	ReachThisMachine Reach = "this_machine"
	// ReachPrivate is an address on a home network or VPN.
	ReachPrivate Reach = "private"
	// ReachPublic is any other address.
	ReachPublic Reach = "public"
)

// carrierGradeNAT is 100.64.0.0/10, which Tailscale and similar VPNs assign.
var carrierGradeNAT = netip.MustParsePrefix("100.64.0.0/10")

// privateSuffixes are the endings of names that only a local network or a VPN
// resolves.
var privateSuffixes = []string{".local", ".localdomain", ".internal", ".lan", ".home", ".home.arpa", ".ts.net"}

// Canonical is the form addresses are stored and compared in.
func Canonical(address string) string {
	return strings.TrimRight(strings.TrimSpace(address), "/")
}

// Classify reports who can open address, an http(s) base URL.
func Classify(address string) Reach {
	if strings.TrimSpace(address) == "" {
		return ReachUnset
	}
	address = Canonical(address)
	// url.Parse drops an empty "#", which would still end up in a link.
	parsed, err := url.Parse(address)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.User != nil || strings.ContainsAny(address, "?#") {
		return ReachUnusable
	}
	if port := parsed.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return ReachUnusable
		}
	}
	host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	if host == "" || strings.Contains(host, "*") || strings.HasPrefix(host, ".") ||
		strings.HasSuffix(host, ".") || strings.Contains(host, "..") {
		return ReachUnusable
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return classifyIP(addr.WithZone("").Unmap())
	}
	return classifyName(host)
}

func classifyIP(addr netip.Addr) Reach {
	switch {
	case addr.IsUnspecified(), addr.IsMulticast(),
		addr.Is4() && (addr.As4()[0] == 0 || addr.As4()[0] >= 240):
		return ReachUnusable
	case addr.IsLoopback():
		return ReachThisMachine
	case addr.IsPrivate(), addr.IsLinkLocalUnicast(), carrierGradeNAT.Contains(addr):
		return ReachPrivate
	}
	return ReachPublic
}

func classifyName(host string) Reach {
	last := host[strings.LastIndexByte(host, '.')+1:]
	// A browser reads a host whose last label is a number as an IPv4 address,
	// so "127.1" is loopback to it. Only the dotted form is accepted.
	if _, err := strconv.ParseUint(last, 0, 64); err == nil || strings.Trim(last, "0123456789") == "" {
		return ReachUnusable
	}
	if last == "localhost" {
		return ReachThisMachine
	}
	if !strings.Contains(host, ".") ||
		slices.ContainsFunc(privateSuffixes, func(suffix string) bool { return strings.HasSuffix(host, suffix) }) {
		return ReachPrivate
	}
	return ReachPublic
}

// Approval holds the private addresses links may use. An approval names the
// address it was given for, so it ends when the address changes.
type Approval struct {
	// Confirmed is the address an administrator said everyone who gets links
	// can open.
	Confirmed string
	// Kept is the address the server already used when Silo began asking.
	Kept string
}

// LinksAllowed reports whether links and emails may be built on address.
func (a Approval) LinksAllowed(address string) bool {
	switch Classify(address) {
	case ReachPublic:
		return true
	case ReachPrivate:
		return a.IsConfirmed(address) || Canonical(a.Kept) == Canonical(address)
	default:
		return false
	}
}

// IsConfirmed reports whether an administrator confirmed address.
func (a Approval) IsConfirmed(address string) bool {
	address = Canonical(address)
	return address != "" && Canonical(a.Confirmed) == address
}

package apiv2

import (
	"net/netip"
	"net/url"
	"strings"

	"github.com/Silo-Server/silo-server/internal/auth"
)

// androidPackage is the Silo app's Google Play package.
const androidPackage = "org.siloserver.silo"

// setupReferrerVersion is the install referrer format the Silo app reads.
const setupReferrerVersion = "1"

// maxSetupReferrerBytes bounds the install referrer, as the setup link
// contract promises the app.
const maxSetupReferrerBytes = 1024

// setupLinkServerParam names the server address in a setup link and in the
// install referrer.
const setupLinkServerParam = "server"

// privateHostSuffixes are name suffixes that only resolve inside a home,
// office or tailnet: the local-use names the native sign-in start already
// treats as local (auth.LocalNameSuffixes), plus tailnet and loopback names.
// Google Play must not learn such an address from an install referrer
// (onboarding decision D2's default).
var privateHostSuffixes = append([]string{".ts.net", ".localhost"}, auth.LocalNameSuffixes...)

// sharedAddressSpace is RFC 6598 carrier-grade NAT space, which tailnets use.
var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

// setupLinksFor builds the links a setup code may travel in. The custom
// scheme link never carries the code: any app can claim silo://. The Play
// install referrer carries it only for a public server address.
func setupLinksFor(serverAddress, code string) *SetupLinks {
	out := &SetupLinks{SchemeLink: "silo://connect?" + url.Values{setupLinkServerParam: {serverAddress}}.Encode()}
	if addressIsPublic(serverAddress) {
		// v names this referrer format, so the app tells it from Play's own
		// utm_* referrers and from campaign links.
		referrer := url.Values{"v": {setupReferrerVersion}, setupLinkServerParam: {serverAddress}, "code": {code}}.Encode()
		// The app reads at most maxSetupReferrerBytes; a longer address
		// (a long reverse-proxy path) gets the install-then-reopen route.
		if len(referrer) > maxSetupReferrerBytes {
			return out
		}
		out.PlayStoreURL = "https://play.google.com/store/apps/details?" +
			url.Values{"id": {androidPackage}, "referrer": {referrer}}.Encode()
	}
	return out
}

// addressIsPublic reports whether a server address could be reached by
// anyone on the internet, as far as its text shows: not an IP literal in a
// private, loopback, link-local, shared or unspecified range, not a
// single-label name, and not under a suffix only a private network
// resolves. A public name that resolves to a private address inside the
// network (split DNS) still counts as public: the name is already exposed.
func addressIsPublic(serverAddress string) bool {
	u, err := url.Parse(serverAddress)
	if err != nil || u.Hostname() == "" {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if ip, err := netip.ParseAddr(host); err == nil {
		return !privateIP(ip.Unmap())
	}
	if host == "localhost" || !strings.Contains(host, ".") {
		return false
	}
	for _, suffix := range privateHostSuffixes {
		// The suffix itself (home.arpa) is a private name too.
		if strings.HasSuffix(host, suffix) || host == strings.TrimPrefix(suffix, ".") {
			return false
		}
	}
	return true
}

// privateIP reports an address only a local network or the host itself can
// reach. netip's IsPrivate covers RFC 1918 and IPv6 unique local addresses.
func privateIP(ip netip.Addr) bool {
	return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() ||
		ip.IsMulticast() || sharedAddressSpace.Contains(ip)
}

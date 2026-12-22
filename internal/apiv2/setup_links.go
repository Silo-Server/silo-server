package apiv2

import (
	"net/netip"
	"net/url"
	"strings"

	"github.com/Silo-Server/silo-server/internal/appkeys"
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

// setupLinksFor builds the links a setup code may travel in. The custom
// scheme link never carries the code: any app can claim silo://. While
// linksAllowed (the auth.setup_links setting), the connect.siloserver.org
// setup link and the Play install referrer carry it for every server address
// a phone could reach, private ones included (the sign-in spec, decided
// 21 Dec: every address is treated the same).
func setupLinksFor(serverAddress, code string, linksAllowed bool) *SetupLinks {
	out := &SetupLinks{SchemeLink: "silo://connect?" + url.Values{setupLinkServerParam: {serverAddress}}.Encode()}
	if !linksAllowed || !phoneCouldReach(serverAddress) {
		return out
	}
	if canonical, err := appkeys.CanonicalServerAddress(serverAddress); err == nil && canonical == serverAddress {
		out.UniversalLink = appkeys.SetupLink{Address: canonical, AppCode: code}.String()
	}
	// v names this referrer format, so the app tells it from Play's own
	// utm_* referrers and from campaign links.
	referrer := url.Values{"v": {setupReferrerVersion}, setupLinkServerParam: {serverAddress}, "code": {code}}.Encode()
	// The app reads at most maxSetupReferrerBytes; a longer address (a long
	// reverse-proxy path) gets the install-then-reopen route.
	if len(referrer) <= maxSetupReferrerBytes {
		out.PlayStoreURL = "https://play.google.com/store/apps/details?" +
			url.Values{"id": {androidPackage}, "referrer": {referrer}}.Encode()
	}
	return out
}

// phoneCouldReach reports whether a phone could ever reach a server address,
// as far as its text shows. Only an address that names the device it is used
// on can't: localhost and names under .localhost, and loopback, unspecified
// and multicast IP literals. Every other address counts, private ones
// included (RFC 1918 and unique local IPs, link-local, 100.64.0.0/10,
// single-label names, .local, .lan, .home.arpa, .internal, .ts.net): a phone
// on the same network or tailnet reaches them, and when it can't, the app
// says so and lets the person try again.
func phoneCouldReach(serverAddress string) bool {
	u, err := url.Parse(serverAddress)
	if err != nil || u.Hostname() == "" {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		return !ip.IsLoopback() && !ip.IsUnspecified() && !ip.IsMulticast()
	}
	return host != "localhost" && !strings.HasSuffix(host, ".localhost")
}

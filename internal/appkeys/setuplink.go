package appkeys

import "strings"

// SetupLinkPrefix is where a setup link points: the connect site, which
// hands the fragment to the installed Silo app, the App Clip or Google Play.
// The address and code ride in the fragment only, so the site never receives
// them.
const SetupLinkPrefix = "https://connect.siloserver.org/setup#"

// setupLinkVersion is the fragment format of SetupLink.
const setupLinkVersion = "v1"

// SetupLink is a link that opens the Silo app with a server address and a
// setup code: "https://connect.siloserver.org/setup#v1.<base64url of the
// server address>.<app code>", the same fragment encoding as a JoinLink. It
// is an exception to the rule that app codes stay out of links (#6333),
// agreed for setup codes only: a setup code opens a limited session that
// "Not you? Remove it" takes back. Invitations keep the rule.
type SetupLink struct {
	Address string
	AppCode string
}

// String builds the link. Address must be a canonical server address and
// AppCode a base64url app code.
func (l SetupLink) String() string {
	return SetupLinkPrefix + setupLinkVersion + "." + encoding.EncodeToString([]byte(l.Address)) + "." + l.AppCode
}

// ParseSetupLink reads a setup link. It refuses another prefix, a fragment
// that isn't three dot-separated parts, another version, an address that
// isn't base64url of a canonical server address, and a code that isn't
// base64url of AppCodeSize bytes, with the join link's error codes.
func ParseSetupLink(link string) (SetupLink, error) {
	fragment, ok := strings.CutPrefix(link, SetupLinkPrefix)
	if !ok {
		return SetupLink{}, fail(CodeJoinPrefix)
	}
	parts := strings.Split(fragment, ".")
	if len(parts) != 3 {
		return SetupLink{}, fail(CodeJoinParts)
	}
	if parts[0] != setupLinkVersion {
		return SetupLink{}, fail(CodeJoinVersion)
	}
	address, err := decodeB64(parts[1])
	if err != nil {
		return SetupLink{}, fail(CodeJoinAddress)
	}
	canonical, err := CanonicalServerAddress(string(address))
	if err != nil || canonical != string(address) {
		return SetupLink{}, fail(CodeJoinAddress)
	}
	code, err := decodeB64(parts[2])
	if err != nil || len(code) != AppCodeSize {
		return SetupLink{}, fail(CodeJoinAppCode)
	}
	return SetupLink{Address: canonical, AppCode: parts[2]}, nil
}

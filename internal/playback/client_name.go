package playback

import (
	"regexp"
	"strings"
	"unicode"

	"github.com/Silo-Server/silo-server/internal/clientmetadata"
)

// GrantedAppClientName is retained for legacy plays and request logging,
// which deliberately omits the approved application name.
const GrantedAppClientName = "Granted App"

var (
	grantedAppClientKey = clientNameKey(GrantedAppClientName)
	grantedAppPrefixKey = clientNameKey(clientmetadata.GrantedAppPrefix)
)

// IsGrantedAppClientName reserves the historical name and the server's
// attribution prefix, including visually empty spacing and format characters.
func IsGrantedAppClientName(name string) bool {
	key := clientNameKey(clientmetadata.Normalize(name, clientmetadata.Name))
	return key == grantedAppClientKey || key == "third-party" || strings.HasPrefix(key, grantedAppPrefixKey)
}

// WithoutGrantedAppClientName is name, or "" when it is the reserved name: a
// caller that declares it is recorded with no client name.
func WithoutGrantedAppClientName(name string) string {
	if IsGrantedAppClientName(name) {
		return ""
	}
	return name
}

// brailleBlank is U+2800, the braille pattern with no dots: a symbol by its
// Unicode category, drawn as a blank.
const brailleBlank = '\u2800'

// clientNameKey lower-cases a name and drops what renders as nothing or as
// separation: separators (spaces of every kind), format characters, combining
// marks, controls, default-ignorable code points (the Hangul fillers among
// them) and the braille blank. Everything else, letters of any script,
// digits, symbols and punctuation, stays as it is; no Unicode normalization
// is applied.
func clientNameKey(name string) string {
	return strings.Map(func(r rune) rune {
		if r == brailleBlank || unicode.In(r, unicode.Z, unicode.Cf, unicode.Mn, unicode.Me, unicode.Mc, unicode.Cc, unicode.Other_Default_Ignorable_Code_Point) {
			return -1
		}
		return unicode.ToLower(r)
	}, name)
}

// maxDeclaredVersionLen bounds a client version or build that a session
// another app's key opened may declare.
const maxDeclaredVersionLen = 32

// declaredVersion is the shape of a version or build a session another app's
// key opened may declare: an optional "v", one to four dot-separated numbers,
// then at most two suffixes, each introduced by '-', '+' or '.' and each being
// digits only (up to 10), a hexadecimal run of 7 to 12 characters (optionally
// after "g", as git describe writes a commit), or one of a few words
// optionally followed by an optional '.' and up to six digits.
var declaredVersion = regexp.MustCompile(`^v?[0-9]+(\.[0-9]+){0,3}([-+.]([0-9]{1,10}|g?[0-9a-fA-F]{7,12}|(?i:alpha|beta|rc|dev|pre|snapshot|nightly|build|a|b)\.?[0-9]{0,6})){0,2}$`)

// LooksLikeClientVersion reports whether a declared version or build has the
// declaredVersion shape and at most 32 characters. A session another app's
// key opened has any other value dropped, so a version cannot carry a client
// name into the label beside GrantedAppClientName ("Granted App
// 2-Silo-for-Apple-TV").
func LooksLikeClientVersion(v string) bool {
	return len(v) <= maxDeclaredVersionLen && declaredVersion.MatchString(v)
}

// knownClientChannels are the distribution channels a session another app's
// key opened may declare; the full label shows the channel in parentheses, so
// any other value is dropped.
var knownClientChannels = []string{"release", "stable", "beta", "alpha", "rc", "testflight", "debug", "dev", "nightly", "canary", "internal"}

// IsKnownClientChannel reports whether a declared channel is one of
// knownClientChannels, in any case.
func IsKnownClientChannel(c string) bool {
	for _, known := range knownClientChannels {
		if strings.EqualFold(c, known) {
			return true
		}
	}
	return false
}

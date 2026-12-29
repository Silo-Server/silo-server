package livetv

import (
	"crypto/sha256"
	"encoding/hex"
	"net/netip"
	"net/url"
	"path"
	"slices"
	"strings"
	"unicode/utf8"
)

// PlaylistEntry is one channel entry of an extended playlist, as parsed and
// before it has a key: the attributes of its information line and the
// address on the line after it.
type PlaylistEntry struct {
	// ChannelID is the entry's channel id attribute; most documents have
	// none.
	ChannelID string
	// GuideID, Name, Number, Logo and Group are the guide id, guide name,
	// channel number, logo and group title attributes. Name falls back to
	// the text after the information line's comma.
	GuideID string
	Name    string
	Number  string
	Logo    Secret
	Group   string
	Address Secret
}

// Bounds of what a refresh imports of an entry. A longer value is cut, on a
// rune boundary, so that a channel a refresh wrote always passes the checks
// an administrator's edit of it runs.
const (
	MaxImportedNameRunes   = 200
	MaxImportedNumberRunes = 16
	MaxImportedGroupRunes  = 200
	MaxImportedGuideIDLen  = 512
)

// MaxKeyBytes bounds a channel's key within its source, and a guide
// channel's key within its guide source. Both are in a unique index, which
// refuses a long row, so a key is never longer: BoundKey replaces what would
// be with a digest.
const MaxKeyBytes = 512

// BoundKey returns key when it is at most MaxKeyBytes long, and otherwise a
// key of fixed length made of its method prefix (the text up to its first
// colon, when that is short) and a digest of the whole. Two long keys that
// differ anywhere stay different, and the same long key always gives the
// same result, so one malformed entry costs nothing but its own readability.
//
// ChannelKeys applies it to every key it makes. A guide parser applies it to
// every guide channel's id before it is a GuideChannel.Key, and to the
// channel a program names before it is a GuideProgram.ChannelKey.
func BoundKey(key string) string {
	if len(key) <= MaxKeyBytes {
		return key
	}
	prefix := ""
	if i := strings.IndexByte(key, ':'); i >= 0 && i < 16 {
		prefix = key[:i+1]
	}
	sum := sha256.Sum256([]byte(key))
	return prefix + "sha256:" + hex.EncodeToString(sum[:])
}

// ChannelKeys gives each entry its key: the identity that keeps a channel's
// id, favorites, collection places and guide mapping across refreshes. It
// returns one LineupChannel per entry it keeps, in document order, and
// counts the entries it drops.
//
// An entry's key is made from the first of these it has:
//
//  1. its channel id attribute ("id:" + value);
//  2. its stream id ("loc:" + a digest of it): see streamIDs;
//  3. its number ("num:" + value);
//  4. its guide id ("guide:" + value).
//
// Every key is at most MaxKeyBytes long (BoundKey).
//
// When valid locator-keyed entries on more than one host share the same
// unqualified stream id, those colliding entries include their normalized
// hostname (excluding scheme, credentials and port) in the locator digest so
// distinct broadcasters stay separate regardless of document order, while
// non-colliding entries keep their host-independent key. Entries with an
// explicit channel id or dropped before keying never trigger host
// disambiguation.
//
// Keys of different methods never collide, since each carries its method.
//
// Two entries with the same key are the same stream listed twice (a
// provider lists one channel under two groups): the first is kept and each
// later one is dropped as a duplicate. If different addresses on the same
// host claim one stream key but give conflicting guide IDs, the adapter
// refuses the list. An entry with no address or no name is dropped before
// it is keyed.
//
// This order has a cost: a provider that reissues its stream ids gives every channel a new
// key, so each becomes a new channel and the old ones are marked absent,
// keeping their favorites and places until an administrator removes them. A
// source that sends channel id attributes never has this.
func ChannelKeys(entries []PlaylistEntry) (channels []LineupChannel, rejected map[RejectReason]int) {
	rejected = map[RejectReason]int{}

	type entryIdentity struct {
		baseKey, legacyKey, hostKey, host string
	}
	identities := make([]entryIdentity, len(entries))
	hostByBase := map[string]string{}
	multiHost := map[string]bool{}
	for i, entry := range entries {
		if entry.Address.IsZero() || strings.TrimSpace(entry.Name) == "" || strings.TrimSpace(entry.ChannelID) != "" {
			continue
		}
		baseKey, legacyKey, hostKey, host := locatorIdentitiesWithHost(entry.Address)
		if baseKey == "" {
			continue
		}
		identities[i] = entryIdentity{baseKey: baseKey, legacyKey: legacyKey, hostKey: hostKey, host: host}
		if host == "" {
			continue
		}
		if first, ok := hostByBase[baseKey]; !ok {
			hostByBase[baseKey] = host
		} else if first != host {
			multiHost[baseKey] = true
		}
	}

	seen := map[string]int{}
	for i, entry := range entries {
		name := strings.TrimSpace(entry.Name)
		switch {
		case entry.Address.IsZero():
			rejected[RejectNoAddress]++
			continue
		case name == "":
			rejected[RejectNoName]++
			continue
		}
		key, method, legacy, baseKey, hostKey := channelKey(entry, identities[i].baseKey, identities[i].legacyKey, identities[i].hostKey, multiHost)
		guideID := BoundKey(strings.TrimSpace(entry.GuideID))
		if previous, ok := seen[key]; ok || key == "" {
			if ok && method == KeyLocator {
				first := channels[previous]
				if !first.Locator.Equal(entry.Address) && first.GuideID != "" && guideID != "" && !strings.EqualFold(first.GuideID, guideID) {
					rejected[RejectConflictingID]++
					continue
				}
			}
			rejected[RejectDuplicate]++
			continue
		}
		seen[key] = len(channels)
		channels = append(channels, LineupChannel{
			Key: key, KeyMethod: method, GuideID: guideID, LegacyKey: legacy, BaseKey: baseKey, HostKey: hostKey,
			Name: cutRunes(name, MaxImportedNameRunes), Number: cutRunes(strings.TrimSpace(entry.Number), MaxImportedNumberRunes),
			Group: cutRunes(strings.TrimSpace(entry.Group), MaxImportedGroupRunes),
			Logo:  entry.Logo, Locator: entry.Address,
		})
	}
	return channels, rejected
}

func channelKey(entry PlaylistEntry, baseKey, legacyKey, hostKey string, multiHost map[string]bool) (key string, method KeyMethod, legacy, base, host string) {
	if id := prefixed("id:", entry.ChannelID); id != "" {
		return BoundKey(id), KeyChannelID, "", "", ""
	}
	if baseKey != "" {
		if multiHost[baseKey] && hostKey != "" {
			return hostKey, KeyLocator, legacyKey, baseKey, hostKey
		}
		return baseKey, KeyLocator, legacyKey, "", hostKey
	}
	if number := prefixed("num:", entry.Number); number != "" {
		return BoundKey(number), KeyNumber, "", "", ""
	}
	return BoundKey(prefixed("guide:", entry.GuideID)), KeyGuideID, "", "", ""
}

// cutRunes cuts s to at most limit runes.
func cutRunes(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit])
}

func prefixed(prefix, value string) string {
	if value = strings.TrimSpace(value); value == "" {
		return ""
	}
	return prefix + value
}

// streamExtensions are the file extensions a stream's name may end in. Only
// these are dropped from the last path segment: anything else after a dot is
// part of the name ("239.1.1.7:1234" is an address, not a file).
var streamExtensions = map[string]bool{
	".ts": true, ".m2ts": true, ".mts": true, ".mpegts": true, ".mpg": true, ".mpeg": true,
	".m3u8": true, ".m3u": true, ".mpd": true, ".mp4": true, ".mkv": true, ".flv": true, ".aac": true, ".mp3": true,
}

// genericStreamNames are last path segments that name the kind of thing
// served and not the stream: every channel of a source has the same one.
var genericStreamNames = map[string]bool{
	"index": true, "playlist": true, "master": true, "manifest": true, "chunklist": true, "stream": true,
	"live": true, "mpegts": true, "video": true, "play": true, "mono": true, "hls": true, "ts": true,
}

// credentialParams are the query parameters that carry an account or a
// signature, not a stream: they are left out of a stream id. Names are
// compared without case.
var credentialParams = map[string]bool{
	"user": true, "username": true, "login": true, "pass": true, "password": true, "pwd": true,
	"token": true, "access_token": true, "auth": true, "authorization": true, "key": true, "apikey": true, "api_key": true,
	"sig": true, "signature": true, "hash": true, "hmac": true, "nonce": true,
	"expires": true, "expiry": true, "exp": true, "session": true, "sid": true,
}

// A channel selector can follow an account directory, as in
// /account/play?channel=7. Other parameters, such as quality or format,
// do not replace a distinguishing folder on a generic filename.
var streamSelectors = map[string]bool{
	"id": true, "ch": true, "channel": true, "channel_id": true, "channel-id": true, "channelid": true,
	"stream": true, "stream_id": true, "stream-id": true, "streamid": true,
}

// streamIDs answers what of an address names the stream and stays when the
// account's credentials change; empty when the address has nothing of the
// kind. It is made of:
//
//   - the last path segment, without a media file extension
//     (streamExtensions) and nothing else cut from it;
//   - the path segment before it, when the last is a generic file name
//     (genericStreamNames: "…/1042/index.m3u8", "…/1042/mpegts") and no
//     query parameter names the stream;
//   - every query parameter that is not a credential (credentialParams),
//     sorted by name: "…/stream.ts?id=1042".
//
// What counts as credentials, and so never enters a stream id: the scheme,
// the user information, the host and the port; every path segment before
// the one or two above (a provider puts the account's name and password
// there); and the query parameters of credentialParams. Rewriting any of
// those leaves the stream id, and so the channel, as it was.
//
// The one case this gets wrong on purpose: a generic file name whose only
// distinguishing segment is itself a credential ("/user/pass/index.m3u8",
// one channel a source). Its key then changes with the credential.
//
// legacy is the query-only identity previous imports gave to every generic
// file with the same parameters, regardless of its folder.
func streamIDs(address Secret) (id, legacy string) {
	id, legacy, _ = streamIdentity(address)
	return id, legacy
}

func streamIdentity(address Secret) (id, legacy, host string) {
	parsed, err := url.Parse(address.Reveal())
	if err != nil {
		return "", "", ""
	}
	host = normalizeLocatorHost(parsed.Hostname())
	var params []string
	var selected bool
	for name, values := range parsed.Query() {
		lower := strings.ToLower(name)
		if credentialParams[lower] {
			continue
		}
		if streamSelectors[lower] && slices.ContainsFunc(values, func(v string) bool { return strings.TrimSpace(v) != "" }) {
			selected = true
		}
		slices.Sort(values)
		params = append(params, url.QueryEscape(name)+"="+url.QueryEscape(strings.Join(values, ",")))
	}
	slices.Sort(params)
	segments := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	last := ""
	if !strings.HasSuffix(parsed.Path, "/") {
		last = segments[len(segments)-1]
		if ext := path.Ext(last); streamExtensions[strings.ToLower(ext)] {
			last = strings.TrimSuffix(last, ext)
		}
	}
	generic := genericStreamNames[strings.ToLower(last)]
	if generic {
		if !selected && len(segments) > 1 {
			last = segments[len(segments)-2] + "/" + last
		} else {
			last = ""
		}
	}
	if len(params) == 0 {
		return last, "", host
	}
	query := "?" + strings.Join(params, "&")
	if !selected && (generic || last == "") {
		legacy = query
	}
	return last + query, legacy, host
}

// normalizeLocatorHost normalizes a parsed URL hostname (never userinfo or
// port): IP literals use their canonical unmapped spelling without a zone,
// and DNS names are lowercased without a trailing root dot.
func normalizeLocatorHost(host string) string {
	host = strings.TrimSpace(host)
	if host == "" {
		return ""
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap().WithZone("").String()
	}
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

// LocatorKeys returns the current key and any legacy query-only key to
// check against an encrypted locator. Only the digests leave the parser.
func LocatorKeys(address Secret) (key, legacy string) {
	id, old := streamIDs(address)
	return locatorKey(id), locatorKey(old)
}

// LocatorIdentities returns the unqualified locator key, any legacy
// query-only key, and the host-qualified locator key for address. Only the
// digests leave the parser.
func LocatorIdentities(address Secret) (key, legacy, hostKey string) {
	key, legacy, hostKey, _ = locatorIdentitiesWithHost(address)
	return key, legacy, hostKey
}

func locatorIdentitiesWithHost(address Secret) (key, legacy, hostKey, host string) {
	id, old, host := streamIdentity(address)
	return locatorKey(id), locatorKey(old), locatorHostKey(host, id, old), host
}

// ParseHostLocatorKey extracts the unqualified base locator key and any
// superseded legacy query-only key encoded in a host-qualified locator key.
// Unqualified keys and non-locator keys return ok=false.
func ParseHostLocatorKey(key string) (baseKey, legacyKey string, ok bool) {
	rest, found := strings.CutPrefix(key, "loc:")
	if !found {
		return "", "", false
	}
	parts := strings.Split(rest, ":")
	switch len(parts) {
	case 2:
		if !isLocatorDigest(parts[0]) || !isLocatorDigest(parts[1]) {
			return "", "", false
		}
		return "loc:" + parts[0], "", true
	case 3:
		if !isLocatorDigest(parts[0]) || !isLocatorDigest(parts[1]) || !isLocatorDigest(parts[2]) {
			return "", "", false
		}
		return "loc:" + parts[0], "loc:" + parts[2], true
	default:
		return "", "", false
	}
}

func isLocatorDigest(s string) bool {
	if len(s) != 16 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func locatorHostKey(host, id, legacy string) string {
	if host == "" || id == "" {
		return ""
	}
	baseHash := locatorHash(id)
	hostHash := locatorHash("//" + host + "\x00" + id)
	if legacy != "" && legacy != id {
		return "loc:" + baseHash + ":" + hostHash + ":" + locatorHash(legacy)
	}
	return "loc:" + baseHash + ":" + hostHash
}

func locatorKey(id string) string {
	if id == "" {
		return ""
	}
	return "loc:" + locatorHash(id)
}

func locatorHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

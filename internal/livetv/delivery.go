package livetv

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
)

// Delivery paths. Every live media request is under DeliveryPrefix followed
// by the session's grant, so the relative addresses in a playlist inherit it
// and a player needs no header:
//
//	/api/v2/tv/live/s/{token}/master.m3u8
//	/api/v2/tv/live/s/{token}/e/{epoch}/index.m3u8
//	/api/v2/tv/live/s/{token}/e/{epoch}/{segment}        seg_000001.ts
//	/api/v2/tv/live/s/{token}/stream.ts
//
// The last is for a session that is given the stream as it came
// (Session.Direct), and the others for every other session.
//
// The H.265 copy's segments are seg_000001.m4s, behind init_000001.mp4, and
// hold its picture alone. Its sound has a playlist of its own in the same
// place, sound.m3u8, with sound_seg_000001.m4s and sound_init_000001.mp4.
//
// A master playlist may add ?behind={seconds} to the media playlist's address
// (HoldBackAt).
//
// The route parameter is named token, which the audit log already redacts
// by name; a request that matches no route is scrubbed by prefix.
const (
	DeliveryPrefix   = "/api/v2/tv/live/s/"
	DeliveryToken    = "token"
	MasterName       = "master.m3u8"
	MediaName        = "index.m3u8"
	SoundName        = "sound.m3u8"
	StreamName       = "stream.ts"
	ContentTypeHLS   = "application/vnd.apple.mpegurl"
	ContentTypeTS    = "video/mp2t"
	ContentTypeMP4   = "video/mp4"
	ContentTypeSound = "audio/mp4"
	DeliveryCache    = "private, no-store, no-transform"
	MasterRetryAfter = 1
)

// DeliveryRefusalHeader is how a delivery handler says why it refused a
// fetch, so that the answer has a body a client can read. The handler sets
// it to one of the Refusal values below, with the status and any
// Retry-After, and writes no body; the route that serves the delivery paths
// takes the header off and writes the problem document for it. A refusal
// answered without the header goes out as the handler wrote it.
const DeliveryRefusalHeader = "Silo-Tv-Delivery-Refusal"

// Why a delivery handler refused a fetch (DeliveryRefusalHeader).
const (
	// RefusalEpochRetired: the epoch named was left by the packager. 410
	// tv_epoch_retired; the player loads the master playlist again.
	RefusalEpochRetired = "epoch_retired"
	// RefusalSessionEnded: the session or its ingest ended. 410
	// tv_session_ended; the client reads the session for why.
	RefusalSessionEnded = "session_ended"
	// RefusalStarting: the channel has no segment yet. 503 with
	// Retry-After.
	RefusalStarting = "starting"
	// RefusalCheckUnavailable: the access check could not be read
	// (ErrCheckUnavailable), or the server that holds the channel could not
	// be reached. 503 with Retry-After.
	RefusalCheckUnavailable = "check_unavailable"
	// RefusalBusy: the session already has as many segment fetches in
	// flight as it may, or has spent its budget of requests. 503 with
	// Retry-After: a 4xx would end playback in a player that treats every
	// 4xx on a one-variant stream as fatal, and this is a wait, not an error
	// of the request.
	RefusalBusy = "too_many_fetches"
	// RefusalNotFound: the grant or the segment name is unknown. 404.
	RefusalNotFound = "not_found"
)

// MasterPath is a session's master playlist path for a grant.
func MasterPath(grant string) Secret {
	return NewSecret(DeliveryPrefix + grant + "/" + MasterName)
}

// StreamPath is the path of a direct session's stream for its MasterPath.
func StreamPath(master Secret) Secret {
	return NewSecret(strings.TrimSuffix(master.Reveal(), MasterName) + StreamName)
}

// MediaPath is the path of an epoch's media playlist relative to the master
// playlist. A segment's path relative to its media playlist is its name.
func MediaPath(epoch int64) string { return epochPath(epoch) + MediaName }

// SoundPath is MediaPath for the playlist of an H.265 copy's sound.
func SoundPath(epoch int64) string { return epochPath(epoch) + SoundName }

func epochPath(epoch int64) string { return "e/" + strconv.FormatInt(epoch, 10) + "/" }

// soundPrefix goes before the name of a file with a copy's picture to name the
// one with the sound that belongs to it.
const soundPrefix = "sound_"

// SoundOf is the file with the picture that belongs to a file of sound, and
// false for a name that is none.
func SoundOf(name string) (picture string, ok bool) { return strings.CutPrefix(name, soundPrefix) }

const mapTag = `#EXT-X-MAP:URI="`

// SoundPlaylist is the media playlist of an H.265 copy's sound: that of its
// picture, but for the names of the files. So both have the same segments, of
// the same numbers and lengths, and the same discontinuities.
func SoundPlaylist(picture []byte) []byte {
	var out bytes.Buffer
	for line := range bytes.Lines(picture) {
		uri, mapped := bytes.CutPrefix(line, []byte(mapTag))
		switch {
		case mapped:
			out.WriteString(mapTag + soundPrefix)
			line = uri
		case line[0] != '#':
			out.WriteString(soundPrefix)
		}
		out.Write(line)
	}
	return out.Bytes()
}

// SegmentContentType is the content type of a segment, or of the init file
// that goes before MP4 segments, by its name.
func SegmentContentType(name string) string {
	if strings.HasSuffix(name, ".ts") {
		return ContentTypeTS
	}
	if _, sound := SoundOf(name); sound {
		return ContentTypeSound
	}
	return ContentTypeMP4
}

// HoldBackParam is how many seconds behind live the player that loaded this
// media playlist's address was told to stay.
const HoldBackParam = "behind"

const (
	playlistSuffix = ".m3u8"
	startTag       = "#EXT-X-START:"
	controlTag     = "#EXT-X-SERVER-CONTROL:"
	// maxHoldBack is longer than any the packager gives.
	maxHoldBack = 60
)

// HoldBackAt puts the hold-back a player is to keep to in every address of a
// master playlist, for WithHoldBack to say.
//
// It is in the address because it must never change there. AVPlayer ends an
// item whose media playlist changes the value of
// EXT-X-SERVER-CONTROL:HOLD-BACK, whatever it has loaded ahead:
// failedToPlayToEndTime with AVFoundationErrorDomain -11848 under
// CoreMediaErrorDomain -15519, or -11867 under -12880 when it had run dry. A
// channel's own value does change, as it is measured and as its first segments
// come. The tag may appear and go away, and EXT-X-START may say something else
// each time.
func HoldBackAt(master []byte, start time.Duration) []byte {
	seconds := int(start / time.Second)
	if seconds <= 0 {
		return master
	}
	return bytes.ReplaceAll(master, []byte(playlistSuffix), fmt.Appendf(nil, "%s?%s=%d", playlistSuffix, HoldBackParam, seconds))
}

// ownHoldBack is the hold-back a playlist has already, which is not that of parts.
var ownHoldBack = regexp.MustCompile(`[:,]HOLD-BACK=([0-9]+)\.0`)

// WithHoldBack is a media playlist with the hold-back its address names, said
// for as long as the playlist gives a start position. An address that names
// none, or none HoldBackAt writes, says none. A playlist that always has one says the
// address's instead, and one with parts keeps what it says of those.
func WithHoldBack(playlist []byte, query url.Values) []byte {
	seconds, err := strconv.Atoi(query.Get(HoldBackParam))
	if err != nil || seconds <= 0 || seconds > maxHoldBack {
		return playlist
	}
	if own := ownHoldBack.FindSubmatchIndex(playlist); own != nil {
		return slices.Concat(playlist[:own[2]], strconv.AppendInt(nil, int64(seconds), 10), playlist[own[3]:])
	}
	if !bytes.Contains(playlist, []byte(startTag)) || bytes.Contains(playlist, []byte("HOLD-BACK=")) {
		return playlist
	}
	if bytes.Contains(playlist, []byte(controlTag)) { // a playlist has one
		return bytes.Replace(playlist, []byte(controlTag), fmt.Appendf(nil, "%sHOLD-BACK=%d.0,", controlTag, seconds), 1)
	}
	return bytes.Replace(playlist, []byte(startTag), fmt.Appendf(nil, "%sHOLD-BACK=%d.0\n%s", controlTag, seconds, startTag), 1)
}

func init() { auditmutation.AddPathScrubber(ScrubDeliveryPath) }

// ScrubDeliveryPath replaces the grant in a delivery path with Redacted and
// leaves any other path as it is. Every access, audit and error log sink
// passes a request path through it, matched route or not: this package adds
// it to auditmutation.RedactSecretPath, which the request log, the panic
// log, the activity log and the audit log all call, so no part has a log
// sink to edit.
//
// It redacts when in doubt. A path is a delivery path when the delivery
// prefix is found in it by any reading a server or a proxy might give it:
// as written; with repeated slashes collapsed; with percent-encoded dots,
// slashes and backslashes decoded, once and twice; with dot segments
// resolved; and without regard to case. The prefix is looked for at the
// start and, since a proxy may put a path of its own in front, anywhere.
//
// A path that is exactly one of the three routes' shapes keeps what follows
// the grant, which says what was fetched and holds no secret
// (/api/v2/tv/live/s/[redacted]/e/3/seg_000001.ts). Any other path under
// the prefix (more or fewer segments, dot segments, encoded characters,
// doubled slashes, another case, a name too long to be a segment's) is cut
// after the prefix: nothing of it is kept, because nothing says for
// certain which segment is the grant. A grant moved along by a segment in
// front of it (s/x/{grant}/master.m3u8), or climbing out of the prefix
// (s/../{grant}/x, s/{grant}/../../x), is redacted this way.
//
// This covers the server's own logs. A reverse proxy or a CDN in front of
// it logs the path as well, for as long as the session lives: that is the
// cost of a grant in a path, and the reason a grant is worth nothing
// without the checks of FetchGuard.
func ScrubDeliveryPath(requestPath string) string {
	if rest, ok := strings.CutPrefix(requestPath, DeliveryPrefix); ok {
		if rest == "" {
			return requestPath
		}
		if _, after, found := strings.Cut(rest, "/"); found && routeShaped(after) {
			return DeliveryPrefix + Redacted + "/" + after
		}
		return DeliveryPrefix + Redacted
	}
	marker := strings.TrimPrefix(strings.ToLower(DeliveryPrefix), "/api/v2")
	for _, reading := range deliveryReadings(requestPath) {
		if strings.Contains(strings.ToLower(reading), marker) {
			return DeliveryPrefix + Redacted
		}
	}
	return requestPath
}

// routeShaped reports that what follows the grant is exactly what one of
// the three delivery routes takes there: the master playlist's name, or an
// epoch number and then the media playlist's name or a segment's. Only then
// is it kept. Anything else may hold the grant itself, moved along by a
// segment put in front of it (s/x/{grant}/master.m3u8) or sent where a
// segment's name goes; a segment's name is short and plain, which a grant
// is not.
func routeShaped(after string) bool {
	if after == MasterName {
		return true
	}
	parts := strings.Split(after, "/")
	if len(parts) != 3 || parts[0] != "e" || !allOf(parts[1], 1, 19, func(c byte) bool { return c >= '0' && c <= '9' }) {
		return false
	}
	name, extension, dotted := strings.Cut(parts[2], ".")
	plain := func(c byte) bool {
		return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'
	}
	return dotted && allOf(name, 1, MaxSegmentNameStem, plain) && allOf(extension, 1, 5, plain)
}

// MaxSegmentNameStem is the longest a segment's name may be before its
// extension for a log to keep it. A grant is longer, so a grant sent where
// a segment's name goes is not kept.
const MaxSegmentNameStem = 24

func allOf(s string, least, most int, ok func(byte) bool) bool {
	if len(s) < least || len(s) > most {
		return false
	}
	for i := range len(s) {
		if !ok(s[i]) {
			return false
		}
	}
	return true
}

// deliveryReadings are the ways a path may be read by what handles it.
func deliveryReadings(requestPath string) []string {
	readings := []string{requestPath}
	decoded := requestPath
	for range 2 {
		next, err := url.PathUnescape(decoded)
		if err != nil {
			// Not valid encoding: decode what can be, the dots and slashes
			// that matter.
			next = lenientUnescape.Replace(decoded)
		}
		if next == decoded {
			break
		}
		decoded = next
		readings = append(readings, decoded)
	}
	for _, reading := range slices.Clone(readings) {
		slashed := strings.ReplaceAll(reading, "\\", "/")
		for strings.Contains(slashed, "//") {
			slashed = strings.ReplaceAll(slashed, "//", "/")
		}
		readings = append(readings, slashed, path.Clean("/"+slashed))
	}
	return readings
}

var lenientUnescape = strings.NewReplacer("%2e", ".", "%2E", ".", "%2f", "/", "%2F", "/", "%5c", "/", "%5C", "/", "%25", "%")

// Grants signs and reads the token in a delivery path. A grant names one
// session and is valid for as long as the session is; it carries no
// authority by itself (see FetchGuard).
type Grants interface {
	Issue(sessionID string) (string, error)
	// Verify returns the session a grant names; a grant that was not issued
	// by this installation is ErrNotFound.
	Verify(grant string) (sessionID string, err error)
}

// FetchGuard decides every playlist and segment fetch. A valid grant is not
// enough: the session must be live and not expired, its login session must
// still be valid, and Access must admit the session's profile to the
// channel now.
//
// Access answers by what the profile may watch now, whatever scope the
// session was started under: it resolves the profile's limits itself, so a
// changed rating limit, a revoked grant, a deleted profile, a disabled
// channel or a program the profile may not watch is refused within four
// seconds of the change, with or without heartbeats. A session admitted
// again under another access revision takes the new revision and goes on.
//
// What ends a session here is a refusal, and only a refusal:
//
//   - Access answers ErrNotFound: the session ends with EndAccessChanged
//     and the fetch answers ErrSessionEnded (410).
//   - Access answers any other error: that is a read that failed, not a
//     verdict. The fetch answers ErrCheckUnavailable (503 with Retry-After),
//     the session is neither ended nor extended, and the player's next
//     fetch asks again. A database blip must not end every stream.
//   - A session that is ended, expired or unknown answers ErrSessionEnded.
//
// The check runs apart from the fetch's own context: a player that cancels
// a request (every seek and every quality probe does) cancels its answer,
// not the check, and so fails nothing.
//
// A fetch that passes extends the session as a heartbeat does.
type FetchGuard interface {
	Authorize(ctx context.Context, sessionID string) (Session, error)
	// Recheck is Authorize for a response that goes on. It does not extend the
	// session: only its player does that, with heartbeats and new fetches.
	Recheck(ctx context.Context, sessionID string) (Session, error)
}

// Credentials says whether the credential a session was started with is
// still good, for the one kind the login-session check does not cover: an
// API key. A session started with a key has no login session to revoke, so
// without this it would outlive its key until it expired by itself, which
// it never does while its player keeps fetching.
//
// FetchGuard asks it for a session whose Viewer.APIKeyID is set, as it asks
// about a login session for one that has that: at most every four seconds a
// session, and a key that is no longer good ends the session with
// EndSignedOut. An error is a read that failed, answered ErrCheckUnavailable
// like any other. So a session ends within four seconds of its key being
// deleted or its account disabled, measured at its next fetch. An account that
// is disabled or deleted is meant to end its sessions at once
// (WithLiveSessionsEnded), but that notice is sent once and can be lost.
//
// The server provides it (Parts.Credentials); it is nil in a build without
// a database, and a session with a key is then refused delivery.
type Credentials interface {
	// APIKeyActive reports whether the key exists and belongs to userID, and
	// that account is enabled.
	APIKeyActive(ctx context.Context, userID int, keyID int64) (bool, error)
}

// Delivery serves the three delivery paths. For each request it verifies
// the grant, runs FetchGuard, and answers from the session's rendition on
// this server (Hub.Rendition) or forwards to the ingest's owner. Every
// answer carries Cache-Control: private, no-store. Status by case:
//
//	master, ingest starting              503 with Retry-After: 1
//	retired epoch                        410
//	session ended, ingest ended          410
//	grant unknown, segment name unknown  404
//
// No answer names a session, a channel or an address.
type Delivery interface {
	http.Handler
}

package apiv2

import "net/http"

const (
	playbackMediaOperation         = "getPlaybackMedia"
	playbackMediaHeadOperation     = "headPlaybackMedia"
	playbackManifestOperation      = "getPlaybackManifest"
	playbackManifestHead           = "headPlaybackManifest"
	playbackSubtitleFontsOperation = "getPlaybackSubtitleFonts"

	// The path-reference HLS routes carry the stream reference once, as a
	// path segment, so the playlist's relative URIs inherit it instead of
	// repeating it on every segment line.
	playbackManifestReferenceOperation = "getPlaybackManifestByReference"
	playbackManifestReferenceHead      = "headPlaybackManifestByReference"
	playbackSegmentReferenceOperation  = "getPlaybackSegmentByReference"
)

// streamReferenceOperations are the delivery routes whose gate chain also
// accepts the plan's signed stream reference (`st`) in place of the account
// credential, so a receiver handed only the URL (a Google Cast device or a
// DLNA renderer) can play the session; a DLNA controller checks the playlist
// URL with HEAD before it hands the URL over. The subtitle and font URLs are
// for a Watch Party guest's player, which has no other credential.
var streamReferenceOperations = map[string]bool{
	playbackMediaOperation:     true,
	playbackMediaHeadOperation: true,
	playbackManifestOperation:  true,
	playbackManifestHead:       true,
	playbackSegmentOperation:   true,
	playbackSubtitleOperation:  true,
	playbackSubtitleHead:       true,

	playbackSubtitleFontsOperation: true,

	playbackManifestReferenceOperation: true,
	playbackManifestReferenceHead:      true,
	playbackSegmentReferenceOperation:  true,
}

// streamReferenceGateChain swaps the account authentication at the head of a
// delivery route's chain for RequireStreamReferenceAuth, which falls back to
// it. Viewer access and the rest of the chain still run.
func streamReferenceGateChain(deps Dependencies, chain []func(http.Handler) http.Handler) []func(http.Handler) http.Handler {
	out := append([]func(http.Handler) http.Handler(nil), chain...)
	out[0] = deps.Auth.RequireStreamReferenceAuth
	return out
}

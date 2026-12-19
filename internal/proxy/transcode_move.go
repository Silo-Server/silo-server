package proxy

import (
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// A transport whose token carries no recipe (a Jellyfin-compatible session)
// is rebuilt from the shared node recipe store, and the record there names the
// node that runs it. When this proxy cannot reach the node a relay was
// prepared for, it asks its relay authority where the transport runs now
// (RelayAuthority.Moved): the core moves it off the dead node and answers
// with the new one. The client keeps its URLs; the new node rebuilds the
// transcode from the record at the segment the client asks for next.
//
// Transports whose token carries the full recipe (native sessions) are not
// followed: a native client replans and gets a new token.

// maxTranscodeMoveHops bounds how many dead nodes one request moves past.
const maxTranscodeMoveHops = 3

// transcodeRecipeInStore reports whether a token's transport is rebuilt from
// the shared node recipe store rather than from the token itself, by the same
// rule a transcode node applies (see recipeIsComplete in internal/transcodenode).
func transcodeRecipeInStore(claims *streamtoken.Claims) bool {
	if claims == nil || claims.TranscodeNode == "" {
		return false
	}
	card := playback.RecipeCardFromClaims(claims)
	return card.SegmentDuration <= 0 || card.TargetCodecVideo == ""
}

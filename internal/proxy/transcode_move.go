package proxy

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/noderecipe"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// A transport whose token carries no recipe (a Jellyfin-compatible session)
// is rebuilt from the shared node recipe store, and the record there names the
// node that runs it. When this proxy cannot reach the node a token names, it
// asks the API server that owns the session to move the transport
// (noderecipe.MoveRequest), waits for the record to name another node, and
// relays there instead. The client keeps its URLs; the new node rebuilds the
// transcode from the record at the segment the client asks for next.
//
// Transports whose token carries the full recipe (native sessions) are not
// followed: a native client replans and gets a new token.
//
// The follower itself is noderecipe.MoveFollower, which the core also runs
// for a proxy that holds only its node key. This file is how a proxy that
// reads Redis gets one of its own.

// maxTranscodeMoveHops bounds how many dead nodes one request moves past.
const maxTranscodeMoveHops = 3

// transcodeMoveFollower is this proxy's follower over the recipe store it
// reads itself. A nil one follows nothing.
type transcodeMoveFollower struct {
	*noderecipe.MoveFollower
}

// SetTranscodeMoveFollower wires the node recipe store and the event bus this
// proxy uses to follow a transcode that moved off a dead transcode node. Call
// it during construction. Either nil leaves relays failing as before.
func (s *Server) SetTranscodeMoveFollower(recipes noderecipe.MoveRecords, publisher noderecipe.MovePublisher) {
	follower := noderecipe.NewMoveFollower(recipes, publisher, "proxy")
	if follower == nil {
		s.moves = nil
		return
	}
	s.moves = &transcodeMoveFollower{MoveFollower: follower}
}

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

// current returns the node to relay a transport to
// (noderecipe.MoveFollower.Current).
func (f *transcodeMoveFollower) current(ctx context.Context, transportID, tokenNode string) string {
	if f == nil {
		return tokenNode
	}
	return f.Current(ctx, transportID, tokenNode)
}

// follow finds where a transport runs after deadNode stopped answering
// (noderecipe.MoveFollower.Follow).
func (f *transcodeMoveFollower) follow(ctx context.Context, transportID, tokenNode, deadNode string, failedNodes []string) (string, bool) {
	if f == nil {
		return "", false
	}
	return f.Follow(ctx, transportID, tokenNode, deadNode, failedNodes)
}

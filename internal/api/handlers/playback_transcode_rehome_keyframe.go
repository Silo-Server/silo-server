package handlers

import (
	"context"
	"fmt"
	"math"

	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
)

// withStoredKeyframePlanV3 gives a card from a stream token the keyframe plan
// facts its stored copy has learned since the token was minted: a token from
// an executor that didn't report them, whose transport an earlier move
// recorded on a node that did.
func (h *PlaybackHandler) withStoredKeyframePlanV3(ctx context.Context, card *playback.RecipeCard, session *playback.Session, transportID string) {
	if card.KeyframePlanned && card.KeyframePlanTimeline != nil || h.NodeRecipeStore == nil || !h.NodeRecipeStore.Enabled() {
		return
	}
	stored, ok := h.NodeRecipeStore.Get(ctx, transportID)
	if !ok || stored == nil || !rehomeRecipeServesV3(*stored, session, transportID) {
		return
	}
	card.KeyframePlanned = card.KeyframePlanned || stored.KeyframePlanned
	if card.KeyframePlanTimeline == nil {
		card.KeyframePlanTimeline = stored.KeyframePlanTimeline
	}
}

// The player holds the original playlist. An executor must confirm it
// planned the same copy on the same timeline, even if it understood the
// request. Older recipes recorded only the resume flag.
func validateMovedKeyframePlanV3(card playback.RecipeCard, response transcodenode.TranscodeStartResponse) error {
	if !card.KeyframePlanned && !card.KeyframePlanResume {
		return nil
	}
	if !response.KeyframePlanned {
		return fmt.Errorf("%w: transcode node did not plan the session's keyframe playlist", playback.ErrKeyframePlanChanged)
	}
	if want := card.KeyframePlanTimeline; want != nil {
		if got := response.KeyframePlanTimeline; got == nil || math.Abs(*got-*want) > 1e-6 {
			return fmt.Errorf("%w: transcode node did not confirm the session's keyframe plan timeline", playback.ErrKeyframePlanChanged)
		}
	}
	return nil
}

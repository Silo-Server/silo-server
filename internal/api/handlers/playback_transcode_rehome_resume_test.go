package handlers

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
)

// A move of a planned transport needs the new node to plan it on the
// session's timeline. A node that predates the timeline reports none, and a
// resume recorded before the plan was counts as planned.
func TestValidateMovedKeyframePlan(t *testing.T) {
	timeline, other := 0.083, 0.04
	for name, tc := range map[string]struct {
		card    playback.RecipeCard
		resp    transcodenode.TranscodeStartResponse
		refused bool
	}{
		"same timeline":     {card: playback.RecipeCard{KeyframePlanned: true, KeyframePlanTimeline: &timeline}, resp: transcodenode.TranscodeStartResponse{KeyframePlanned: true, KeyframePlanTimeline: &timeline}},
		"not planned":       {card: playback.RecipeCard{KeyframePlanned: true}, resp: transcodenode.TranscodeStartResponse{}, refused: true},
		"no timeline":       {card: playback.RecipeCard{KeyframePlanned: true, KeyframePlanTimeline: &timeline}, resp: transcodenode.TranscodeStartResponse{KeyframePlanned: true}, refused: true},
		"another timeline":  {card: playback.RecipeCard{KeyframePlanned: true, KeyframePlanTimeline: &timeline}, resp: transcodenode.TranscodeStartResponse{KeyframePlanned: true, KeyframePlanTimeline: &other}, refused: true},
		"older resume card": {card: playback.RecipeCard{KeyframePlanResume: true}, resp: transcodenode.TranscodeStartResponse{KeyframePlanResume: true}, refused: true},
		"unplanned card":    {card: playback.RecipeCard{KeyframePlaylist: true}, resp: transcodenode.TranscodeStartResponse{KeyframePlaylist: true}},
	} {
		t.Run(name, func(t *testing.T) {
			if err := validateMovedKeyframePlanV3(tc.card, tc.resp); (err != nil) != tc.refused {
				t.Fatalf("validate = %v, want refused %v", err, tc.refused)
			}
		})
	}
}

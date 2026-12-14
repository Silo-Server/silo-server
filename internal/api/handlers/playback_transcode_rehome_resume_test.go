package handlers

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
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

// A node start's recipe records whether the node serves the keyframe plan and
// its timeline, which a move to another node requires and keeps; a node that
// kept FFmpeg's playlist leaves both out.
func TestRemoteRecipeCardRecordsTheKeyframePlan(t *testing.T) {
	timeline := 0.083
	for name, planned := range map[string]bool{"planned": true, "FFmpeg's playlist": false} {
		t.Run(name, func(t *testing.T) {
			req := transcodenode.TranscodeStartRequest{TargetCodecVideo: "copy", KeyframePlaylist: true}
			resp := transcodenode.TranscodeStartResponse{KeyframePlaylist: true, KeyframePlanned: planned, KeyframePlanTimeline: &timeline}
			card := remoteTranscodeRecipeCardV3(&playback.Session{ID: "session"}, &models.MediaFile{ID: 1}, "http://node", "transport", req, resp, "")
			if card.KeyframePlanned != planned || (card.KeyframePlanTimeline != nil) != planned {
				t.Fatalf("card records planned %v timeline %v, want %v", card.KeyframePlanned, card.KeyframePlanTimeline, planned)
			}
		})
	}
}

// A resume moved to another node makes the keyframe plan decision its first
// start made: one that planned asks the new node to plan it again, and one
// that kept FFmpeg's playlist doesn't ask for a plan at all. A stream from the
// start keeps asking as before.
func TestRehomeStartRequestKeepsTheResumePlanDecision(t *testing.T) {
	for name, tc := range map[string]struct {
		origin               float64
		resume, planned      bool
		wantKeyframePlaylist bool
	}{
		"resume that planned":            {origin: 13, resume: true, wantKeyframePlaylist: true},
		"resume with only the plan flag": {origin: 13, planned: true, wantKeyframePlaylist: true},
		"resume that kept FFmpeg's":      {origin: 13, wantKeyframePlaylist: false},
		"stream from the start":          {wantKeyframePlaylist: true},
	} {
		t.Run(name, func(t *testing.T) {
			card := playback.RecipeCard{
				TargetCodecVideo:       "copy",
				KeyframePlaylist:       true,
				StreamOriginSeconds:    tc.origin,
				CopySeekAnchorResolved: true,
				KeyframePlanResume:     tc.resume,
				KeyframePlanned:        tc.planned,
			}
			req := rehomeStartRequestV3(card, "transport", "", -1)
			wantResume := tc.origin > 0 && tc.wantKeyframePlaylist
			if req.KeyframePlaylist != tc.wantKeyframePlaylist || req.KeyframePlanResume != wantResume {
				t.Fatalf("request asks keyframe_playlist=%v keyframe_plan_resume=%v, want %v and %v",
					req.KeyframePlaylist, req.KeyframePlanResume, tc.wantKeyframePlaylist, wantResume)
			}
		})
	}
}

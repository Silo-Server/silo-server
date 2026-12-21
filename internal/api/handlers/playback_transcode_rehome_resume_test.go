package handlers

import (
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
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

const plannedMoveTimeline = 0.083

func newPlannedMoveFixture(t *testing.T, nodes []*nodepool.Node, resume bool) *rehomeFixture {
	t.Helper()
	f := newRehomeFixture(t, nodes, "ffmpeg")
	previous := f.handler.PlaybackConfig
	f.handler.PlaybackConfig = func() config.PlaybackConfig {
		cfg := previous()
		cfg.Routing = config.DefaultPlaybackRoutingPolicy()
		cfg.Routing.RemuxExecution = config.PlaybackExecutionWorkerOnly
		return cfg
	}
	card, _ := verifiedStreamCard(nil, f.token, f.session.ID, f.handler.JWTSecret)
	card.PlayMethod, card.CopyFMP4RecipeVersion = streamtoken.PlayMethodCopyFMP4Transcode, playback.CopyFMP4RecipeVersion
	card.SourceVideoCodec, card.TargetCodecVideo, card.TargetCodecAudio = "h264", "copy", "copy"
	timeline := plannedMoveTimeline
	card.KeyframePlaylist, card.KeyframePlanned, card.KeyframePlanTimeline = true, true, &timeline
	if resume {
		card.KeyframePlanResume, card.CopySeekAnchorResolved, card.StreamOriginSeconds = true, true, 10
	}
	f.token = f.handler.signSessionToken(*card, false)

	return f
}

// Only the last eligible worker's refusal can end the session. At the
// attempt limit another worker may still be able to serve the playlist.
func TestPlannedMoveAtAttemptLimit(t *testing.T) {
	for _, tc := range []struct {
		name             string
		candidates, want int
	}{
		{"all refused", maxRehomeAttemptsV3, http.StatusGone},
		{"one untried", maxRehomeAttemptsV3 + 1, http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodes := make([]*nodepool.Node, 1, tc.candidates+1)
			var workers []*fakeRehomeNode
			for i := range tc.candidates {
				worker := newFakeRehomeNode(t, false)
				workers = append(workers, worker)
				node := pooledNode(i+2, worker.server.URL)
				node.MaxJobs = new(1)
				nodes = append(nodes, node)
			}
			// Claim all live ports first. Otherwise a worker can reuse
			// the closed port and serve a segment without a move.
			nodes[0] = pooledNode(1, unreachableNodeURL(t))
			f := newPlannedMoveFixture(t, nodes, false)
			if rr := f.segment("seg_00003.ts"); rr.Code != tc.want {
				t.Fatalf("got %d for %d workers, want %d", rr.Code, tc.candidates, tc.want)
			}
			var starts int
			for _, worker := range workers {
				starts += int(worker.starts.Load())
				if !f.planner.TranscodeWorkAvailableWith(func(n *nodepool.Node) bool { return n.URL == worker.server.URL }) {
					t.Fatal("move left a worker slot reserved")
				}
			}
			if starts != maxRehomeAttemptsV3 {
				t.Fatalf("started %d workers, want %d", starts, maxRehomeAttemptsV3)
			}
		})
	}
}

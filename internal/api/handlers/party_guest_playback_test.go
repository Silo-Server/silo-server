package handlers

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

// A guest's player sends no credential with subtitles and fonts, so their URLs
// carry the reference the session's own media URL has, wherever it has it.
func TestPartyGuestSidecarsCarryTheStreamReference(t *testing.T) {
	const reference = "header.payload_-.signature"
	guests := &PartyGuestPlayback{playback: &PlaybackHandler{}}
	response := func(stream string) playback.DecisionResponseV3 {
		return playback.DecisionResponseV3{SessionID: "s", PlaybackPlan: &playback.PlanV3{Stream: playback.StreamV3{URL: stream}, Subtitle: playback.SubtitleDecisionV3{
			Inventory: []playback.SubtitleInventoryItemV3{
				{URL: "/stream/s/subtitles/0.ass?file_id=4", FontBundleURL: "/stream/s/subtitles/0/fonts"},
				{URL: "/stream/s/subtitles/1.vtt?st=own"},
				{URL: "https://cdn.example/2.vtt"},
				{},
			},
			Artifact: &playback.SubtitleArtifactV3{URL: "/stream/s/subtitles/0.ass"},
		}}}
	}
	for name, stream := range map[string]string{
		"progressive": "/stream/s?st=" + reference,
		"HLS":         "/playback/transcode/s/" + streamtoken.HLSPathSegment + "/" + reference + "/master.m3u8",
	} {
		t.Run(name, func(t *testing.T) {
			stored := response(stream)
			got, err := guests.withSidecarReferences(t.Context(), stored)
			if err != nil {
				t.Fatal(err)
			}
			subtitle := got.PlaybackPlan.Subtitle
			for _, raw := range []string{subtitle.Inventory[0].URL, subtitle.Inventory[0].FontBundleURL, subtitle.Artifact.URL} {
				if planStreamReference(raw) != reference {
					t.Errorf("%s does not carry the reference", raw)
				}
			}
			if !strings.Contains(subtitle.Inventory[0].URL, "file_id=4") {
				t.Errorf("%s lost its query", subtitle.Inventory[0].URL)
			}
			for i, want := range []string{1: "/stream/s/subtitles/1.vtt?st=own", 2: "https://cdn.example/2.vtt", 3: ""} {
				if i > 0 && subtitle.Inventory[i].URL != want {
					t.Errorf("subtitle %d is %q, want %q unchanged", i, subtitle.Inventory[i].URL, want)
				}
			}
			before := stored.PlaybackPlan.Subtitle
			if before.Inventory[0].URL != "/stream/s/subtitles/0.ass?file_id=4" || before.Artifact.URL != "/stream/s/subtitles/0.ass" {
				t.Error("the stored plan was changed")
			}
		})
	}

	// A proxy serves the media: the stored recipe describes the session as it
	// plays. Without one there is nothing to sign.
	const secret = "party-guest-sidecar-secret"
	recipes := &recordingRecipeCardStoreV3{cards: map[string]playback.RecipeCard{"s": {SessionID: "s", UserID: 1, PlayMethod: playback.PlayTranscode}}}
	guests.playback.JWTSecret, guests.playback.SessionRecipeStore = secret, recipes
	got, err := guests.withSidecarReferences(t.Context(), response("https://proxy.example/stream/token"))
	if err != nil {
		t.Fatal(err)
	}
	claims, err := streamtoken.Verify(planStreamReference(got.PlaybackPlan.Subtitle.Artifact.URL), secret)
	if err != nil || claims.SessionID != "s" || claims.PlayMethod != string(playback.PlayTranscode) {
		t.Fatalf("claims = %+v, %v, want the session's transcode", claims, err)
	}
	guests.playback.SessionRecipeStore = nil
	_, err = guests.withSidecarReferences(t.Context(), response("https://proxy.example/stream/token"))
	if failure, ok := errors.AsType[*PlaybackOperationError](err); !ok || failure.Status != http.StatusServiceUnavailable {
		t.Fatalf("error = %v, want 503", err)
	}
}

// A play that names a TV channel follows its schedule and may switch files. A
// guest's play is the party's title, whatever origin their request names.
func TestPartyGuestStartIsNeverAChannelsPlay(t *testing.T) {
	req := partyGuestStartRequest(playback.StartRequestV3{Origin: playback.PlayOriginTVV3}, watchtogether.GuestPrincipal{}, watchtogether.GuestStream{FileID: 7})
	if req.FollowsSchedule() || req.FileID != 7 {
		t.Fatalf("origin = %q, file = %d, want the party's file from the library", req.Origin, req.FileID)
	}
}

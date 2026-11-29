package jellycompat

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

func TestMediaSegmentsPreservesOccurrencesAndLegacyIDs(t *testing.T) {
	version := &catalog.FileVersion{MarkerSegments: []models.MarkerSegment{
		{Kind: "intro", StartSeconds: 10, EndSeconds: 20},
		{Kind: "intro", StartSeconds: 40, EndSeconds: 50},
		{Kind: "credits", StartSeconds: 100, EndSeconds: 110},
	}}
	segments := buildMediaSegmentDTOs("item", version)
	if len(segments) != 3 || segments[0].EndTicks != secondsToTicks(20) || segments[1].StartTicks != secondsToTicks(40) || segments[2].Type != "Outro" {
		t.Fatalf("segments = %+v", segments)
	}
	if segments[0].Id == segments[1].Id || segments[0].Id != deriveSegmentID("item", "Intro") {
		t.Fatalf("occurrence IDs collide or changed legacy identity: %+v", segments)
	}
	legacy := buildMediaSegmentDTOs("item", &catalog.FileVersion{Intro: &catalog.Marker{Start: 10, End: 20}})
	if len(legacy) != 1 || legacy[0] != segments[0] {
		t.Fatalf("legacy marker fallback = %+v", legacy)
	}
}

// Jellyfin opens its next-episode affordance at the Outro, so only the end
// credits (the credits occurrence starting last inside the file) are an Outro.
func TestMediaSegmentsEmitOutroOnlyForEndCredits(t *testing.T) {
	for _, tc := range []struct {
		name      string
		duration  int
		credits   []models.MarkerSegment
		wantStart float64
	}{
		{
			name:     "credits around a mid-credits scene",
			duration: 1000,
			credits: []models.MarkerSegment{
				{Kind: "credits", StartSeconds: 900, EndSeconds: 950},
				{Kind: "credits", StartSeconds: 800, EndSeconds: 850},
			},
			wantStart: 900,
		},
		{
			name: "unknown duration",
			credits: []models.MarkerSegment{
				{Kind: "credits", StartSeconds: 800, EndSeconds: 850},
				{Kind: "credits", StartSeconds: 900, EndSeconds: 950},
			},
			wantStart: 900,
		},
		{
			name:     "a range starting at the end of the file is never reached",
			duration: 1000,
			credits: []models.MarkerSegment{
				{Kind: "credits", StartSeconds: 950, EndSeconds: 999},
				{Kind: "credits", StartSeconds: 1000, EndSeconds: 1050},
			},
			wantStart: 950,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			version := &catalog.FileVersion{Duration: tc.duration,
				MarkerSegments: append([]models.MarkerSegment{{Kind: "intro", StartSeconds: 10, EndSeconds: 20}}, tc.credits...)}
			var outros []mediaSegmentDTO
			for _, segment := range buildMediaSegmentDTOs("item", version) {
				if segment.Type == "Outro" {
					outros = append(outros, segment)
				}
			}
			if len(outros) != 1 || outros[0].StartTicks != secondsToTicks(tc.wantStart) {
				t.Fatalf("Outro segments = %+v, want one starting at %v", outros, tc.wantStart)
			}
			// The end-credits Outro keeps the identity clients cache it by.
			if outros[0].Id != deriveSegmentID("item", "Outro") {
				t.Fatalf("Outro identity = %s, want the legacy one", outros[0].Id)
			}
		})
	}
}

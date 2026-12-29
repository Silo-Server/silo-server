package jellycompat

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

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

package markers

import (
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

func TestApplyResultKeepsOccurrencesAndManualEdits(t *testing.T) {
	file := &models.MediaFile{Duration: 1000, IntroStart: new(10.0), IntroEnd: new(50.0),
		IntroMarkersSource: new(models.MarkerSourceManual)}
	result := Result{ProviderID: "provider", SourceClass: models.MarkerSourceOnline, RefreshedProviders: []string{"provider"},
		Markers: []Marker{
			{Kind: MarkerKindCredits, Start: 900 * time.Second, End: 950 * time.Second, Confidence: 0.9},
			{Kind: MarkerKindIntro, Start: 20 * time.Second, End: 60 * time.Second, Confidence: 0.9},
			{Kind: MarkerKindCredits, Start: 800 * time.Second, End: 850 * time.Second, Confidence: 0.9},
		}}
	payload := BuildUpdatePayload(result)
	// Both credits ranges are placeable in the 1000s movie's tail window (it
	// opens at 12:30). The singular bounds name the end credits, the last
	// occurrence (900..950), not the earliest (800..850).
	if len(payload.Credits.Ranges) != 2 || *payload.Credits.Start != 900 || *payload.Credits.End != 950 {
		t.Fatalf("lost credit occurrences or wrong legacy range: %+v", payload.Credits)
	}
	next := ApplyResult(file, result)
	if *next.IntroStart != 10 || len(next.MarkerSegments) != 3 || *next.CreditsStart != 900 {
		t.Fatalf("incorrect marker projection: %+v", next.MarkerSegments)
	}
	if file.CreditsStart != nil || len(file.MarkerSegments) != 0 {
		t.Fatal("on-demand projection changed the stored file snapshot")
	}
	cleared := ApplyResult(next, Result{RefreshedProviders: []string{"provider"}})
	if cleared.CreditsStart != nil || len(cleared.MarkerSegments) != 1 || *cleared.IntroStart != 10 {
		t.Fatal("provider miss did not clear only that provider's ranges")
	}
}

// A provider can report an early credits block beside the end credits. Every
// occurrence is kept for the file, while the singular bounds name the end
// credits, the occurrence that drives the end-of-file affordance.
func TestApplyResultKeepsEveryCreditsOccurrenceBesideEndCredits(t *testing.T) {
	// A 40-minute episode, whose end-credits window opens at 32:30. The end
	// credits run to the end of the file; an early credits block sits well
	// before the window.
	file := &models.MediaFile{Duration: 2400, EpisodeID: "episode"}
	result := Result{ProviderID: "provider", SourceClass: models.MarkerSourceOnline, RefreshedProviders: []string{"provider"},
		Markers: []Marker{
			{Kind: MarkerKindCredits, Start: 2350 * time.Second, End: 2400 * time.Second, Confidence: 0.9},
			{Kind: MarkerKindCredits, Start: 300 * time.Second, End: 340 * time.Second, Confidence: 0.9},
		}}

	next := ApplyResult(file, result)

	var credits []models.MarkerSegment
	for _, segment := range next.MarkerSegments {
		if segment.Kind == models.MarkerSegmentCredits {
			credits = append(credits, segment)
		}
	}
	if len(credits) != 2 {
		t.Fatalf("credits occurrences = %d, want both kept: %+v", len(credits), next.MarkerSegments)
	}
	if next.CreditsStart == nil || *next.CreditsStart != 2350 || next.CreditsEnd == nil || *next.CreditsEnd != 2400 {
		t.Fatalf("singular credits = %v-%v, want the end credits 2350-2400", next.CreditsStart, next.CreditsEnd)
	}
}

func TestManualDeletionRejectsAutomaticProjection(t *testing.T) {
	file := &models.MediaFile{Duration: 1000, IntroMarkersSource: new(models.MarkerSourceManual)}
	for _, source := range []string{models.MarkerSourceOnline, models.MarkerSourcePlugin, models.MarkerSourceScanner, models.MarkerSourceS3} {
		result := Result{ProviderID: "provider", SourceClass: source, Markers: []Marker{
			{Kind: MarkerKindIntro, Start: 10 * time.Second, End: 30 * time.Second},
			{Kind: MarkerKindRecap, Start: 40 * time.Second, End: 60 * time.Second},
		}}
		next := ApplyResult(file, result)
		if next.IntroStart != nil || next.IntroEnd != nil || next.RecapStart == nil || *next.RecapStart != 40 {
			t.Fatalf("%s restored deleted intro or suppressed unrelated recap: %+v", source, next.MarkerSegments)
		}
		if file.RecapStart != nil {
			t.Fatal("projection mutated stored snapshot")
		}
	}
	if !CanWriteMarkerUpdate(SegmentPayload{Source: models.MarkerSourceManual}, SegmentPayload{Source: models.MarkerSourceManual, Start: new(12.0), End: new(34.0)}) {
		t.Fatal("explicit manual replacement must be allowed")
	}
}

func TestApplyResultKeepsInBoundsCreditsBesideAnOutOfBoundsOccurrence(t *testing.T) {
	// An occurrence past the end of the file cannot be stored, and the whole
	// update is rejected for it: the occurrences that do belong to the file must
	// still be written.
	file := &models.MediaFile{Duration: 2400, EpisodeID: "episode"}
	result := Result{ProviderID: "provider", SourceClass: models.MarkerSourceOnline,
		Markers: []Marker{
			{Kind: MarkerKindCredits, Start: 2350 * time.Second, End: 2400 * time.Second, Confidence: 0.9},
			// This occurrence starts inside the end-credits window and is short
			// enough to pass the placement rule on its own, so only the
			// bounds check rejects it. Upstream rejected the whole update for
			// it; the in-bounds end credits must still be written.
			{Kind: MarkerKindCredits, Start: 2360 * time.Second, End: 2500 * time.Second, Confidence: 0.9},
		}}

	next := ApplyResult(file, result)

	if next.CreditsStart == nil || *next.CreditsStart != 2350 {
		t.Fatalf("credits start = %v, want the in-bounds end credits", next.CreditsStart)
	}
	for _, segment := range next.MarkerSegments {
		if segment.Kind == models.MarkerSegmentCredits && segment.EndSeconds > 2401 {
			t.Fatalf("stored an out-of-bounds occurrence: %+v", segment)
		}
	}
}

func TestApplyResultTreatsCreditsBeforeTheIntroEndAsUnplaceable(t *testing.T) {
	// The placement rule, not the tail window alone, decides whether a credits
	// occurrence can belong to the file. One that starts inside the window but
	// before the intro ends is not an end credits, so a set made only of such
	// occurrences is a withdrawal rather than a set of ranges.
	file := &models.MediaFile{Duration: 2400, EpisodeID: "episode", IntroEnd: new(2390.0)}
	result := Result{ProviderID: "provider", SourceClass: models.MarkerSourceOnline,
		Markers: []Marker{
			{Kind: MarkerKindCredits, Start: 2370 * time.Second, End: 2400 * time.Second, Confidence: 0.9},
		}}

	next := ApplyResult(file, result)

	if next.CreditsStart != nil {
		t.Fatalf("credits start = %v, want a withdrawal", *next.CreditsStart)
	}
	for _, segment := range next.MarkerSegments {
		if segment.Kind == models.MarkerSegmentCredits {
			t.Fatalf("kept an unplaceable credits occurrence: %+v", segment)
		}
	}
}

func TestChromaprintV5SupersedesV4AndYieldsToVersionCopy(t *testing.T) {
	v4 := SegmentPayload{Source: models.MarkerSourceScanner, Algorithm: "chromaprint:v4", Confidence: new(0.90), Start: new(10.0), End: new(60.0)}
	v4Sub := SegmentPayload{Source: models.MarkerSourceScanner, Algorithm: "chromaprint:dialogue:v4", Confidence: new(0.90), Start: new(10.0), End: new(60.0)} //nolint:misspell // Persisted algorithm identifier.
	v5 := SegmentPayload{Source: models.MarkerSourceScanner, Algorithm: "chromaprint:v5", Confidence: new(0.65), Start: new(11.0), End: new(59.0)}
	// Lower confidence than v5, so only its rank keeps the version copy.
	vcopy := SegmentPayload{Source: models.MarkerSourceScanner, Algorithm: "episode-version-copy:v1", Confidence: new(0.60), Start: new(10.0), End: new(60.0)}

	if !CanWriteMarkerUpdate(v4, v5) {
		t.Fatal("chromaprint:v5 must replace chromaprint:v4")
	}
	if !CanWriteMarkerUpdate(v4Sub, v5) {
		t.Fatal("chromaprint:v5 must replace chromaprint:dialogue:v4") //nolint:misspell // Persisted algorithm identifier.
	}
	if CanWriteMarkerUpdate(vcopy, v5) {
		t.Fatal("chromaprint:v5 must not replace episode-version-copy:v1")
	}
}

func TestCreditsV2SupersedesV1AndYieldsToVersionCopy(t *testing.T) {
	v1Audio := SegmentPayload{Source: models.MarkerSourceScanner, Algorithm: "credits-audio:v1", Confidence: new(0.90), Start: new(1400.0), End: new(1450.0)}
	v1AV := SegmentPayload{Source: models.MarkerSourceScanner, Algorithm: "credits-audio:video:v1", Confidence: new(0.95), Start: new(1400.0), End: new(1450.0)}
	v1Video := SegmentPayload{Source: models.MarkerSourceScanner, Algorithm: "credits-video:v1", Confidence: new(0.60), Start: new(1400.0), End: new(1450.0)}
	v2Audio := SegmentPayload{Source: models.MarkerSourceScanner, Algorithm: "credits-audio:v2", Confidence: new(0.65), Start: new(1405.0), End: new(1450.0)}
	v2AV := SegmentPayload{Source: models.MarkerSourceScanner, Algorithm: "credits-audio:video:v2", Confidence: new(0.70), Start: new(1405.0), End: new(1450.0)}
	v2Video := SegmentPayload{Source: models.MarkerSourceScanner, Algorithm: "credits-video:v2", Confidence: new(0.55), Start: new(1405.0), End: new(1450.0)}
	vcopy := SegmentPayload{Source: models.MarkerSourceScanner, Algorithm: "credits-version-copy:v1", Confidence: new(0.60), Start: new(1400.0), End: new(1450.0)}

	for _, existing := range []SegmentPayload{v1Audio, v1AV, v1Video} {
		for _, incoming := range []SegmentPayload{v2Audio, v2AV, v2Video} {
			if !CanWriteMarkerUpdate(existing, incoming) {
				t.Fatalf("%s must replace %s", incoming.Algorithm, existing.Algorithm)
			}
		}
	}
	if !CanWriteMarkerUpdate(v2AV, v2Audio) {
		t.Fatal("credits-audio:v2 must replace credits-audio:video:v2 under the same-version season-scored rule")
	}
	for _, incoming := range []SegmentPayload{v2Audio, v2AV, v2Video} {
		if CanWriteMarkerUpdate(vcopy, incoming) {
			t.Fatalf("%s must not replace credits-version-copy:v1", incoming.Algorithm)
		}
	}
}

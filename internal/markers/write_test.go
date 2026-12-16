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
	// Both credits ranges fit the 1000s movie's tail window. The singular
	// bounds name the end credits, the last occurrence.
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
	if !CanWriteMarkerUpdate(SegmentPayload{Source: models.MarkerSourceManual}, SegmentPayload{Source: models.MarkerSourceManual, Start: new(12.0), End: new(34.0)}, nil) {
		t.Fatal("explicit manual replacement must be allowed")
	}
}

// A provider can return the same theme timed for two cuts of the episode.
// The file's audio can identify either cut, even after the pair was stored.
func TestAudioResolvesTwoIntroTimingsInEitherOrder(t *testing.T) {
	for _, tt := range []struct {
		source, algorithm string
		start, end        time.Duration
	}{
		{models.MarkerSourcePlugin, "chromaprint:v5", 20 * time.Second, 98 * time.Second},
		{models.MarkerSourceOnline, "chromaprint:anchor:v5", 122 * time.Second, 202 * time.Second},
		{models.MarkerSourcePlugin, "chromaprint:recap:v5", 11 * time.Second, 91 * time.Second},
		{models.MarkerSourcePlugin, "chromaprint:displaced:v5", 13 * time.Second, 93 * time.Second},
		{models.MarkerSourcePlugin, "chromaprint:displaced-copy:v5", 13 * time.Second, 93 * time.Second},
	} {
		provider := Result{SourceClass: tt.source, Markers: []Marker{
			{Kind: MarkerKindIntro, Start: 122 * time.Second, End: 202500 * time.Millisecond, Confidence: 1},
			{Kind: MarkerKindIntro, Start: 11 * time.Second, End: 91 * time.Second, Confidence: 1},
			{Kind: MarkerKindCredits, Start: 2700 * time.Second, End: 2800 * time.Second, Confidence: 1},
		}}
		audio := Result{SourceClass: models.MarkerSourceScanner, Algorithm: tt.algorithm,
			Markers: []Marker{{Kind: MarkerKindIntro, Start: tt.start, End: tt.end, Confidence: 0.65}}}
		file := &models.MediaFile{Duration: 2800}
		stored := ApplyResult(file, provider)
		if len(stored.MarkerSegments) != 3 {
			t.Fatalf("without audio, want both intros and credits, got %+v", stored.MarkerSegments)
		}
		local := ApplyResult(file, audio)
		for _, got := range []*models.MediaFile{ApplyResult(stored, audio), ApplyResult(local, provider), OverlayOnline(local, stored)} {
			if len(got.MarkerSegments) != 2 || got.CreditsStart == nil || *got.CreditsStart != 2700 ||
				*got.IntroMarkersSource != models.MarkerSourceScanner || *got.IntroStart != tt.start.Seconds() || *got.IntroEnd != tt.end.Seconds() {
				t.Errorf("%s should keep the local bounds and provider credits, got %+v", tt.algorithm, got.MarkerSegments)
			}
		}
	}
}

func TestUnresolvedProviderRangesKeepPrecedence(t *testing.T) {
	intro := func(start, end float64) models.MarkerSegment {
		return models.MarkerSegment{Kind: models.MarkerSegmentIntro, StartSeconds: start, EndSeconds: end}
	}
	first, second := intro(10, 90), intro(120, 200)
	pair := []models.MarkerSegment{first, second}
	for _, tt := range []struct {
		name                   string
		ranges                 []models.MarkerSegment
		start, end, confidence float64
	}{
		{"single", pair[:1], 10, 90, 0.90},
		{"more occurrences", []models.MarkerSegment{first, second, intro(240, 320)}, 10, 90, 0.90},
		{"different lengths", []models.MarkerSegment{first, intro(120, 180)}, 10, 90, 0.90},
		{"overlap", []models.MarkerSegment{first, intro(80, 160)}, 10, 90, 0.90},
		{"distant repeat", []models.MarkerSegment{first, intro(1500, 1580)}, 10, 90, 0.90},
		{"partial match", pair, 10, 44, 0.90},
		{"audio extends into story", pair, 10, 115, 0.90},
		{"weak match", pair, 10, 90, 0.30},
	} {
		provider := SegmentPayload{Source: models.MarkerSourcePlugin, Start: &first.StartSeconds, End: &first.EndSeconds, Ranges: tt.ranges}
		audio := SegmentPayload{Source: models.MarkerSourceScanner, Algorithm: "chromaprint:v5", Start: &tt.start, End: &tt.end, Confidence: &tt.confidence}
		if CanWriteMarkerUpdate(provider, audio, nil) || !CanWriteMarkerUpdate(audio, provider, nil) {
			t.Errorf("%s: provider should keep precedence", tt.name)
		}
	}
}

func TestChapterAfterRecapCannotChooseAProviderTiming(t *testing.T) {
	file := &models.MediaFile{Duration: 1500, Chapters: []models.MediaChapter{
		{Title: "Recap", EndSeconds: 90}, {Title: "Scene", StartSeconds: 90}, {Title: "Intro", StartSeconds: 102, EndSeconds: 152},
	}}
	chapter := Result{SourceClass: models.MarkerSourceScanner, Algorithm: chapterAlgorithm, Markers: []Marker{
		{Kind: MarkerKindIntro, Start: 102 * time.Second, End: 152 * time.Second, Confidence: 0.95},
	}}
	provider := Result{SourceClass: models.MarkerSourcePlugin, Markers: []Marker{
		{Kind: MarkerKindIntro, Start: 12 * time.Second, End: 62 * time.Second, Confidence: 1},
		{Kind: MarkerKindIntro, Start: 102 * time.Second, End: 152 * time.Second, Confidence: 1},
	}}
	stored := ApplyResult(file, chapter)
	view := ApplyResult(file, provider)
	for _, got := range []*models.MediaFile{ApplyResult(stored, provider), ApplyResult(view, chapter), OverlayOnline(stored, view)} {
		if len(got.MarkerSegments) != 2 || *got.IntroMarkersSource != models.MarkerSourcePlugin {
			t.Errorf("unverified chapter chose the late intro: %+v", got.MarkerSegments)
		}
	}
	// An ordinary confidence comparison must respect the same check.
	provider.Markers = provider.Markers[:1]
	provider.Markers[0].Confidence = 0.6
	if got := ApplyResult(stored, provider); *got.IntroStart != 12 {
		t.Errorf("unverified chapter overrode the single provider timing: %+v", got.MarkerSegments)
	}
}

func TestChromaprintV5SupersedesV4AndYieldsToVersionCopy(t *testing.T) {
	v4 := SegmentPayload{Source: models.MarkerSourceScanner, Algorithm: "chromaprint:v4", Confidence: new(0.90), Start: new(10.0), End: new(60.0)}
	v4Sub := SegmentPayload{Source: models.MarkerSourceScanner, Algorithm: "chromaprint:dialogue:v4", Confidence: new(0.90), Start: new(10.0), End: new(60.0)} //nolint:misspell // Persisted algorithm identifier.
	v5 := SegmentPayload{Source: models.MarkerSourceScanner, Algorithm: "chromaprint:v5", Confidence: new(0.65), Start: new(11.0), End: new(59.0)}
	// Lower confidence than v5, so only its rank keeps the version copy.
	vcopy := SegmentPayload{Source: models.MarkerSourceScanner, Algorithm: "episode-version-copy:v1", Confidence: new(0.60), Start: new(10.0), End: new(60.0)}

	if !CanWriteMarkerUpdate(v4, v5, nil) {
		t.Fatal("chromaprint:v5 must replace chromaprint:v4")
	}
	if !CanWriteMarkerUpdate(v4Sub, v5, nil) {
		t.Fatal("chromaprint:v5 must replace chromaprint:dialogue:v4") //nolint:misspell // Persisted algorithm identifier.
	}
	if CanWriteMarkerUpdate(vcopy, v5, nil) {
		t.Fatal("chromaprint:v5 must not replace episode-version-copy:v1")
	}
}

// An intro placed from an anchor and the season's plain result are one
// detector version: whichever the latest analysis gives replaces the other,
// so a season that loses its anchor does not keep the transferred intro.
func TestChromaprintAnchorAndPlainResultsReplaceEachOther(t *testing.T) {
	anchor := SegmentPayload{Source: models.MarkerSourceScanner, Algorithm: "chromaprint:anchor:v5", Confidence: new(0.90), Start: new(30.0), End: new(90.0)}
	plain := SegmentPayload{Source: models.MarkerSourceScanner, Algorithm: "chromaprint:v5", Confidence: new(0.65), Start: new(25.0), End: new(96.0)}
	v4 := SegmentPayload{Source: models.MarkerSourceScanner, Algorithm: "chromaprint:v4", Confidence: new(0.95), Start: new(25.0), End: new(96.0)}
	vcopy := SegmentPayload{Source: models.MarkerSourceScanner, Algorithm: "episode-version-copy:v1", Confidence: new(0.60), Start: new(30.0), End: new(90.0)}

	if !CanWriteMarkerUpdate(anchor, plain, nil) {
		t.Fatal("chromaprint:v5 must replace chromaprint:anchor:v5")
	}
	if !CanWriteMarkerUpdate(plain, anchor, nil) {
		t.Fatal("chromaprint:anchor:v5 must replace chromaprint:v5")
	}
	if !CanWriteMarkerUpdate(v4, anchor, nil) {
		t.Fatal("chromaprint:anchor:v5 must replace chromaprint:v4")
	}
	if CanWriteMarkerUpdate(vcopy, anchor, nil) {
		t.Fatal("chromaprint:anchor:v5 must not replace episode-version-copy:v1")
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
			if !CanWriteMarkerUpdate(existing, incoming, nil) {
				t.Fatalf("%s must replace %s", incoming.Algorithm, existing.Algorithm)
			}
		}
	}
	if !CanWriteMarkerUpdate(v2AV, v2Audio, nil) {
		t.Fatal("credits-audio:v2 must replace credits-audio:video:v2 under the same-version season-scored rule")
	}
	for _, incoming := range []SegmentPayload{v2Audio, v2AV, v2Video} {
		if CanWriteMarkerUpdate(vcopy, incoming, nil) {
			t.Fatalf("%s must not replace credits-version-copy:v1", incoming.Algorithm)
		}
	}
}

func TestRecapCorrectionSurvivesRefresh(t *testing.T) {
	local := SegmentPayload{Source: models.MarkerSourceScanner, Algorithm: "chromaprint:recap:v5", Start: new(11.0), End: new(91.0), Confidence: new(0.9)}
	late := SegmentPayload{Source: models.MarkerSourcePlugin, Algorithm: "introdb:v4", Start: new(122.0), End: new(202.0), Confidence: new(1.0)}
	if CanWriteMarkerUpdate(local, late, nil) || !CanWriteMarkerUpdate(late, local, nil) {
		t.Error("a provider returning only the displaced intro won over verified audio")
	}
	weak := SegmentPayload{Source: models.MarkerSourceScanner, Algorithm: "chromaprint:v5", Start: new(0.0), End: new(12.0), Confidence: new(0.3)}
	if CanWriteMarkerUpdate(local, weak, nil) {
		t.Error("short logo displaced a verified theme")
	}
	theme := SegmentPayload{Source: models.MarkerSourceScanner, Algorithm: "chromaprint:v5", Start: new(31.0), End: new(111.0), Confidence: new(0.65)}
	if !CanWriteMarkerUpdate(local, theme, nil) {
		t.Error("old recap correction blocked the new season match")
	}
	local.Algorithm = "chapter:v1"
	late.Ranges = []models.MarkerSegment{{Kind: "intro", StartSeconds: 11, EndSeconds: 91}, {Kind: "intro", StartSeconds: 122, EndSeconds: 202}}
	if CanWriteMarkerUpdate(local, late, nil) {
		t.Error("provider added a second skip over a matching single chapter")
	}
}

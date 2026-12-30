package scanner

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/models"
)

func TestSubtitleJSONBRoundTripAcrossFiles(t *testing.T) {
	// A track at index zero with no flags must not inherit the previous
	// file's stream index or change which subtitles the player selects.
	file := models.MediaFile{
		SubtitleTracks:    []models.SubtitleTrack{{Index: 5, Forced: true, Default: true, HearingImpaired: true, External: true}},
		ExternalSubtitles: []models.ExternalSubtitle{{Forced: true, Default: true, HearingImpaired: true}},
	}
	tracks := []models.SubtitleTrack{{Codec: "subrip"}, {Index: 4, Codec: "webvtt", IndexOnly: true, Forced: true}}
	sidecars := []models.ExternalSubtitle{{Path: "film.en.srt"}, {Path: "film.de.sdh.srt", HearingImpaired: true}}
	embedded, err := serializeJSONB(tracks)
	if err != nil {
		t.Fatal(err)
	}
	external, err := serializeJSONB(sidecars)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(embedded, []byte(":false")) || bytes.Contains(external, []byte(":false")) {
		t.Errorf("stored redundant flags in %s or %s", embedded, external)
	}
	row := mediaFileRowScan{subtitleTracksJSON: embedded, externalSubtitlesJSON: external}
	if err := row.apply(&file); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(file.SubtitleTracks, tracks) || !slices.Equal(file.ExternalSubtitles, sidecars) {
		t.Fatalf("read back tracks %+v and sidecars %+v", file.SubtitleTracks, file.ExternalSubtitles)
	}
}

func TestRecomputeSharedMarkerAttributionPromotesHigherPrioritySource(t *testing.T) {
	scannerSource := models.MarkerSourceScanner
	manual := models.MarkerSourceManual
	scannerConfidence := 0.5
	manualConfidence := 0.9

	nextSource, nextConfidence := recomputeSharedMarkerAttribution(
		nil,
		nil,
		segmentState{
			start:      floatPtr(0),
			end:        floatPtr(10),
			source:     &scannerSource,
			confidence: &scannerConfidence,
		},
		segmentState{
			start:      floatPtr(20),
			end:        floatPtr(30),
			source:     &manual,
			confidence: &manualConfidence,
		},
	)

	if nextSource == nil || *nextSource != models.MarkerSourceManual {
		t.Fatalf("next source = %v, want manual", nextSource)
	}
	if nextConfidence == nil || *nextConfidence != manualConfidence {
		t.Fatalf("next confidence = %v, want %v", nextConfidence, manualConfidence)
	}
}

func floatPtr(v float64) *float64 { return &v }

func TestMarkerUpdateDropsCreditsOutsideCreditsWindow(t *testing.T) {
	// A 40-minute episode, whose credits window opens at 32:30, from a
	// provider that copied its intro into the credits.
	for _, tc := range []struct {
		name        string
		update      MarkerUpdate
		wantCredits []models.MarkerSegment
	}{
		{
			name: "singular bounds",
			update: MarkerUpdate{
				IntroStart: floatPtr(94), IntroEnd: floatPtr(114),
				CreditsStart: floatPtr(94), CreditsEnd: floatPtr(112),
				MarkersSource: models.MarkerSourcePlugin,
			},
		},
		{
			name: "ranges",
			update: MarkerUpdate{
				Segments: []models.MarkerSegment{
					{Kind: models.MarkerSegmentIntro, StartSeconds: 94, EndSeconds: 114},
					{Kind: models.MarkerSegmentCredits, StartSeconds: 94, EndSeconds: 112},
					{Kind: models.MarkerSegmentCredits, StartSeconds: 1300, EndSeconds: 1400},
					{Kind: models.MarkerSegmentCredits, StartSeconds: 2300, EndSeconds: 2400},
					// Credits before a mid-credits scene, out of order.
					{Kind: models.MarkerSegmentCredits, StartSeconds: 2000, EndSeconds: 2100},
				},
				MarkersSource: models.MarkerSourceOnline,
			},
			wantCredits: []models.MarkerSegment{
				{Kind: models.MarkerSegmentCredits, StartSeconds: 2000, EndSeconds: 2100},
				{Kind: models.MarkerSegmentCredits, StartSeconds: 2300, EndSeconds: 2400},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := markerMutationState{duration: 2400, file: models.MediaFile{EpisodeID: "episode"}}

			applied, err := applyMarkerUpdateToMutationState(&tc.update, &state, time.Now())
			if err != nil {
				t.Fatalf("apply: %v", err)
			}

			if !applied.intro || state.intro.start == nil || *state.intro.start != 94 {
				t.Fatalf("intro not written: applied=%v start=%v", applied.intro, state.intro.start)
			}
			if tc.wantCredits == nil {
				if applied.credits || state.credits.start != nil || len(state.credits.ranges) != 0 {
					t.Fatalf("early credits written: start=%v ranges=%v", state.credits.start, state.credits.ranges)
				}
				return
			}
			if !applied.credits || !slices.Equal(state.credits.ranges, tc.wantCredits) {
				t.Fatalf("credits ranges = %v, want %v", state.credits.ranges, tc.wantCredits)
			}
			// The singular credits name the end credits, the last occurrence.
			endCredits := tc.wantCredits[len(tc.wantCredits)-1]
			if state.credits.start == nil || *state.credits.start != endCredits.StartSeconds {
				t.Fatalf("credits start = %v, want the end credits at %v", state.credits.start, endCredits.StartSeconds)
			}
		})
	}
}

// The write rechecks credits after the API accepted them, and a drop there is
// silent. It must keep a long movie's manual credits, which start before the
// last 15 minutes (issue #5798), and still drop that range from a provider or
// on an episode.
func TestMarkerUpdateKeepsLongCreditsOnlyWhenManualOnAMovie(t *testing.T) {
	for _, tc := range []struct {
		source, episodeID string
		want              bool
	}{
		{source: models.MarkerSourceManual, want: true},
		{source: models.MarkerSourcePlugin},
		{source: models.MarkerSourceManual, episodeID: "episode"},
	} {
		state := markerMutationState{duration: 13691, file: models.MediaFile{EpisodeID: tc.episodeID}}
		update := MarkerUpdate{CreditsStart: floatPtr(12038), CreditsEnd: floatPtr(13691), MarkersSource: tc.source}
		applied, err := applyMarkerUpdateToMutationState(&update, &state, time.Now())
		if err != nil {
			t.Fatalf("%+v: apply: %v", tc, err)
		}
		if applied.credits != tc.want {
			t.Errorf("%+v: credits written = %v", tc, applied.credits)
		}
	}
}

// A manual clear that a save withholds is written as a manual tombstone with
// the withheld algorithm, replacing a provider's absent answer, so no
// contribution sends it.
func TestManualClearStoresWithheldProvenance(t *testing.T) {
	pluginSource, provider, algorithm := models.MarkerSourcePlugin, "plugin:1:markers", "consensus:v1"
	state := markerMutationState{duration: 1800, file: models.MediaFile{EpisodeID: "episode"}, intro: segmentState{
		source: &pluginSource, provider: &provider, confidence: floatPtr(0.9), algorithm: &algorithm,
	}}
	update := MarkerUpdate{MarkersSource: models.MarkerSourceManual, MarkersConfidence: floatPtr(1), MarkersAlgorithm: markers.ManualAlgorithm,
		IntroProvenance: &SegmentProvenance{Source: models.MarkerSourceManual, Confidence: floatPtr(1), Algorithm: markers.ManualWithheldAlgorithm, Absent: true}}

	changed, err := applyMarkerMutation(&update, markerSegmentFlags{intro: true}, &state, time.Now())
	if err != nil {
		t.Fatalf("apply clear: %v", err)
	}
	intro := state.intro
	if !changed.intro || intro.start != nil || intro.end != nil || intro.provider != nil ||
		intro.source == nil || *intro.source != models.MarkerSourceManual ||
		intro.algorithm == nil || *intro.algorithm != markers.ManualWithheldAlgorithm {
		t.Fatalf("withheld clear not stored as a withheld manual tombstone: changed=%v state=%+v", changed.intro, intro)
	}
}

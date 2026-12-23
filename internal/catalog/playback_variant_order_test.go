package catalog

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestOrderPlaybackVariants(t *testing.T) {
	variant := func(key, raw string, fileID int, res string, hdr bool) PlaybackVariant {
		return PlaybackVariant{
			VariantID:     key + "||",
			EditionKey:    key,
			EditionRaw:    raw,
			PartCount:     1,
			DefaultFileID: fileID,
			Parts: []PlaybackVariantPart{{
				PartIndex:     1,
				DefaultFileID: fileID,
				Versions: []FileVersion{{
					FileID:     fileID,
					EditionKey: key,
					EditionRaw: raw,
					Resolution: res,
					HDR:        hdr,
				}},
			}},
		}
	}

	t.Run("prefers standard then theatrical then other cuts regardless of quality", func(t *testing.T) {
		variants := []PlaybackVariant{
			variant("directors_cut", "Director's Cut", 10, "2160p", true),
			variant("theatrical", "Theatrical", 11, "2160p", false),
			variant("", "", 12, "1080p", false),
		}
		OrderPlaybackVariants(variants, 0, nil, nil)
		want := []string{"", "theatrical", "directors_cut"}
		for i, key := range want {
			if variants[i].EditionKey != key {
				t.Fatalf("variants[%d].EditionKey = %q, want %q (all=%v)", i, variants[i].EditionKey, key, variants)
			}
		}
	})

	t.Run("tie-breaks same preference class by resolution then HDR without comparing file size", func(t *testing.T) {
		variants := []PlaybackVariant{
			variant("unrated", "Unrated", 20, "1080p", false),
			variant("extended", "Extended", 21, "1080p", true),
			variant("directors_cut", "Director's Cut", 22, "2160p", false),
		}
		OrderPlaybackVariants(variants, 0, nil, nil)
		want := []string{"directors_cut", "extended", "unrated"}
		for i, key := range want {
			if variants[i].EditionKey != key {
				t.Fatalf("variants[%d].EditionKey = %q, want %q", i, variants[i].EditionKey, key)
			}
		}
	})

	t.Run("promotes viewer effective edition ahead of standard cut", func(t *testing.T) {
		variants := []PlaybackVariant{
			variant("", "", 30, "2160p", true),
			variant("extended", "Extended", 31, "1080p", false),
		}
		OrderPlaybackVariants(variants, 0, stringPtr("extended"), nil)
		if variants[0].EditionKey != "extended" {
			t.Fatalf("variants[0].EditionKey = %q, want extended", variants[0].EditionKey)
		}
	})

	t.Run("promotes remembered unnamed edition when LastEditionKey is empty string", func(t *testing.T) {
		variants := []PlaybackVariant{
			variant("standard", "Standard", 40, "2160p", true),
			variant("", "", 41, "1080p", false),
		}
		OrderPlaybackVariants(variants, 0, nil, &SeasonUserData{LastEditionKey: stringPtr("")})
		if variants[0].EditionKey != "" || variants[0].DefaultFileID != 41 {
			t.Fatalf("variants[0] = %+v, want unnamed edition (file 41)", variants[0])
		}
	})

	t.Run("promotes last_file_id edition when no edition key is remembered", func(t *testing.T) {
		variants := []PlaybackVariant{
			variant("", "", 50, "2160p", true),
			variant("directors_cut", "Director's Cut", 51, "1080p", false),
		}
		OrderPlaybackVariants(variants, 0, nil, &SeasonUserData{LastFileID: intPtr(51)})
		if variants[0].EditionKey != "directors_cut" {
			t.Fatalf("variants[0].EditionKey = %q, want directors_cut", variants[0].EditionKey)
		}
	})

	t.Run("explicit selectedFileID outranks remembered edition", func(t *testing.T) {
		variants := []PlaybackVariant{
			variant("extended", "Extended", 60, "2160p", true),
			variant("theatrical", "Theatrical", 61, "1080p", false),
		}
		OrderPlaybackVariants(variants, 61, stringPtr("extended"), nil)
		if variants[0].EditionKey != "theatrical" {
			t.Fatalf("variants[0].EditionKey = %q, want theatrical", variants[0].EditionKey)
		}
	})
}

func TestOrderPlaybackVariantsRememberedFallback(t *testing.T) {
	variants := []PlaybackVariant{
		{
			VariantID:     "theatrical||",
			EditionKey:    "theatrical",
			EditionRaw:    "Theatrical",
			DefaultFileID: 70,
			Parts:         []PlaybackVariantPart{{PartIndex: 1, DefaultFileID: 70, Versions: []FileVersion{{FileID: 70, EditionKey: "theatrical", EditionRaw: "Theatrical", Resolution: "2160p", HDR: true}}}},
		},
		{
			VariantID:     "directors_cut||",
			EditionKey:    "directors_cut",
			EditionRaw:    "Director's Cut",
			DefaultFileID: 71,
			Parts:         []PlaybackVariantPart{{PartIndex: 1, DefaultFileID: 71, Versions: []FileVersion{{FileID: 71, EditionKey: "directors_cut", EditionRaw: "Director's Cut", Resolution: "1080p"}}}},
		},
	}
	OrderPlaybackVariants(variants, 0, stringPtr("extended"), &SeasonUserData{
		LastEditionKey: stringPtr("directors_cut"),
	})
	if variants[0].EditionKey != "directors_cut" {
		t.Fatalf("variants[0].EditionKey = %q, want directors_cut", variants[0].EditionKey)
	}
}

func TestSelectPlaybackMarkers(t *testing.T) {
	theatricalIntro := &Marker{Start: 10, End: 40}
	extendedIntro := &Marker{Start: 25, End: 95}
	theatricalCredits := &Marker{Start: 5000, End: 5200}
	extendedCredits := &Marker{Start: 6100, End: 6400}

	versions := []FileVersion{
		{FileID: 10, EditionKey: "theatrical", Resolution: "1080p", Intro: theatricalIntro, Credits: theatricalCredits},
		{FileID: 20, EditionKey: "extended", Resolution: "2160p", Intro: extendedIntro, Credits: extendedCredits},
	}
	variants := []PlaybackVariant{
		{
			VariantID:     "theatrical||",
			EditionKey:    "theatrical",
			DefaultFileID: 10,
			Parts:         []PlaybackVariantPart{{PartIndex: 1, DefaultFileID: 10, Versions: versions[:1]}},
		},
		{
			VariantID:     "extended||",
			EditionKey:    "extended",
			DefaultFileID: 20,
			Parts:         []PlaybackVariantPart{{PartIndex: 1, DefaultFileID: 20, Versions: versions[1:]}},
		},
	}

	// Viewer remembered the extended edition: after OrderPlaybackVariants
	// promotes extended to index 0, SelectPlaybackMarkers must refresh top-level
	// markers to match the extended edition's default file.
	OrderPlaybackVariants(variants, 0, stringPtr("extended"), nil)
	intro, credits, _, _ := SelectPlaybackMarkers(versions, variants, 0, theatricalIntro, theatricalCredits, nil, nil)
	if intro == nil || intro.Start != extendedIntro.Start || intro.End != extendedIntro.End {
		t.Fatalf("intro = %+v, want extended intro %+v", intro, extendedIntro)
	}
	if credits == nil || credits.Start != extendedCredits.Start || credits.End != extendedCredits.End {
		t.Fatalf("credits = %+v, want extended credits %+v", credits, extendedCredits)
	}

	// Explicit selectedFileID overrides the promoted variant's markers.
	intro, credits, _, _ = SelectPlaybackMarkers(versions, variants, 10, extendedIntro, extendedCredits, nil, nil)
	if intro == nil || intro.Start != theatricalIntro.Start {
		t.Fatalf("explicit file intro = %+v, want theatrical intro %+v", intro, theatricalIntro)
	}
	if credits == nil || credits.Start != theatricalCredits.Start {
		t.Fatalf("explicit file credits = %+v, want theatrical credits %+v", credits, theatricalCredits)
	}

	// When the promoted variant's default file has no markers, SelectPlaybackMarkers
	// leaves them nil instead of inheriting timestamps from another cut.
	versionsNoExtendedMarkers := []FileVersion{
		{FileID: 10, EditionKey: "theatrical", Resolution: "1080p", Intro: theatricalIntro, Credits: theatricalCredits},
		{FileID: 20, EditionKey: "extended", Resolution: "2160p"},
	}
	intro, credits, _, _ = SelectPlaybackMarkers(versionsNoExtendedMarkers, variants, 0, theatricalIntro, theatricalCredits, nil, nil)
	if intro != nil || credits != nil {
		t.Fatalf("promoted variant without markers inherited intro=%+v credits=%+v, want nil", intro, credits)
	}
}

func TestWebSubtitleConformanceCopyMatchesContract(t *testing.T) {
	contractPath := filepath.Join("..", "..", "contracts", "playback", "subtitle-selection-conformance.json")
	webCopyPath := filepath.Join("..", "..", "web", "src", "player", "utils", "subtitleSelectionConformance.json")

	want, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatalf("read contract fixture: %v", err)
	}
	got, err := os.ReadFile(webCopyPath)
	if err != nil {
		t.Fatalf("read web fixture copy: %v", err)
	}
	if !bytes.Equal(want, got) {
		t.Fatalf("%s differs from %s; copy the contract fixture to keep sparse Web CI in sync", webCopyPath, contractPath)
	}
}

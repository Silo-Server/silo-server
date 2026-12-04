package watchtogether

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

type roomWatchDetail struct {
	versions []catalog.FileVersion
}

type unavailableArtworkWatchDetail struct{}

func (unavailableArtworkWatchDetail) GetWatchDetail(_ context.Context, _ string, filter catalog.AccessFilter) (*catalog.WatchDetail, error) {
	if !filter.OmitWatchArtwork {
		return nil, errors.New("artwork provider unavailable")
	}
	return &catalog.WatchDetail{ContentID: "movie-1", Type: "movie", Versions: []catalog.FileVersion{
		{FileID: 1, Resolution: "2160p", EditionKey: "theatrical"},
		{FileID: 2, Resolution: "1080p", EditionKey: "theatrical"},
	}}, nil
}

func (d roomWatchDetail) GetWatchDetail(context.Context, string, catalog.AccessFilter) (*catalog.WatchDetail, error) {
	return &catalog.WatchDetail{ContentID: "movie-1", Type: "movie", Versions: d.versions}, nil
}

func TestRoomSelectionDoesNotImposeResolutionOrRangeLimits(t *testing.T) {
	for _, versions := range [][]catalog.FileVersion{
		{{FileID: 1, Resolution: "1080p", HDR: true}, {FileID: 2, Resolution: "2160p"}},
		{{FileID: 1, Resolution: "1080p"}, {FileID: 2, Resolution: "1080p", HDR: true}},
		{{FileID: 1, Resolution: "2160p", HDR: true}, {FileID: 2, Resolution: "4320p", HDR: true}},
		{{FileID: 2, Resolution: "2160p", HDR: true}},
	} {
		resolver := NewCatalogSelectionResolver(roomWatchDetail{versions})
		selected, err := resolver.ResolveSelection(t.Context(), 7, "host", SelectItemInput{ContentID: "movie-1"})
		if err != nil || selected.FileID == nil || *selected.FileID != 2 {
			t.Fatalf("selection = %+v, error = %v", selected, err)
		}
	}
}

type variantRoomWatchDetail struct {
	detail *catalog.WatchDetail
}

func (d variantRoomWatchDetail) GetWatchDetail(context.Context, string, catalog.AccessFilter) (*catalog.WatchDetail, error) {
	return d.detail, nil
}

func TestRoomSelectionFollowsCanonicalVariantOrderNotLowestFileID(t *testing.T) {
	directorsCut := catalog.FileVersion{FileID: 1, Resolution: "2160p", HDR: true, EditionKey: "directors_cut", EditionRaw: "Director's Cut"}
	standard := catalog.FileVersion{FileID: 2, Resolution: "1080p", EditionKey: "", EditionRaw: ""}
	variants := []catalog.PlaybackVariant{
		{
			VariantID:     "directors_cut||",
			EditionKey:    "directors_cut",
			EditionRaw:    "Director's Cut",
			PartCount:     1,
			DefaultFileID: 1,
			Parts:         []catalog.PlaybackVariantPart{{PartIndex: 1, DefaultFileID: 1, Versions: []catalog.FileVersion{directorsCut}}},
		},
		{
			VariantID:     "default",
			EditionKey:    "",
			PartCount:     1,
			DefaultFileID: 2,
			Parts:         []catalog.PlaybackVariantPart{{PartIndex: 1, DefaultFileID: 2, Versions: []catalog.FileVersion{standard}}},
		},
	}
	catalog.OrderPlaybackVariants(variants, 0, nil, nil)

	resolver := NewCatalogSelectionResolver(variantRoomWatchDetail{detail: &catalog.WatchDetail{
		ContentID:        "movie-1",
		Type:             "movie",
		Versions:         []catalog.FileVersion{directorsCut, standard},
		PlaybackVariants: variants,
	}})
	selected, err := resolver.ResolveSelection(t.Context(), 7, "host", SelectItemInput{ContentID: "movie-1"})
	if err != nil || selected.FileID == nil || *selected.FileID != 2 {
		t.Fatalf("selection = %+v, error = %v; want standard cut file 2", selected, err)
	}

	// Fallback path without PlaybackVariants should also prefer standard over a lower-ID Director's Cut.
	fallbackResolver := NewCatalogSelectionResolver(roomWatchDetail{versions: []catalog.FileVersion{directorsCut, standard}})
	selectedFallback, err := fallbackResolver.ResolveSelection(t.Context(), 7, "host", SelectItemInput{ContentID: "movie-1"})
	if err != nil || selectedFallback.FileID == nil || *selectedFallback.FileID != 2 {
		t.Fatalf("fallback selection = %+v, error = %v; want standard cut file 2", selectedFallback, err)
	}
}

func TestRoomSelectionPrefersOpeningPartOverLaterPartOnlyVariant(t *testing.T) {
	standardPart2 := catalog.FileVersion{FileID: 10, Resolution: "2160p", PresentationPartIndex: 2, PresentationPartTotal: 2}
	theatricalPart1 := catalog.FileVersion{FileID: 20, Resolution: "1080p", EditionKey: "theatrical", EditionRaw: "Theatrical", PresentationPartIndex: 1, PresentationPartTotal: 1}
	variants := []catalog.PlaybackVariant{
		{
			VariantID:     "default",
			PartCount:     2,
			DefaultFileID: 10,
			Parts:         []catalog.PlaybackVariantPart{{PartIndex: 2, DefaultFileID: 10, Versions: []catalog.FileVersion{standardPart2}}},
		},
		{
			VariantID:     "theatrical||",
			EditionKey:    "theatrical",
			EditionRaw:    "Theatrical",
			PartCount:     1,
			DefaultFileID: 20,
			Parts:         []catalog.PlaybackVariantPart{{PartIndex: 1, DefaultFileID: 20, Versions: []catalog.FileVersion{theatricalPart1}}},
		},
	}

	resolver := NewCatalogSelectionResolver(variantRoomWatchDetail{detail: &catalog.WatchDetail{
		ContentID:        "movie-1",
		Type:             "movie",
		Versions:         []catalog.FileVersion{theatricalPart1, standardPart2},
		PlaybackVariants: variants,
	}})
	selected, err := resolver.ResolveSelection(t.Context(), 7, "host", SelectItemInput{ContentID: "movie-1"})
	if err != nil || selected.FileID == nil || *selected.FileID != 20 {
		t.Fatalf("selection = %+v, error = %v; want opening-part file 20", selected, err)
	}
}

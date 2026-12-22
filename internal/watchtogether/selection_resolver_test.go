package watchtogether

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
)

type roomWatchDetail struct {
	versions []catalog.FileVersion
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

// libraryRoomWatchDetail holds movie-1 in libraries 1 and 3, both of which the
// viewer's own access must also allow.
type libraryRoomWatchDetail struct{}

func (libraryRoomWatchDetail) GetWatchDetail(_ context.Context, _ string, filter catalog.AccessFilter) (*catalog.WatchDetail, error) {
	if _, none := filter.LibraryScope([]int{1, 3}); none {
		return nil, catalog.ErrItemNotFound
	}
	if id := filter.PresentationLibraryID; id != nil && *id != 1 && *id != 3 {
		return nil, catalog.ErrItemNotFound
	}
	return &catalog.WatchDetail{ContentID: "movie-1", Type: "movie", Versions: []catalog.FileVersion{{FileID: 7}}}, nil
}

// A library that does not hold the title, or that the host cannot open, selects
// as if none were sent and is not recorded on the room. Recording the second
// kind would tell the host which titles a library they cannot open holds.
func TestRoomSelectionIgnoresLibraryWithoutTheTitle(t *testing.T) {
	resolver := NewCatalogSelectionResolver(libraryRoomWatchDetail{})
	file := 7
	for _, tt := range []struct {
		name          string
		library, want int
	}{
		{"holds the title", 1, 1},
		{"does not hold it", 2, 0},
		{"holds it but is closed to the host", 3, 0},
	} {
		ctx := access.SetScope(t.Context(), access.Scope{AllowedLibraryIDs: []int{1, 2}, LibrariesRestricted: true})
		for _, fileID := range []*int{nil, &file} {
			selected, err := resolver.ResolveSelection(ctx, 7, "host", SelectItemInput{ContentID: "movie-1", FileID: fileID, LibraryID: &tt.library})
			if err != nil {
				t.Errorf("library that %s: error = %v, want the title selected", tt.name, err)
				continue
			}
			got := 0
			if selected.LibraryID != nil {
				got = *selected.LibraryID
			}
			if got != tt.want || selected.FileID == nil || *selected.FileID != file {
				t.Errorf("library that %s: recorded library %d and file %v, want library %d and file %d", tt.name, got, selected.FileID, tt.want, file)
			}
		}
	}

	ctx := access.SetScope(t.Context(), access.Scope{AllowedLibraryIDs: []int{2}, LibrariesRestricted: true})
	for _, library := range []int{1, 2} {
		if _, err := resolver.ResolveSelection(ctx, 7, "host", SelectItemInput{ContentID: "movie-1", LibraryID: &library}); !errors.Is(err, catalog.ErrItemNotFound) {
			t.Errorf("host without the title, library %d: error = %v, want not found", library, err)
		}
	}
}

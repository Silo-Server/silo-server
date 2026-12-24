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

	// A title the host cannot see is refused as an invalid selection (422), as
	// one that does not exist is.
	service := &Service{selectionResolver: resolver}
	ctx := access.SetScope(t.Context(), access.Scope{AllowedLibraryIDs: []int{2}, LibrariesRestricted: true})
	for _, library := range []int{1, 2} {
		if _, err := service.resolveSelection(ctx, 7, "host", SelectItemInput{ContentID: "movie-1", LibraryID: &library}); !errors.Is(err, ErrInvalidSelection) {
			t.Errorf("host without the title, library %d: error = %v, want an invalid selection", library, err)
		}
	}
}

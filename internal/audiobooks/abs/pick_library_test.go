package abs

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// A book in overlapping libraries names the one the caller can see, not the
// first in their list, when another library scanned it last.
func TestPickLibraryPrefersALibraryThatSharesTheBook(t *testing.T) {
	libs := []AudiobookLibrary{{ID: 1}, {ID: 2}, {ID: 3}}
	file := &models.MediaFile{MediaFolderID: 9, SharedLibraryIDs: []int{2, 3}}
	if got := pickLibrary(libs, []*models.MediaFile{nil, file}).ID; got != 2 {
		t.Errorf("hidden owner: library %d, want 2", got)
	}
	file.MediaFolderID = 3
	if got := pickLibrary(libs, []*models.MediaFile{file}).ID; got != 3 {
		t.Errorf("visible owner: library %d, want 3", got)
	}
}

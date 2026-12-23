package scanner

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// A scan leaves an admin's locked fields alone and doesn't count them as a
// change, which would write the show again on every scan.
func TestApplyPodcastShowMetadataKeepsLockedFields(t *testing.T) {
	show := &parsedPodcastShow{Title: "Folder Title", Year: 2024}
	for _, tt := range []struct {
		name        string
		locks       []int
		wantTitle   string
		wantYear    int
		wantChanged bool
	}{
		{"nothing locked", nil, "Folder Title", 2024, true},
		{"both locked", []int{lockedFieldName, lockedFieldReleaseDates}, "Admin Title", 2001, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			item := &models.MediaItem{Type: "podcast", Title: "Admin Title", SortTitle: "Admin Title", Year: 2001, LockedFields: tt.locks}
			changed := applyPodcastShowMetadata(item, show)
			if item.Title != tt.wantTitle || item.Year != tt.wantYear || changed != tt.wantChanged {
				t.Fatalf("title %q, year %d, changed %v; want %q, %d, %v", item.Title, item.Year, changed, tt.wantTitle, tt.wantYear, tt.wantChanged)
			}
		})
	}
}

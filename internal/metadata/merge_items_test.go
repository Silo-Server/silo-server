package metadata

import (
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// Merging two recordings of one book deletes one's chapters and strands its
// bookmarks. They are editions of one book, and the message says so. Other
// types reach the merge, which needs a database.
func TestMergeItemsRefusesBooks(t *testing.T) {
	repo := newFakeItemRepo()
	service := &MetadataService{itemRepo: repo}
	for itemType, want := range map[string]string{
		"book":      "link their editions to one book",
		"audiobook": "link them as editions of one book",
		"ebook":     "link them as editions of one book",
		"manga":     "requires database pool",
		"movie":     "requires database pool",
	} {
		repo.items["from"] = &models.MediaItem{ContentID: "from", Type: itemType}
		repo.items["to"] = &models.MediaItem{ContentID: "to", Type: itemType}
		if err := service.MergeItems(t.Context(), "from", "to"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("merging two items of type %s: %v, want %q", itemType, err, want)
		}
	}
}

package metadata

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// A lock on all images keeps empty slots empty, as it does when enrichment
// starts with the lock in place. A slot's own lock keeps only an image it has.
func TestDropLockedBookFieldsKeepsLockedImageSlots(t *testing.T) {
	for _, tt := range []struct {
		name  string
		locks catalog.ItemFieldLocks
		want  string
	}{
		{"all images, empty slots", catalog.ItemFieldLocks{Fields: []int{int(FieldImages)}}, ""},
		{"poster only, empty slot", catalog.ItemFieldLocks{Fields: []int{int(FieldPoster)}}, "poster backdrop logo"},
		{"poster only, filled slot", catalog.ItemFieldLocks{Fields: []int{int(FieldPoster)}, PosterPath: "admin"}, " backdrop logo"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result := &MetadataResult{PosterPath: "poster", BackdropPath: " backdrop", LogoPath: " logo"}
			DropLockedBookFields(result, tt.locks)
			if got := result.PosterPath + result.BackdropPath + result.LogoPath; got != tt.want {
				t.Fatalf("images left to write = %q, want %q", got, tt.want)
			}
		})
	}
}

package scanner

import (
	"os"
	"reflect"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

func TestSplitAudiobookReconcileRootsProtectsOnlyFailedPaths(t *testing.T) {
	scans := []audiobookRootScan{
		{
			root: "/library/clean",
			seenPaths: map[string]bool{
				"/library/clean/book/track.mp3": true,
			},
		},
		{
			root: "/library/partial",
			candidates: []string{
				"/library/partial/found-book",
			},
			seenPaths: map[string]bool{
				"/library/partial/found-book/track.mp3": true,
			},
			walkFailures: []string{"/library/partial/unreadable"},
		},
		{
			root:    "/library/missing",
			rootErr: os.ErrNotExist,
		},
		{
			root:         "/library/unreadable",
			walkFailures: []string{"/library/unreadable"},
		},
	}

	roots, seen, protected := splitAudiobookReconcileRoots(scans)
	if !reflect.DeepEqual(roots, []string{"/library/clean", "/library/partial"}) {
		t.Fatalf("roots = %#v, want clean and partial roots", roots)
	}
	if !seen["/library/clean/book/track.mp3"] {
		t.Fatalf("seen missing clean-root track: %#v", seen)
	}
	if !seen["/library/partial/found-book/track.mp3"] {
		t.Fatalf("seen missing readable partial-root track: %#v", seen)
	}
	wantProtected := []string{"/library/partial/unreadable", "/library/missing", "/library/unreadable"}
	if !reflect.DeepEqual(protected, wantProtected) {
		t.Fatalf("protected = %#v, want %#v", protected, wantProtected)
	}
}

// An admin's locked fields survive a changed-book rescan, and the fields left
// unlocked follow the new tags: a retagged date moves the year and the release
// date together. The item's overview starts empty, as after an
// admin clears a bad tag description.
func TestApplyBookToMediaItemKeepsLockedFields(t *testing.T) {
	book := &parsedAudiobook{
		Title:       "Tagged Title",
		Year:        2001,
		ReleaseDate: "2001-02-03",
		Genres:      []string{"Tagged Genre"},
		Publisher:   "Tagged Press",
		Overview:    "Tagged overview",
	}
	edited := "2020-05-06"
	tagged := "2001-02-03"
	newItem := func(locked ...int) *models.MediaItem {
		return &models.MediaItem{
			Title:        "Admin Title",
			Year:         2020,
			ReleaseDate:  &edited,
			Genres:       []string{"Admin Genre"},
			Studios:      []string{"Admin Studio"},
			LockedFields: locked,
		}
	}

	for _, tc := range []struct {
		name         string
		locked       []int
		wantTitle    string
		wantYear     int
		wantRelease  string
		wantGenres   []string
		wantStudios  []string
		wantOverview string
	}{
		{"nothing locked", nil, "Tagged Title", 2001, tagged, []string{"Admin Genre", "Tagged Genre"}, []string{"Admin Studio", "Tagged Press"}, "Tagged overview"},
		{
			"everything locked", []int{lockedFieldName, lockedFieldReleaseDates, lockedFieldGenres, lockedFieldStudios, lockedFieldOverview},
			"Admin Title", 2020, edited, []string{"Admin Genre"}, []string{"Admin Studio"}, "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := newItem(tc.locked...)
			applyBookToMediaItem(item, book, false)
			if item.Title != tc.wantTitle {
				t.Errorf("Title = %q, want %q", item.Title, tc.wantTitle)
			}
			if item.Year != tc.wantYear {
				t.Errorf("Year = %d, want %d", item.Year, tc.wantYear)
			}
			if item.ReleaseDate == nil || *item.ReleaseDate != tc.wantRelease {
				t.Errorf("ReleaseDate = %v, want %q", item.ReleaseDate, tc.wantRelease)
			}
			if !slices.Equal(item.Genres, tc.wantGenres) {
				t.Errorf("Genres = %v, want %v", item.Genres, tc.wantGenres)
			}
			if !slices.Equal(item.Studios, tc.wantStudios) {
				t.Errorf("Studios = %v, want %v", item.Studios, tc.wantStudios)
			}
			if item.Overview != tc.wantOverview {
				t.Errorf("Overview = %q, want %q", item.Overview, tc.wantOverview)
			}
		})
	}
}

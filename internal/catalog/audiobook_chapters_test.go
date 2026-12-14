package catalog

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// An admin's book-wide chapter list reaches the per-file views as chapters
// of the part each starts in, timed within that part and ending with it.
func TestSplitAudiobookChaptersOverParts(t *testing.T) {
	parts := []*models.MediaFile{
		{ID: 1, PreciseDuration: 100, Chapters: []models.MediaChapter{{Title: "Embedded"}}},
		{ID: 2, Duration: 100},
	}
	got := SplitAudiobookChapters(parts, []models.MediaChapter{
		{Title: "A", StartSeconds: 0, EndSeconds: 50},
		{Title: "B", StartSeconds: 50, EndSeconds: 150},
		{Title: "C", StartSeconds: 150, EndSeconds: 200},
	})
	var lines []string
	for _, f := range got {
		for _, c := range f.Chapters {
			lines = append(lines, fmt.Sprintf("%d:%d %s %g-%g", f.ID, c.Index, c.Title, c.StartSeconds, c.EndSeconds))
		}
	}
	if want := "1:0 A 0-50,1:1 B 50-100,2:0 C 50-100"; strings.Join(lines, ",") != want {
		t.Errorf("chapters = %s, want %s", strings.Join(lines, ","), want)
	}
	if parts[0].Chapters[0].Title != "Embedded" {
		t.Error("the stored parts were changed")
	}
}

func TestSplitAudiobookChaptersUnsortedInput(t *testing.T) {
	parts := []*models.MediaFile{
		{ID: 1, PreciseDuration: 100},
		{ID: 2, PreciseDuration: 100},
	}
	got := SplitAudiobookChapters(parts, []models.MediaChapter{
		{Title: "Late", StartSeconds: 150, EndSeconds: 200},
		{Title: "Early", StartSeconds: 10, EndSeconds: 50},
	})
	if len(got[0].Chapters) != 1 || got[0].Chapters[0].Title != "Early" || got[0].Chapters[0].StartSeconds != 10 {
		t.Fatalf("part 1 chapters = %+v, want [Early 10-50]", got[0].Chapters)
	}
	if len(got[1].Chapters) != 1 || got[1].Chapters[0].Title != "Late" || got[1].Chapters[0].StartSeconds != 50 {
		t.Fatalf("part 2 chapters = %+v, want [Late 50-100]", got[1].Chapters)
	}
}

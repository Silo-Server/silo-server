package intromarkers

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

func chaptersAt(title string, edges ...float64) []models.MediaChapter {
	var chapters []models.MediaChapter
	for i := 0; i+1 < len(edges); i += 2 {
		chapters = append(chapters, models.MediaChapter{Title: title, StartSeconds: edges[i], EndSeconds: edges[i+1]})
	}
	return chapters
}

// Two act boundaries can both be in reach; the nearer one wins.
func TestSnapIntroToChapterMovesOntoTheNearestEdge(t *testing.T) {
	profile := introProfile(DefaultConfig("ffmpeg"))
	chapters := []models.MediaChapter{
		{StartSeconds: 0, EndSeconds: 58},
		{StartSeconds: 58, EndSeconds: 116},
		{StartSeconds: 116, EndSeconds: 121},
	}
	got := snapIntroToChapter(Segment{Start: 61.4, End: 118.9}, chapters, profile)
	if got.Start != 58 || got.End != 121 {
		t.Fatalf("intro 61.4-118.9 snapped to %v-%v, want 58-121", got.Start, got.End)
	}
}

// A file that opens on its titles has no earlier mark: a start at zero stays
// there even with a chapter edge in reach, though the end still moves.
func TestSnapIntroToChapterKeepsAStartAtZero(t *testing.T) {
	profile := introProfile(DefaultConfig("ffmpeg"))
	got := snapIntroToChapter(Segment{Start: 0, End: 40.8}, chaptersAt("Intro", 0, 3, 3, 42), profile)
	if got.Start != 0 {
		t.Fatalf("start moved from 0 to %v", got.Start)
	}
	if got.End != 42 {
		t.Fatalf("end %v, want the chapter end 42", got.End)
	}
}

// The profile's duration bounds still hold after a move: a chapter that would
// leave an intro longer than the configured maximum does not replace it.
func TestSnapIntroToChapterKeepsTheDurationBounds(t *testing.T) {
	cfg := DefaultConfig("ffmpeg")
	cfg.MaximumIntroDurationSeconds = 20
	profile := introProfile(cfg)
	segment := Segment{Start: 4, End: 19.5}
	if got := snapIntroToChapter(segment, chaptersAt("Intro", 0.5, 23), profile); got != segment {
		t.Fatalf("intro %+v moved to %+v, past the 20s maximum", segment, got)
	}
}

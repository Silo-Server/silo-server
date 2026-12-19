package markers

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// A 3:48:11 movie whose end credits start at 3:20:38, 27½ minutes before the
// end (issue #5798): past the 15-minute window every source shares, inside
// the last quarter an administrator may mark by hand.
func TestManualCreditsReachTheLastQuarterOfALongMovie(t *testing.T) {
	const duration, start = 13691.0, 12038.0
	movie := &models.MediaFile{Duration: duration}
	if err := CreditsLimitsForFile(movie).CheckCreditsPlacement(start, duration, duration, nil); err == nil {
		t.Fatal("automatic credits 27 minutes before the end pass; the shared window should still refuse them")
	}
	manual := ManualCreditsLimitsForFile(movie, duration)
	if err := manual.CheckCreditsPlacement(start, duration, duration, nil); err != nil {
		t.Fatalf("manual credits at 3:20:38 refused: %v", err)
	}
	if err := manual.CheckCreditsPlacement(0.74*duration, duration, duration, nil); err == nil {
		t.Fatal("manual credits before the last quarter pass")
	}
	intro := start + 10
	if err := manual.CheckCreditsPlacement(start, duration, duration, &intro); err == nil {
		t.Fatal("manual credits before the intro ends pass")
	}
	if err := manual.CheckCreditsPlacement(start, start+10, duration, nil); err == nil {
		t.Fatal("manual credits shorter than 15 seconds pass")
	}
}

// Manual bounds are never narrower than the shared ones, and episodes keep
// theirs.
func TestManualCreditsLimitsKeepSharedBoundsElsewhere(t *testing.T) {
	for _, tc := range []struct {
		name     string
		file     *models.MediaFile
		duration float64
	}{
		{"short movie", &models.MediaFile{}, 2400},
		{"one-hour movie", &models.MediaFile{}, 3600},
		{"episode", &models.MediaFile{EpisodeID: "episode"}, 13691},
	} {
		shared, manual := CreditsLimitsForFile(tc.file), ManualCreditsLimitsForFile(tc.file, tc.duration)
		if manual.WindowStart(tc.duration) != shared.WindowStart(tc.duration) || manual.MaxSeconds != shared.MaxSeconds {
			t.Errorf("%s: manual window from %v up to %v s, want the shared %v up to %v s", tc.name,
				manual.WindowStart(tc.duration), manual.MaxSeconds, shared.WindowStart(tc.duration), shared.MaxSeconds)
		}
	}
}

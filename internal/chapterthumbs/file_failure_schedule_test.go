package chapterthumbs

import (
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// A file's first invalid-data read holds it for the schedule's first step,
// not the last, and each later failure moves one step on (#5559).
func TestInvalidDataClimbsTheChapterRetrySchedule(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		before int
		want   time.Duration
	}{{0, 15 * time.Minute}, {1, time.Hour}, {2, 6 * time.Hour}, {3, 24 * time.Hour}, {7, 24 * time.Hour}} {
		got := buildFileFailure(&models.MediaFile{ChapterThumbnailFailureCount: tc.before}, now, reasonDecodeInvalidData, errors.New("invalid data"))
		if got.RetryAfter == nil {
			t.Fatalf("after %d failures: no retry time", tc.before)
		}
		if got.FailureCount != tc.before+1 || got.RetryAfter.Sub(now) != tc.want {
			t.Errorf("after %d failures: count %d, retry in %v; want %d and %v", tc.before, got.FailureCount, got.RetryAfter.Sub(now), tc.before+1, tc.want)
		}
	}
}

package companion

import (
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/dialogue"
	"github.com/Silo-Server/silo-server/internal/models"
)

// TestTranscriptStateSortsASource: a recap waits for a transcript that is on
// its way and goes on without one that cannot come, by the rule a one-file
// read decides a transcript by (dialogue.TranscriptReadiness).
func TestTranscriptStateSortsASource(t *testing.T) {
	now := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	past, future := now.Add(-time.Minute), now.Add(time.Minute)
	file := &models.MediaFile{ID: 7, FileHash: "hash", FileSize: 4096, Duration: 1500}
	current := dialogue.Source{Chosen: &dialogue.SourceRef{Kind: dialogue.KindEmbedded, StreamIndex: 2}}
	changed := dialogue.Source{Chosen: &dialogue.SourceRef{Kind: dialogue.KindEmbedded, StreamIndex: 3}}
	row := func(edit func(*dialogue.Row)) dialogue.Row {
		r := dialogue.Row{State: dialogue.StateComplete, Version: dialogue.PayloadVersion, Identity: dialogue.IdentityOf(file), Source: current}
		edit(&r)
		return r
	}
	for _, tc := range []struct {
		name       string
		row        dialogue.Row
		found      bool
		cur        dialogue.Source
		unanswered bool
		want       dialogue.Readiness
	}{
		{"a complete row of the current source is ready", row(func(*dialogue.Row) {}), true, current, false, dialogue.TranscriptReady},
		{"a file with no row waits for its build", dialogue.Row{}, false, current, false, dialogue.TranscriptPending},
		{"a row a newer server wrote can never be read", row(func(r *dialogue.Row) { r.Version++ }), true, current, false, dialogue.TranscriptUnusable},
		{"a row of an older server waits for a rebuild", row(func(r *dialogue.Row) { r.Version-- }), true, current, false, dialogue.TranscriptPending},
		{"a file that changed waits for a rebuild", row(func(r *dialogue.Row) { r.Identity.FileSize++ }), true, current, false, dialogue.TranscriptPending},
		{"a source that changed waits for a rebuild", row(func(*dialogue.Row) {}), true, changed, false, dialogue.TranscriptPending},
		{"a build under way is waited for", row(func(r *dialogue.Row) { r.State = dialogue.StateBuilding; r.ClaimExpiresAt = &future }), true, current, false, dialogue.TranscriptPending},
		{"a build whose lease ended is waited for", row(func(r *dialogue.Row) { r.State = dialogue.StateBuilding; r.ClaimExpiresAt = &past }), true, current, false, dialogue.TranscriptPending},
		{"a failed build inside its backoff is not waited for", row(func(r *dialogue.Row) { r.State = dialogue.StateFailed; r.RetryAfter = &future }), true, current, false, dialogue.TranscriptUnusable},
		{"a failed build past its backoff is tried again", row(func(r *dialogue.Row) { r.State = dialogue.StateFailed; r.RetryAfter = &past }), true, current, false, dialogue.TranscriptPending},
		{"a file with no subtitles in the language has no transcript", dialogue.Row{}, false, dialogue.Source{}, false, dialogue.TranscriptUnusable},
		{"a file whose sources cannot be listed now has none either", dialogue.Row{}, false, dialogue.Source{}, true, dialogue.TranscriptUnusable},
		{"a file whose sources cannot be listed now is not read from its old row", row(func(*dialogue.Row) {}), true, current, true, dialogue.TranscriptUnusable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := dialogue.TranscriptReadiness(tc.row, tc.found, now, file, tc.cur, tc.unanswered); got != tc.want {
				t.Fatalf("state = %d, want %d", got, tc.want)
			}
		})
	}
}

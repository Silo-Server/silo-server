package autoscan

import (
	"strings"
	"testing"
)

// Postgres jsonb rejects NUL, so one NUL in a reported path would fail the
// event's final update and leave it running.
func TestBoundChangeRecordsReplacesNUL(t *testing.T) {
	records, _ := boundChangeRecords([]ChangeRecord{{
		SourcePath:    "/tv/a\x00b.mkv",
		RewrittenPath: "/mnt/a\x00b.mkv",
		TargetPath:    "/mnt/a\x00b.mkv",
		Detail:        "bad\x00detail",
	}})
	got := records[0]
	for name, value := range map[string]string{"source": got.SourcePath, "rewritten": got.RewrittenPath, "target": got.TargetPath, "detail": got.Detail} {
		if strings.ContainsRune(value, 0) {
			t.Fatalf("%s path still contains NUL: %q", name, value)
		}
	}
	if got.SourcePath != "/tv/a\uFFFDb.mkv" {
		t.Fatalf("source path = %q", got.SourcePath)
	}
}

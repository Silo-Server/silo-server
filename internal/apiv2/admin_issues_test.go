package apiv2

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/issues"
)

func TestIssueVersionOmitsFilePath(t *testing.T) {
	snap := &issues.VersionSnapshot{
		FileID:      42,
		FilePath:    "/media/movies/Secret/file.mkv",
		EditionRaw:  "Director's Cut",
		Resolution:  "2160p",
		HDR:         true,
		VideoCodec:  "hevc",
		FileSize:    1024,
		LibraryName: "Movies",
	}

	viewerJSON, err := json.Marshal(issueVersionOf(snap))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(viewerJSON), "/media/movies/Secret/file.mkv") || strings.Contains(string(viewerJSON), "file_path") {
		t.Fatalf("viewer IssueVersion leaked file_path: %s", viewerJSON)
	}

	adminFile := adminIssueFileOf(issues.IssueFile{
		VersionSnapshot: *snap,
		Present:         true,
	})
	if adminFile.FileID != "42" || adminFile.FilePath != snap.FilePath || adminFile.LibraryName != "Movies" || !adminFile.Present {
		t.Fatalf("adminIssueFileOf = %+v", adminFile)
	}
	if adminFile.Label != "Director's Cut · 2160p HDR · HEVC" {
		t.Fatalf("adminIssueFileOf.Label = %q", adminFile.Label)
	}
}

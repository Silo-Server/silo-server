package dialogue

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/subtitles"
)

// TestSourceReadsDB pins the two batch reads over many files: each
// returns only what was asked, for the asked file, in one query.
func TestSourceReadsDB(t *testing.T) {
	pool := openTestPool(t)
	ctx := t.Context()
	ids := seedMediaFiles(t, pool, 3)
	repo := subtitles.NewPgRepository(pool, nil)

	insert := func(fileID int, language, tag string) {
		t.Helper()
		sub := &subtitles.DownloadedSubtitle{
			MediaFileID: fileID, Provider: "upload", Language: language, Format: subtitles.FormatSRT,
			S3Key:         fmt.Sprintf("dialogue-source-reads/%d/%s/%s", fileID, language, tag),
			ContentSHA256: strings.Repeat(tag, 64)[:64],
		}
		if err := repo.InsertDownloadedSubtitle(ctx, sub); err != nil {
			t.Fatalf("insert downloaded subtitle: %v", err)
		}
	}
	insert(ids[0], "en", "a")
	insert(ids[0], "es", "b")
	insert(ids[1], "en", "c")

	t.Run("downloaded subtitles of several files", func(t *testing.T) {
		got, err := repo.ListDownloadedSubtitlesForFiles(ctx, ids)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || len(got[ids[0]]) != 2 || len(got[ids[1]]) != 1 {
			t.Fatalf("lists = %d files (%d, %d), want files %d and %d holding 2 and 1 rows", len(got), len(got[ids[0]]), len(got[ids[1]]), ids[0], ids[1])
		}
		if first, second := got[ids[0]][0], got[ids[0]][1]; first.Language != "en" || second.Language != "es" {
			t.Fatalf("file %d rows in order = %q, %q, want en then es (creation order)", ids[0], first.Language, second.Language)
		}
		only, err := repo.ListDownloadedSubtitlesForFiles(ctx, ids[1:2])
		if err != nil {
			t.Fatal(err)
		}
		if len(only) != 1 || len(only[ids[1]]) != 1 {
			t.Fatalf("asked for file %d alone, got %d files", ids[1], len(only))
		}
		none, err := repo.ListDownloadedSubtitlesForFiles(ctx, nil)
		if err != nil || len(none) != 0 {
			t.Fatalf("asked for no files: %d files, error %v", len(none), err)
		}
	})

	t.Run("sidecar corrections by file and content", func(t *testing.T) {
		hashA, hashB := strings.Repeat("a", 64), strings.Repeat("b", 64)
		// The same bytes under two files, and two bytes under one file: only
		// the exact (file, bytes) pairs asked for may come back.
		for _, k := range []subtitles.ExternalTimingKey{{MediaFileID: ids[0], ContentSHA256: hashA}, {MediaFileID: ids[1], ContentSHA256: hashA}, {MediaFileID: ids[0], ContentSHA256: hashB}} {
			if _, err := repo.EnsureExternalTiming(ctx, k.MediaFileID, k.ContentSHA256, "/x/en.srt", subtitles.FormatSRT); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := repo.SetExternalTiming(ctx, ids[0], hashA, "/x/en.srt", subtitles.FormatSRT, subtitles.Timing{OffsetMS: 2000}, 1); err != nil {
			t.Fatal(err)
		}
		asked := []subtitles.ExternalTimingKey{{MediaFileID: ids[0], ContentSHA256: hashA}, {MediaFileID: ids[1], ContentSHA256: hashB}}
		got, err := repo.ExternalTimingsByContent(ctx, asked)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 {
			t.Fatalf("returned %d corrections, want only the one stored for (file %d, bytes a): %+v", len(got), ids[0], got)
		}
		row := got[asked[0]]
		if row == nil || row.Timing.OffsetMS != 2000 || row.Revision < 2 {
			t.Fatalf("correction for (file %d, bytes a) = %+v, want offset 2000 and a bumped revision", ids[0], row)
		}
		none, err := repo.ExternalTimingsByContent(ctx, nil)
		if err != nil || len(none) != 0 {
			t.Fatalf("asked for no keys: %d rows, error %v", len(none), err)
		}
	})
}

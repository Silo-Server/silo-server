package scanner

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// A scan stores each audiobook part's fractional length and audio details
// (format name, time base, channel layout, tags), and ends the chapter it
// adds to a part at that length. A book scanned before the details were
// stored, or stored under an older models.AudioFileDetailsVersion, is read
// again by the next ordinary scan, which fills them in.
func TestAudiobookScanStoresFileDetailsDB(t *testing.T) {
	pool := newScannerTestPool(t)
	ctx := t.Context()
	root := t.TempDir()
	book := filepath.Join(root, "Ada Lab", "The Disc Book")
	cd1 := filepath.Join(book, "CD1", "01 - Part 1.mp3")
	cd2 := filepath.Join(book, "CD2", "01 - Part 1.mp3")
	writeTestFile(t, cd1, "audio")
	writeTestFile(t, cd2, "audio")
	ffprobe := filepath.Join(t.TempDir(), "ffprobe")
	writeFakeTool(t, ffprobe, `#!/bin/sh
for last; do :; done
disc=1
case "$last" in *CD2*) disc=2 ;; esac
cat <<JSON
{"format":{"format_name":"mp3","format_long_name":"MP2/3 (MPEG audio layer 2/3)","duration":"40.250000","size":"5","bit_rate":"49103",
 "tags":{"title":"Part $disc","album":"The Disc Book","artist":"Ada Lab","track":"1","disc":"$disc","encoder":"Lavf60"}},
 "streams":[{"index":0,"codec_type":"audio","codec_name":"mp3","channels":1,"channel_layout":"mono","time_base":"1/14112000","bit_rate":"49103"}],
 "chapters":[]}
JSON
`)
	folderID := seedDeadRootTestFolder(t, pool, "audiobooks", fmt.Sprintf("file-details-%d", time.Now().UnixNano()))
	folder := &models.MediaFolder{ID: folderID, Type: "audiobooks", Paths: []string{root}}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id IN (SELECT content_id FROM media_files WHERE media_folder_id = $1)`, folderID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_item_libraries WHERE media_folder_id = $1`, folderID)
	})
	s := NewScanner(NewFileRepository(pool), ffprobe, nil, 1, false, time.Hour)

	check := func(when string) {
		t.Helper()
		for disc, path := range []string{cd1, cd2} {
			var precise *float64
			var detailsJSON, chaptersJSON []byte
			if err := pool.QueryRow(ctx, `SELECT precise_duration, audio_details, chapters FROM media_files
				WHERE media_folder_id = $1 AND file_path = $2 AND missing_since IS NULL`, folderID, path).Scan(&precise, &detailsJSON, &chaptersJSON); err != nil {
				t.Fatalf("%s: read %s: %v", when, path, err)
			}
			if precise == nil || *precise != 40.25 {
				t.Errorf("%s: %s precise_duration = %v, want 40.25", when, path, precise)
			}
			var details models.AudioFileDetails
			if err := json.Unmarshal(detailsJSON, &details); err != nil {
				t.Fatalf("%s: audio_details %s: %v", when, detailsJSON, err)
			}
			if details.Version != models.AudioFileDetailsVersion || details.Format != "MP2/3 (MPEG audio layer 2/3)" || details.TimeBase != "1/14112000" || details.ChannelLayout != "mono" ||
				details.BitRate != 49103 || details.Tags["title"] != fmt.Sprintf("Part %d", disc+1) || details.Tags["encoder"] != "Lavf60" {
				t.Errorf("%s: %s audio_details = %+v", when, path, details)
			}
			var chapters []models.MediaChapter
			if err := json.Unmarshal(chaptersJSON, &chapters); err != nil || len(chapters) != 1 || chapters[0].EndSeconds != 40.25 {
				t.Errorf("%s: %s chapters = %s (%v), want one ending at 40.25", when, path, chaptersJSON, err)
			}
		}
	}

	if _, err := s.ScanSubtree(ctx, folder, root); err != nil {
		t.Fatal(err)
	}
	check("first scan")

	if _, err := pool.Exec(ctx, `UPDATE media_files SET precise_duration = NULL, audio_details = NULL WHERE media_folder_id = $1`, folderID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ScanSubtree(ctx, folder, root); err != nil {
		t.Fatal(err)
	}
	check("rescan of rows without details")

	if _, err := pool.Exec(ctx, `UPDATE media_files SET audio_details = audio_details - 'version' - 'tags' WHERE media_folder_id = $1`, folderID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ScanSubtree(ctx, folder, root); err != nil {
		t.Fatal(err)
	}
	check("rescan of rows with details of an older version")
}

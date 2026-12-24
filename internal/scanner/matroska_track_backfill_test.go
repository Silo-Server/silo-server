package scanner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/matroska"
	"github.com/Silo-Server/silo-server/internal/models"
)

// A file probed before scans recorded hearing_impaired (#5290) gets the flag
// on the tracks its entries mark, even when an older matcher checked it, keeps
// one already set, and is read once. A file probed since is not read: its scan
// recorded what the file says. A file about to gain the flag waits while a
// prepared download of it is queued, since the download fails if the flag
// changes; one that only gains a track number does not.
func TestMatroskaTrackBackfillRecordsHearingImpairedDB(t *testing.T) {
	pool := newScannerTestPool(t)
	ctx := context.Background()
	folderID := seedDeadRootTestFolder(t, pool, "movies", fmt.Sprintf("mkv-sdh-%d", time.Now().UnixNano()))
	dir := t.TempDir()

	type entry struct {
		codecID string
		sdh     bool
	}
	cases := []struct {
		name    string
		entries []entry
		stored  string
		recent  bool
		queued  bool
		held    bool
		want    []bool
	}{
		{
			name:    "same language",
			entries: []entry{{"S_TEXT/UTF8", true}, {"S_TEXT/UTF8", false}, {"S_TEXT/UTF8", false}},
			stored: `[{"index":2,"codec":"subrip","language":"eng","container_track_id":"3"},
				{"index":3,"codec":"subrip","language":"eng","container_track_id":"4"},
				{"index":4,"codec":"subrip","language":"eng","container_track_id":"5","hearing_impaired":true}]`,
			want: []bool{true, false, true},
		},
		{
			name:    "image subtitles",
			entries: []entry{{"S_HDMV/PGS", true}},
			stored:  `[{"index":2,"codec":"hdmv_pgs_subtitle","language":"eng"}]`,
			want:    []bool{true},
		},
		{
			name:    "index-only WebVTT",
			entries: []entry{{matroska.CodecIDWebVTT, true}},
			stored:  `[{"index":2,"codec":"webvtt","index_only":true,"language":"eng","container_track_id":"3"}]`,
			want:    []bool{true},
		},
		{
			name:    "probed since",
			entries: []entry{{"S_TEXT/UTF8", true}},
			stored:  `[{"index":2,"codec":"subrip","language":"eng","container_track_id":"3"}]`,
			recent:  true,
			want:    []bool{false},
		},
		{
			name:    "queued download",
			entries: []entry{{"S_TEXT/UTF8", true}},
			stored:  `[{"index":2,"codec":"subrip","language":"eng","container_track_id":"3"}]`,
			queued:  true,
			held:    true,
			want:    []bool{false},
		},
		{
			name:    "queued download, only an ID to add",
			entries: []entry{{"S_TEXT/UTF8", false}},
			stored:  `[{"index":2,"codec":"subrip","language":"eng"}]`,
			queued:  true,
			want:    []bool{false},
		},
	}

	ids := make([]int, len(cases))
	for i, tc := range cases {
		path := fmt.Sprintf("%s/%d.mkv", dir, i)
		id, _ := insertHDR10PlusBackfillRow(t, ctx, pool, folderID, path, `[{"codec":"h264"}]`)
		ids[i] = id
		if _, err := pool.Exec(ctx, `
			UPDATE media_files
			SET subtitle_tracks = $2::jsonb, probe_updated_at = CASE WHEN $3 THEN now() + interval '1 day' ELSE probe_updated_at END
			WHERE id = $1`, id, tc.stored, tc.recent); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO matroska_track_backfill_checks (media_file_id, matcher_version, file_size, file_modified_at, probe_md5)
			SELECT id, 2, file_size, file_modified_at, `+matroskaTrackProbeMD5+` FROM media_files WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		if tc.queued {
			if _, err := pool.Exec(ctx, `
				INSERT INTO download_artifacts (id, media_file_id, format, params_hash, track_recipe_version, status)
				VALUES ($1, $2, 'mkv', 'x', '1', 'tracks_v1_queued')`, fmt.Sprintf("sdh-%d", id), id); err != nil {
				t.Fatal(err)
			}
		}
		tracks := []matroska.TrackEntry{{Type: matroska.TrackTypeVideo, CodecID: "V_MPEG4/ISO/AVC"}, {Type: matroska.TrackTypeAudio, CodecID: "A_EAC3"}}
		for _, e := range tc.entries {
			tracks = append(tracks, matroska.TrackEntry{Type: matroska.TrackTypeSubtitle, CodecID: e.codecID, HearingImpaired: e.sdh})
		}
		var entries []byte
		for n, track := range tracks {
			b := matroska.AppendUint(nil, matroska.IDTrackNumber, uint64(n+1))
			b = matroska.AppendUint(b, matroska.IDTrackType, track.Type)
			b = matroska.AppendString(b, matroska.IDCodecID, track.CodecID)
			if track.HearingImpaired {
				b = matroska.AppendUint(b, matroska.IDFlagHearingImpaired, 1)
			}
			entries = matroska.AppendElement(entries, matroska.IDTrackEntry, b)
		}
		mkv := matroska.AppendElement(nil, matroska.IDEBML, matroska.AppendString(nil, matroska.IDDocType, "matroska"))
		mkv = matroska.AppendElement(mkv, matroska.IDSegment, matroska.AppendElement(nil, matroska.IDTracks, entries))
		// The stored row expects the size and mtime the helper gave the file.
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(mkv, make([]byte, int(info.Size())-len(mkv))...), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
	}

	backfiller := NewMatroskaTrackBackfiller(NewFileRepository(pool))
	if _, err := backfiller.Run(ctx, nil); err != nil {
		t.Fatal(err)
	}

	since, err := backfiller.hearingImpairedProbedSince(ctx)
	if err != nil {
		t.Fatal(err)
	}
	again, _, _, err := backfiller.loadCandidates(ctx, ids[0]-1, since)
	if err != nil {
		t.Fatal(err)
	}
	left := map[int]bool{}
	for _, c := range again {
		left[c.id] = true
	}
	for i, tc := range cases {
		var raw []byte
		if err := pool.QueryRow(ctx, `SELECT subtitle_tracks FROM media_files WHERE id = $1`, ids[i]).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var tracks []models.SubtitleTrack
		if err := json.Unmarshal(raw, &tracks); err != nil {
			t.Fatal(err)
		}
		for j, want := range tc.want {
			if tracks[j].ContainerTrackID == "" {
				t.Errorf("%s: track %d has no track number", tc.name, j)
			}
			if tracks[j].HearingImpaired != want {
				t.Errorf("%s: track %d hearing_impaired = %t, want %t", tc.name, j, tracks[j].HearingImpaired, want)
			}
		}
		if left[ids[i]] != tc.held {
			t.Errorf("%s: read again on the next pass = %t, want %t", tc.name, left[ids[i]], tc.held)
		}
	}
}

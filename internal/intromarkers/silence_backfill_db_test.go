package intromarkers

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/markers"
)

type coldOpenExtractor struct{ benchExtractor }

func (coldOpenExtractor) Extract(_ context.Context, c Candidate) (Fingerprint, bool, error) {
	start := int(c.Chapters[0].EndSeconds) - 21
	points := pointsSharing(1500, uint64(c.EpisodeNumber-1), randomPoints(171, 7453, 1), start*8)
	fp := cachedFingerprint(c, DefaultConfig("ffmpeg"), points)
	fp.FingerprintFormat = chromaprintSilenceFormat
	return *fp, true, nil
}

// The comparison runs before backfill. One chapter predates refinement, one
// fails its first attempt, and one has no better end. Moving their starts
// must neither lose the first two refinements nor repeat the third.
func TestColdOpenSilenceBackfillPostgres(t *testing.T) {
	f := newSeasonCheckFixture(t)
	f.exec(t, `DELETE FROM media_files WHERE media_folder_id = $1 AND season_number <> 1`, f.folderID)
	f.exec(t, `INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number)
		VALUES ($1 || '1e3', $1 || 'series', $1 || '1', 1, 3)`, f.prefix)
	f.exec(t, addSeasonCheckFiles+` AND season_number = 1 AND episode_number = 3`, f.prefix, f.folderID, "")
	var ids [3]int
	cuts := []int{133, 65, 151}
	for i, end := range cuts {
		err := f.pool.QueryRow(t.Context(), `UPDATE media_files SET chapters = jsonb_build_array(
			jsonb_build_object('title','Intro','start_seconds',0,'end_seconds',$3::int),
			jsonb_build_object('title','Part 1','start_seconds',$3::int,'end_seconds',1500))
			WHERE media_folder_id = $1 AND episode_number = $2 RETURNING id`, f.folderID, i+1, end).Scan(&ids[i])
		if err != nil {
			t.Fatal(err)
		}
	}
	f.exec(t, `UPDATE media_files SET intro_start = 0, intro_end = 133, intro_markers_source = 'scanner',
		intro_markers_algorithm = 'chapter:v1', intro_markers_confidence = 0.95 WHERE id = $1`, ids[0])
	refiner := &fakeBoundaryRefiner{
		errors: map[int]error{ids[1]: errors.New("temporarily unreadable")},
		segments: map[int]Segment{
			ids[0]: {End: 135, Algorithm: ChapterSilenceAlgorithm, Confidence: 0.98},
			ids[1]: {End: 67, Algorithm: ChapterSilenceAlgorithm, Confidence: 0.98},
		},
	}
	f.analyzer.extractor = coldOpenExtractor{}
	f.analyzer.refiner = refiner
	f.analyzer.node = "one"
	var starts [3]float64
	for pass, wantBackfill := range []int{1, 0, 1, 0} {
		if pass == 2 {
			delete(refiner.errors, ids[1])
			f.exec(t, `UPDATE intro_silence_refinement_attempts SET retry_after = NOW() - interval '1 second'
				WHERE media_file_id = $1`, ids[1])
		}
		_, summary := f.run(t, EpisodeMarkerKinds{Intro: true})
		if len(summary.Errors) > 0 {
			t.Fatal(summary.Errors)
		}
		if summary.SilenceBackfillConsidered != wantBackfill {
			t.Errorf("scan %d considered %d files for backfill, want %d", pass, summary.SilenceBackfillConsidered, wantBackfill)
		}
		for i, id := range ids {
			var start, end float64
			var algorithm string
			if err := f.pool.QueryRow(t.Context(), `SELECT intro_start, intro_end, intro_markers_algorithm
				FROM media_files WHERE id = $1`, id).Scan(&start, &end, &algorithm); err != nil {
				t.Fatal(err)
			}
			if pass == 0 {
				starts[i] = start
			}
			wantEnd, wantAlgorithm := float64(cuts[i]), markers.ChromaprintColdOpenAlgorithm
			if i == 0 || (i == 1 && pass >= 2) {
				wantEnd += 2
				wantAlgorithm = markers.ChromaprintColdOpenSilenceAlgorithm
			}
			if math.Abs(start-float64(cuts[i]-21)) > 0.6 || start != starts[i] || end != wantEnd || algorithm != wantAlgorithm {
				t.Errorf("scan %d episode %d: %.3f–%.3f %s, want stable title start and end %.3f %s", pass, i+1, start, end, algorithm, wantEnd, wantAlgorithm)
			}
		}
	}
}

// seedSilenceBackfillFixture creates an intro-enabled series library with three
// episode files carrying a scanner chapter:v1 intro marker.
func seedSilenceBackfillFixture(t *testing.T, pool *pgxpool.Pool) []int {
	t.Helper()
	ctx := t.Context()
	prefix := fmt.Sprintf("silence-backfill-%d-", time.Now().UnixNano())
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled, intro_detection_enabled) VALUES ('series', $1, true, true) RETURNING id`, prefix).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	seriesID := prefix + "series"
	seasonID := prefix + "season"
	t.Cleanup(func() {
		cleanup := context.Background()
		for _, stmt := range []string{
			`DELETE FROM media_files WHERE media_folder_id = $1`,
			`DELETE FROM media_folders WHERE id = $1`,
		} {
			if _, err := pool.Exec(cleanup, stmt, folderID); err != nil {
				t.Errorf("clean silence backfill fixture: %v", err)
			}
		}
		if _, err := pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = $1`, seriesID); err != nil {
			t.Errorf("clean silence backfill fixture: %v", err)
		}
	})
	exec(`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'series', 'Silence backfill')`, seriesID)
	exec(`INSERT INTO seasons (content_id, series_id, season_number) VALUES ($1, $2, 1)`, seasonID, seriesID)

	chapters := `[{"index":0,"title":"Opening","start_seconds":60,"end_seconds":120},{"index":1,"title":"Part 1","start_seconds":120,"end_seconds":1400}]`
	fileIDs := make([]int, 0, 3)
	for episode := 1; episode <= 3; episode++ {
		episodeID := fmt.Sprintf("%sepisode-%d", prefix, episode)
		exec(`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number) VALUES ($1, $2, $3, 1, $4)`, episodeID, seriesID, seasonID, episode)
		// media_files.id is bigint; the last file sits past the int32 range so the
		// attempts table has to hold it.
		id := any(nil)
		if episode == 3 {
			id = int64(math.MaxInt32) + time.Now().UnixNano()%1_000_000_000 + 1
		}
		var fileID int
		if err := pool.QueryRow(ctx, `
			INSERT INTO media_files (
			    id, media_folder_id, file_path, episode_id, season_number, episode_number,
			    file_hash, file_size, duration, chapters,
			    intro_start, intro_end, intro_markers_source, intro_markers_confidence,
			    intro_markers_algorithm, intro_markers_detected_at
			) VALUES (COALESCE($7::bigint, nextval(pg_get_serial_sequence('media_files', 'id'))),
			        $1, $2, $3, 1, $4, $5, 1000000, 1500, $6::jsonb,
			        60, 120, 'scanner', 0.95, 'chapter:v1', '2026-08-08T03:30:00Z')
			RETURNING id`,
			folderID, fmt.Sprintf("/%s/e%d.mkv", prefix, episode), episodeID, episode,
			fmt.Sprintf("%shash-%d", prefix, episode), chapters, id,
		).Scan(&fileID); err != nil {
			t.Fatal(err)
		}
		fileIDs = append(fileIDs, fileID)
	}
	return fileIDs
}

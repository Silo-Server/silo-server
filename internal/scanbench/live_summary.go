package scanbench

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

type liveCount struct {
	dest *int
	sql  string
}

func readLiveCounts(ctx context.Context, db liveSQL, counts []liveCount) error {
	for _, c := range counts {
		n, err := querySingleInt(ctx, db, c.sql)
		if err != nil {
			return err
		}
		*c.dest = n
	}
	return nil
}

func collectLiveScanSummary(ctx context.Context, db liveSQL) (LiveScanSummary, error) {
	var s LiveScanSummary
	err := readLiveCounts(ctx, db, []liveCount{
		{&s.ScanRunsCompleted, `SELECT count(*) FROM scan_runs WHERE status = 'completed'`},
		{&s.ScanRunsFailed, `SELECT count(*) FROM scan_runs WHERE status = 'failed'`},
		{&s.MediaFiles, `SELECT count(*) FROM media_files WHERE missing_since IS NULL`},
		{&s.MoviesMatched, `SELECT count(*) FROM media_items WHERE type = 'movie' AND status = 'matched'`},
		{&s.MoviesUnmatched, `SELECT count(*) FROM media_items WHERE type = 'movie' AND status <> 'matched'`},
		{&s.SeriesMatched, `SELECT count(*) FROM media_items WHERE type = 'series' AND status = 'matched'`},
		{&s.SeriesUnmatched, `SELECT count(*) FROM media_items WHERE type = 'series' AND status <> 'matched'`},
		{&s.EpisodesTotal, `SELECT count(*) FROM episodes`},
		{&s.EpisodesOwned, `SELECT count(DISTINCT episode_id) FROM episode_libraries`},
		{&s.EpFilesTotal, `SELECT count(*) FROM media_files WHERE missing_since IS NULL AND base_type = 'series'`},
		{&s.EpFilesLinked, `SELECT count(*) FROM media_files WHERE missing_since IS NULL AND base_type = 'series' AND episode_id IS NOT NULL`},
	})
	if err != nil {
		return LiveScanSummary{}, err
	}
	s.EpisodesUnowned = max(0, s.EpisodesTotal-s.EpisodesOwned)
	return s, nil
}

func collectLiveArtworkSummary(ctx context.Context, db liveSQL, configDir string) (LiveArtworkSummary, error) {
	var a LiveArtworkSummary
	err := readLiveCounts(ctx, db, []liveCount{
		{&a.NonPersonSucceeded, `SELECT count(*) FROM metadata_image_cache_jobs WHERE target_type <> 'person' AND status = 'succeeded'`},
		{&a.NonPersonFailed, `SELECT count(*) FROM metadata_image_cache_jobs WHERE target_type <> 'person' AND status = 'failed'`},
		{&a.NonPersonRemaining, `SELECT count(*) FROM metadata_image_cache_jobs WHERE target_type <> 'person' AND status IN ('queued','running')`},
		{&a.PersonSucceeded, `SELECT count(*) FROM metadata_image_cache_jobs WHERE target_type = 'person' AND status = 'succeeded'`},
		{&a.PersonQueued, `SELECT count(*) FROM metadata_image_cache_jobs WHERE target_type = 'person' AND status IN ('queued','running')`},
	})
	if err != nil {
		return LiveArtworkSummary{}, err
	}
	lines, err := db.queryLines(ctx, `SELECT target_type || ':' || image_type, count(*) FROM metadata_image_cache_jobs WHERE status = 'succeeded' GROUP BY 1 ORDER BY 2 DESC`)
	if err != nil {
		return LiveArtworkSummary{}, err
	}
	if len(lines) > 0 {
		a.ByTargetImage = make(map[string]int, len(lines))
		for _, line := range lines {
			k, v, ok := strings.Cut(line, "\t")
			n, err := strconv.Atoi(v)
			if !ok || err != nil {
				return LiveArtworkSummary{}, errors.New("invalid artwork count by type")
			}
			a.ByTargetImage[k] = n
		}
	}
	if configDir != "" {
		a.ArtworkDiskMiB = round1(dirSizeMiB(filepath.Join(configDir, "silo", "artwork")))
	}
	return a, nil
}

type peopleCounts struct {
	total               int
	attempted           int
	answered            int
	deferredNullOutcome int
	observedAt          time.Time
}

// Read all four counters and their timestamp in the same Postgres snapshot.
// Resource sampling and network latency do not define the throughput window.
func queryPeopleCounts(ctx context.Context, db liveSQL) (peopleCounts, error) {
	lines, err := db.queryLines(ctx, fmt.Sprintf(`
		SELECT count(*), count(metadata_refresh_attempted_at),
		       count(*) FILTER (WHERE metadata_refresh_outcome = 'answered'),
		       count(*) FILTER (WHERE `+peopleHasExternalIDSQL+`
		           AND metadata_refresh_attempted_at IS NOT NULL
		           AND metadata_refresh_outcome IS NULL
		           AND metadata_refresh_due_at IS NULL
		           AND metadata_refresh_attempted_at > NOW() - make_interval(secs => %d)),
		       (extract(epoch FROM statement_timestamp()) * 1000000)::bigint
		FROM people`, int(catalog.PersonRefreshRetryAfter.Seconds())))
	if err != nil {
		return peopleCounts{}, err
	}
	if len(lines) != 1 {
		return peopleCounts{}, fmt.Errorf("expected one people count row, got %d", len(lines))
	}
	var c peopleCounts
	var micros int64
	if _, err := fmt.Sscan(lines[0], &c.total, &c.attempted, &c.answered, &c.deferredNullOutcome, &micros); err != nil {
		return peopleCounts{}, fmt.Errorf("invalid people counts: %w", err)
	}
	c.observedAt = time.UnixMicro(micros)
	return c, nil
}

type noopScanCounts struct {
	completed, failed, canceled, active int
}

// The scan API returns only the library ID. Compare each selected
// library's full scan outcomes with its counts before submission.
func readNoopScanCounts(ctx context.Context, db liveSQL, ids []string) (map[string]noopScanCounts, error) {
	out := make(map[string]noopScanCounts, len(ids))
	for batch := range slices.Chunk(ids, 128) {
		lines, err := db.queryLines(ctx, `SELECT media_folder_id,
		    count(*) FILTER (WHERE status = 'completed'),
		    count(*) FILTER (WHERE status = 'failed'),
		    count(*) FILTER (WHERE status = 'cancelled'),
		    count(*) FILTER (WHERE status IN ('accepted','running'))
		    FROM scan_runs WHERE mode = 'library' AND media_folder_id IN (`+strings.Join(batch, ",")+`)
		    GROUP BY media_folder_id`)
		if err != nil {
			return nil, err
		}
		for _, line := range lines {
			var id string
			var c noopScanCounts
			if _, err := fmt.Sscan(line, &id, &c.completed, &c.failed, &c.canceled, &c.active); err != nil {
				return nil, fmt.Errorf("invalid rescan counts: %w", err)
			}
			out[id] = c
		}
	}
	return out, nil
}

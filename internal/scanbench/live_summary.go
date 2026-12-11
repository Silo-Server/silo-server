package scanbench

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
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
	if s.ScanRunsFailed > 0 {
		s.ScanErrors, err = db.queryLines(ctx, `SELECT left(error_message, 300) FROM scan_runs WHERE status = 'failed'`)
		if err != nil {
			return LiveScanSummary{}, err
		}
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
}

func queryPeopleCounts(ctx context.Context, db liveSQL) (peopleCounts, error) {
	var c peopleCounts
	err := readLiveCounts(ctx, db, []liveCount{
		{&c.total, `SELECT count(*) FROM people`},
		{&c.attempted, `SELECT count(*) FROM people WHERE metadata_refresh_attempted_at IS NOT NULL`},
		{&c.answered, `SELECT count(*) FROM people WHERE metadata_refresh_outcome = 'answered'`},
		{&c.deferredNullOutcome, peopleDeferredNullOutcomeSQL()},
	})
	if err != nil {
		return peopleCounts{}, err
	}
	return c, nil
}

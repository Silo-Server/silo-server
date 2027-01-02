package intromarkers

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/mediaartifact"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

const movieTailAwaitingPlacement = "awaiting_movie_credits_placement"

// withdrawMovieChapterCredits leaves any cached tail available for placement.
// The withdrawal and the pending flag commit together, so interruption
// before the fallback writes cannot leave the movie settled without credits.
func (r *Repository) withdrawMovieChapterCredits(ctx context.Context, withdrawal MarkerWithdrawal) (bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin movie chapter credits withdrawal: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	withdrawn, err := scanner.WithdrawScannerMarkerTx(ctx, tx, withdrawal.FileID, kindCredits.String(),
		withdrawal.Algorithm, withdrawal.ExpectedFile)
	if err != nil || !withdrawn {
		return false, err
	}
	key := movieCreditsTailKey()
	if _, err := tx.Exec(ctx, `
		UPDATE media_intro_fingerprints SET detail = $1
		WHERE media_file_id = $2::bigint AND algorithm_version = $3 AND config_hash = $4
		  AND kind = $5 AND status = $6
	`, movieTailAwaitingPlacement, withdrawal.FileID, key.AlgorithmVersion, key.ConfigHash, key.Kind, mediaartifact.StatusComplete); err != nil {
		return false, fmt.Errorf("mark cached movie credits unsettled: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit movie chapter credits withdrawal: %w", err)
	}
	return true, nil
}

// movieCandidateSelectFrom and movieCandidateWhere select movie files local
// credits detection covers: the feature files of movies (no episodes, no
// extras, no multi-part films) of at least movieCreditsMinimumDurationSeconds
// in enabled movie and mixed libraries with marker detection on. Movies have
// no episode or season, so both are empty.
const movieCandidateSelectFrom = movieCandidateSelect + movieCandidateFrom

const movieCandidateSelect = `
	SELECT mf.id,
	       '',
	       '',` + candidateFileColumns

const movieCandidateFrom = `
	FROM media_files mf
	JOIN media_folders folders ON folders.id = mf.media_folder_id
	JOIN media_items mi ON mi.content_id = mf.content_id`

const movieCandidateWhere = `
	WHERE mi.type = 'movie'
	  AND mf.episode_id IS NULL
	  AND COALESCE(mf.extra_id, '') = ''
	  AND folders.enabled = true
	  AND folders.intro_detection_enabled = true
	  AND folders.type IN ('movies', 'mixed')
	  AND mf.missing_since IS NULL
	  AND COALESCE(mf.duration, 0) >= $1
	  AND COALESCE(mf.presentation_part_total, 1) <= 1`

// movieCandidateCursor is the position of a file in ListMovieCandidates'
// order: whether its movie tail is a failure being retried, when the file
// was created, and its ID.
type movieCandidateCursor struct {
	retried   bool
	createdAt time.Time
	fileID    int
}

type movieCandidatePage struct {
	candidates []Candidate
	// before holds the last raw position before each candidate. Checkpoint
	// here if the budget runs out before that candidate finishes.
	before []*movieCandidateCursor
	last   *movieCandidateCursor
	more   bool
}

func (r *Repository) LoadMovieCandidateCursor(ctx context.Context) (*movieCandidateCursor, error) {
	var cursor movieCandidateCursor
	err := r.pool.QueryRow(ctx, `
		SELECT retried, file_created_at, file_id FROM movie_marker_scan_cursor WHERE singleton
	`).Scan(&cursor.retried, &cursor.createdAt, &cursor.fileID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("loading movie credits cursor: %w", err)
	}
	return &cursor, nil
}

func (r *Repository) SaveMovieCandidateCursor(ctx context.Context, cursor *movieCandidateCursor) error {
	var err error
	if cursor == nil {
		_, err = r.pool.Exec(ctx, `DELETE FROM movie_marker_scan_cursor WHERE singleton`)
	} else {
		_, err = r.pool.Exec(ctx, `
			INSERT INTO movie_marker_scan_cursor (singleton, retried, file_created_at, file_id)
			VALUES (true, $1, $2, $3)
			ON CONFLICT (singleton) DO UPDATE SET retried = EXCLUDED.retried,
			    file_created_at = EXCLUDED.file_created_at, file_id = EXCLUDED.file_id
		`, cursor.retried, cursor.createdAt, cursor.fileID)
	}
	if err != nil {
		return fmt.Errorf("saving movie credits cursor: %w", err)
	}
	return nil
}

// ListMovieCandidates returns up to limit of the movie files the nightly
// run should analyze for credits, newest first, with failures being retried
// last. Every page checks at most limit raw rows. Its last raw position can
// belong to a rejected chapter hint.
//
// A file whose credits came from a higher-priority source is left out. A
// movie tail for the current file suppresses tail analysis when it is
// complete or unusable, or failed on this server and still backing off. A sampled
// tail is stored only once the credits placed from it are written, so a
// complete tail means its credits were settled; admin refresh or playback
// analyze it again on request. A complete tail settles the movie only for
// the invalidation time it was stored with: a later invalidation cleared the
// credits placed from it, so the movie is listed until a run stores the tail
// again. An unusable row an earlier build stored from
// probe metadata does not count: that verdict is now decided on every
// analysis, so a probe repair brings the file back. Such files, and movies
// that get credits from a chapter, are listed on every run, but their
// analysis reads no artifact and runs no ffmpeg. So is a movie whose stored
// credits came from a chapter, even with its tail stored, so analysis can
// withdraw them once its chapters no longer produce them. A movie whose tail
// is skipped can still be listed when its chapters produce credits. That check
// uses probe metadata alone.
//
// The artifact lookup is a LEFT JOIN, a primary-key probe per file, like the
// silence backfill's.
func (r *Repository) ListMovieCandidates(ctx context.Context, node string, after *movieCandidateCursor, limit int) (movieCandidatePage, error) {
	key := movieCreditsTailKey()
	args := []any{
		movieCreditsMinimumDurationSeconds,
		key.AlgorithmVersion,
		key.ConfigHash,
		key.Kind,
		models.MarkerSourceScanner,
		mediaartifact.StatusComplete,
		mediaartifact.StatusUnusable,
		mediaartifact.StatusFailed,
		node,
		tailDetailNoVideo,
		tailDetailUnsupportedCodec,
		limit,
		CreditsChapterAlgorithm,
		models.MarkerSourceManual,
		movieCreditsTailSeconds,
		movieCreditsTailFraction,
		movieTailAwaitingPlacement,
		after != nil && after.retried,
	}
	// Seek by creation time and ID within each part of the sweep so
	// PostgreSQL can read the ordered file index. Retries fill only the
	// remainder of a page once the regular files are exhausted.
	regularSeek, retrySeek := "", ""
	if after != nil {
		const seek = ` AND (created_at, id) < ($19, $20)`
		if after.retried {
			retrySeek = seek
		} else {
			regularSeek = seek
		}
		args = append(args, after.createdAt, after.fileID)
	}
	// The JSON path is only a prefilter for titles the Go detector can
	// recognize. It lets PostgreSQL skip sending unrelated chapter metadata
	// while leaving normalization, adjacency, and placement to the detector.
	// Accept any punctuation after ED here so the hint includes the Unicode
	// dashes normalized by normalizeChapterTitle.
	// A manual clear has a per-kind source. With no credits bounds the shared
	// source may describe an intro, so it is not used to identify clears.
	rows, err := r.pool.Query(ctx, `
		WITH eligible AS NOT MATERIALIZED (
		SELECT mf.id, mf.created_at, mf.chapters, mf.duration,
		       art.status AS tail_status, eligibility.chapter_only`+movieCandidateFrom+`
		LEFT JOIN media_intro_fingerprints art
		       ON art.media_file_id = mf.id
		      AND art.algorithm_version = $2
		      AND art.config_hash = $3
		      AND art.kind = $4
		CROSS JOIN LATERAL (
		    SELECT COALESCE(NULLIF(BTRIM(mf.credits_markers_source), ''), BTRIM(mf.markers_source), '') AS source,
		           COALESCE(mf.credits_markers_algorithm, '') <> $13 AND COALESCE(
		           art.file_hash = COALESCE(mf.file_hash, '')
		           AND art.file_size = COALESCE(mf.file_size, 0)
		           AND art.duration_seconds = COALESCE(mf.duration, 0)
		           AND ((art.status = $6
		                 AND art.detail IS DISTINCT FROM $17
		                 AND art.markers_invalidated_at IS NOT DISTINCT FROM mf.markers_invalidated_at)
		                OR (art.status = $7 AND COALESCE(art.detail, '') NOT IN ($10, $11))
		                OR (art.status = $8 AND art.retry_after > NOW() AND art.recorded_by = $9)),
		           false) AS chapter_only
		) eligibility`+movieCandidateWhere+`
		  AND (mf.credits_start IS NULL OR mf.credits_end IS NULL OR eligibility.source = $5)
		  AND (NOT eligibility.chapter_only
		       OR (mf.chapters IS NOT NULL AND BTRIM(mf.credits_markers_source) IS DISTINCT FROM $14))
		), regular_page AS MATERIALIZED (
		    SELECT * FROM eligible WHERE NOT $18::boolean AND tail_status IS DISTINCT FROM $8`+regularSeek+`
		    ORDER BY created_at DESC, id DESC
		    LIMIT $12
		), movie_page AS MATERIALIZED (
		    SELECT false AS retried, * FROM regular_page
		    UNION ALL
		    SELECT true AS retried, * FROM (
		        SELECT * FROM eligible WHERE tail_status = $8`+retrySeek+`
		        ORDER BY created_at DESC, id DESC
		        LIMIT ($12 - (SELECT count(*) FROM regular_page))
		    ) retry_page
		)`+movieCandidateSelect+`,
	       movie_page.retried, movie_page.created_at, movie_page.id, movie_page.chapter_only
		FROM movie_page
		LEFT JOIN media_files mf ON mf.id = movie_page.id
		  AND CASE WHEN movie_page.chapter_only THEN
		      jsonb_path_exists(
		          movie_page.chapters,
		          '$[*] ? (@.start_seconds >= $window &&
		              (@.title like_regex "credit|outro|end[[:space:]]+title" flag "i" ||
		               @.title like_regex "ED([0-9]|[^[:alnum:]]|$)"))',
		          jsonb_build_object('window', movie_page.duration -
		              LEAST($15::double precision, movie_page.duration * $16::double precision))
		      )
		      ELSE true END
		ORDER BY movie_page.retried, movie_page.created_at DESC, movie_page.id DESC`,
		args...,
	)
	if err != nil {
		return movieCandidatePage{}, fmt.Errorf("listing movie credits candidates: %w", err)
	}
	return scanMovieCandidatePage(rows, after, limit)
}

func scanMovieCandidatePage(rows pgx.Rows, after *movieCandidateCursor, limit int) (movieCandidatePage, error) {
	defer rows.Close()
	var row candidateRow
	var last movieCandidateCursor
	var chapterOnly bool
	candidateDestinations := row.destinations()
	cursorColumns := []any{&last.retried, &last.createdAt, &last.fileID, &chapterOnly}
	destinations := append(candidateDestinations, cursorColumns...)
	// The left join returns the raw cursor even when SQL rejects the title.
	cursorDestinations := append(make([]any, len(candidateDestinations), len(destinations)), cursorColumns...)
	page := movieCandidatePage{last: after}
	count := 0
	for rows.Next() {
		count++
		before := page.last
		if rows.RawValues()[0] == nil {
			if err := rows.Scan(cursorDestinations...); err != nil {
				return movieCandidatePage{}, fmt.Errorf("scanning movie credits cursor: %w", err)
			}
			page.last = new(last)
			continue
		}
		row.candidate = Candidate{}
		if err := rows.Scan(destinations...); err != nil {
			return movieCandidatePage{}, fmt.Errorf("scanning movie credits candidate: %w", err)
		}
		page.last = new(last)
		if err := row.decode(); err != nil {
			return movieCandidatePage{}, err
		}
		if chapterOnly {
			// analyzeMovie sees these same chapters and takes its chapter
			// branch. A rejected hint must never enter the tail path.
			if _, ok := DetectChapterCredits(row.candidate.Chapters, row.candidate.DurationSeconds, true); !ok {
				continue
			}
		}
		page.candidates = append(page.candidates, row.candidate)
		page.before = append(page.before, before)
	}
	if err := rows.Err(); err != nil {
		return movieCandidatePage{}, fmt.Errorf("iterating movie credits candidates: %w", err)
	}
	page.more = count != 0 && count == limit
	return page, nil
}

// ListMovieCandidatesForItem returns the movie files of a movie item that
// local credits detection covers, whatever their stored analysis.
func (r *Repository) ListMovieCandidatesForItem(ctx context.Context, contentID string) ([]Candidate, error) {
	rows, err := r.pool.Query(ctx, movieCandidateSelectFrom+movieCandidateWhere+`
		  AND mf.content_id = $2
		ORDER BY mf.id`, movieCreditsMinimumDurationSeconds, contentID)
	if err != nil {
		return nil, fmt.Errorf("listing movie credits candidates for item %s: %w", contentID, err)
	}
	return scanCandidates(rows)
}

// ListMovieCandidatesForFile returns the file as a movie credits candidate,
// or none when local credits detection does not cover it.
func (r *Repository) ListMovieCandidatesForFile(ctx context.Context, fileID int) ([]Candidate, error) {
	rows, err := r.pool.Query(ctx, movieCandidateSelectFrom+movieCandidateWhere+`
		  AND mf.id = $2`, movieCreditsMinimumDurationSeconds, fileID)
	if err != nil {
		return nil, fmt.Errorf("listing movie credits candidates for file %d: %w", fileID, err)
	}
	return scanCandidates(rows)
}

package metadata

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/pathscope"
)

// SeriesRootMatchQueueRepository queues series for matching, one row per
// observed root folder.
type SeriesRootMatchQueueRepository struct {
	matchQueue
}

func NewSeriesRootMatchQueueRepository(pool *pgxpool.Pool) *SeriesRootMatchQueueRepository {
	return &SeriesRootMatchQueueRepository{matchQueue{pool: pool, table: "series_root_match_queue", revision: seriesMatcherRevision}}
}

// seriesRootFileEligibleSQL is what a file must satisfy to keep its root in the
// queue. Queries embedding it must alias media_files as mf, media_folders as
// folders, and media_items as mi. Files of an item an admin ignored are left
// out, so their roots leave the queue and are never claimed, even for a
// requested rerun.
const seriesRootFileEligibleSQL = `folders.enabled = true
	  AND (
		lower(trim(folders.type)) IN ('series', 'tv', 'show', 'tvshows') OR
		(lower(trim(folders.type)) = 'mixed' AND lower(trim(mf.base_type)) = 'series')
	  )
	  AND mf.missing_since IS NULL AND mf.extra_id IS NULL
	  AND mf.observed_root_path <> ''
	  AND mi.match_ignored_at IS NULL`

// seriesRootClaimableSQL holds for a row (q) with a file still to match, or
// with any eligible file when a rerun was requested.
const seriesRootClaimableSQL = `EXISTS (
			SELECT 1
			FROM media_files mf
			JOIN media_folders folders ON folders.id = mf.media_folder_id
			LEFT JOIN media_items mi ON mi.content_id = mf.content_id
			WHERE mf.media_folder_id = q.media_folder_id
			  AND mf.observed_root_path = q.observed_root_path
			  AND ` + seriesRootFileEligibleSQL + `
			  AND (q.rerun_requested OR q.lease_forced_rerun OR ` + matchQueueFileNeedsMatchSQL + `)
		  )`

// seriesRootQueueDue is movieQueueDue for the series root queue.
const seriesRootQueueDue = `
			FROM series_root_match_queue q
			CROSS JOIN LATERAL (SELECT 1 WHERE ` + seriesRootClaimableSQL + ` OFFSET 0) eligible
			WHERE q.state = 'pending'
			  AND q.available_at <= NOW()`

const seriesRootQueueClaimOrder = `
			ORDER BY q.available_at ASC, q.last_attempted_at ASC NULLS FIRST, q.media_folder_id ASC, q.observed_root_path ASC`

// A season scan covers its parent show through the files in that season.
// Use the same scope when making the first attempt due and when claiming it.
const seriesRootInScopeSQL = `(
	q.observed_root_path = $2 OR q.observed_root_path LIKE $3 ESCAPE '\' OR
	EXISTS (
		SELECT 1
		FROM media_files mf
		WHERE mf.media_folder_id = q.media_folder_id
		  AND mf.observed_root_path = q.observed_root_path
		  AND mf.missing_since IS NULL AND mf.extra_id IS NULL
		  AND (mf.file_path = $2 OR mf.file_path LIKE $3 ESCAPE '\')
	)
)`

// seriesRootQueueInputs selects what wake needs from the queued roots.
var seriesRootQueueInputs = `
			SELECT q.media_folder_id, q.observed_root_path,
				` + seriesMatchQueueInputFingerprintSQL("q.observed_root_path", "q.media_folder_id", "folders.metadata_language") + ` AS input_fingerprint
			FROM series_root_match_queue q
			JOIN media_folders folders ON folders.id = q.media_folder_id`

const seriesRootInputsKeySQL = `q.media_folder_id = inputs.media_folder_id AND q.observed_root_path = inputs.observed_root_path`

// EnqueueSeriesRoot queues the root for matching while any present file under
// it still needs a match, and drops its queue row otherwise.
func (r *SeriesRootMatchQueueRepository) EnqueueSeriesRoot(ctx context.Context, folderID int, observedRootPath string) error {
	if err := requireSeriesRoot(folderID, observedRootPath); err != nil {
		return err
	}
	args := []any{folderID, filepath.Clean(observedRootPath)}
	return r.syncRoots(ctx,
		queueFilter{`mf.media_folder_id = $1 AND mf.observed_root_path = $2`, args},
		queueFilter{`q.media_folder_id = $1 AND q.observed_root_path = $2`, args})
}

// SyncForFolder brings the queue in line with a whole library.
func (r *SeriesRootMatchQueueRepository) SyncForFolder(ctx context.Context, folderID int) error {
	if err := requirePositiveID("folder id", folderID); err != nil {
		return err
	}
	args := []any{folderID}
	return r.syncRoots(ctx, queueFilter{`mf.media_folder_id = $1`, args}, queueFilter{`q.media_folder_id = $1`, args})
}

// SyncInScope brings the queue in line with the roots of one directory.
//
// A root is in scope only through its files: every file sits at or under
// its observed_root_path (deriveObservedRootPath returns the file itself or
// an ancestor), so a scope that covers a root's path covers its files and a
// scope inside a root covers only that root's files. The file_path range
// keeps root discovery on idx_media_files_folder_file_path_pattern under a
// generic plan; no clause on observed_root_path is needed.
func (r *SeriesRootMatchQueueRepository) SyncInScope(ctx context.Context, folderID int, scopePath string) error {
	if err := requirePositiveID("folder id", folderID); err != nil {
		return err
	}
	if strings.TrimSpace(scopePath) == "" {
		return errors.New("scope path is required")
	}
	scopePath = filepath.Clean(scopePath)
	clauses, args := pathscope.RangeCoverageClauses("mf.file_path", []string{scopePath}, 2)
	return r.syncRoots(ctx,
		queueFilter{`mf.media_folder_id = $1 AND ` + clauses[0], append([]any{folderID}, args...)},
		queueFilter{`q.media_folder_id = $1 AND (
			EXISTS (
				SELECT 1
				FROM media_files touched
				WHERE touched.media_folder_id = q.media_folder_id
				  AND touched.observed_root_path = q.observed_root_path
				  AND (
					touched.file_path = $2 OR touched.file_path LIKE $3 ESCAPE '\' OR
					touched.observed_root_path = $2 OR touched.observed_root_path LIKE $3 ESCAPE '\'
				  )
			)
			OR NOT EXISTS (
				SELECT 1
				FROM media_files any_rows
				WHERE any_rows.media_folder_id = q.media_folder_id
				  AND any_rows.observed_root_path = q.observed_root_path
			)
		  )`, []any{folderID, scopePath, pathscope.PrefixLike(scopePath)}})
}

// syncRoots syncs the roots of the files (mf) matching files and the rows (q)
// matching rows. A new row waits out the quiet window, so a burst of file
// events makes one attempt.
func (r *SeriesRootMatchQueueRepository) syncRoots(ctx context.Context, files, rows queueFilter) error {
	return r.sync(ctx, queueFilter{`
		WITH eligible_roots AS (
			SELECT DISTINCT mf.media_folder_id, mf.observed_root_path, COALESCE(folders.metadata_language, '') AS metadata_language
			FROM media_files mf
			JOIN media_folders folders ON folders.id = mf.media_folder_id
			LEFT JOIN media_items mi ON mi.content_id = mf.content_id
			WHERE ` + files.sql + `
			  AND ` + seriesRootFileEligibleSQL + `
			  AND ` + matchQueueFileNeedsMatchSQL + `
		)
		INSERT INTO series_root_match_queue (media_folder_id, observed_root_path, input_fingerprint, matcher_revision, available_at, updated_at)
		SELECT roots.media_folder_id, roots.observed_root_path,
			` + seriesMatchQueueInputFingerprintSQL("roots.observed_root_path", "roots.media_folder_id", "roots.metadata_language") + `,
			` + strconv.Itoa(seriesMatcherRevision) + `, NOW() + '` + intervalLiteral(seriesRootQueueQuietWindow) + `'::interval, NOW()
		FROM eligible_roots roots` + r.upsertSQL("media_folder_id, observed_root_path", ""), files.args}, queueFilter{`
		DELETE FROM series_root_match_queue q
		WHERE ` + rows.sql + `
		  AND NOT ` + seriesRootClaimableSQL, rows.args})
}

func requireSeriesRoot(folderID int, observedRootPath string) error {
	if strings.TrimSpace(observedRootPath) == "" {
		return errors.New("observed root path is required")
	}
	return requirePositiveID("folder id", folderID)
}

// HasDue reports whether Claim could take a job.
func (r *SeriesRootMatchQueueRepository) HasDue(ctx context.Context) (bool, error) {
	return r.hasDue(ctx, seriesRootQueueDue)
}

func (r *SeriesRootMatchQueueRepository) Claim(ctx context.Context, limit int) ([]models.SeriesRootMatchJob, error) {
	return r.claim(ctx, limit, seriesRootQueueClaimOrder)
}

// seriesRootQueueInDirectory narrows a claim to a matchQueueDirectory.
const seriesRootQueueInDirectory = `
			  AND q.media_folder_id = $1
			  AND ` + seriesRootInScopeSQL + `
			  AND ($4::timestamptz IS NULL OR q.last_attempted_at IS NULL OR q.last_attempted_at < $4)`

// ClaimsByFolderAndPathPrefix returns the claim for one drain of the due roots
// in a directory.
func (r *SeriesRootMatchQueueRepository) ClaimsByFolderAndPathPrefix(ctx context.Context, folderID int, pathPrefix string, attemptBefore time.Time) matchQueueClaim[models.SeriesRootMatchJob] {
	dir := matchQueueDirectory[string]{folderID: folderID, path: pathPrefix, attemptBefore: attemptBefore}
	return matchQueueClaims(dir.keptList(ctx), matchQueueSource[string, models.SeriesRootMatchJob]{
		list: func(ctx context.Context) ([]string, error) {
			return dir.readDue(ctx, r.pool, `SELECT q.observed_root_path`+seriesRootQueueDue+seriesRootQueueInDirectory+seriesRootQueueClaimOrder)
		},
		lease: func(ctx context.Context, roots []string) ([]models.SeriesRootMatchJob, error) {
			args, err := dir.args()
			if err != nil {
				return nil, err
			}
			keys, arg := matchQueueKeys("q.observed_root_path", "text", roots)
			return r.claim(ctx, 1, seriesRootQueueInDirectory+keys, append(args, arg)...)
		},
		key: func(job models.SeriesRootMatchJob) string { return job.ObservedRootPath },
	})
}

// claim leases the next limit due roots of scope: further conditions on q and
// the order, whose placeholders are numbered from $1 to match scopeArgs.
func (r *SeriesRootMatchQueueRepository) claim(ctx context.Context, limit int, scope string, scopeArgs ...any) ([]models.SeriesRootMatchJob, error) {
	if limit <= 0 {
		limit = 500
	}
	leaseToken := uuid.NewString()
	n := len(scopeArgs)

	rows, err := r.pool.Query(ctx, `
		WITH candidates AS (
			SELECT q.media_folder_id, q.observed_root_path,
				(q.rerun_requested OR q.lease_forced_rerun) AS rerun_requested`+seriesRootQueueDue+scope+`
			LIMIT $`+strconv.Itoa(n+1)+`
			FOR UPDATE OF q SKIP LOCKED
		),
		updated AS (
			UPDATE series_root_match_queue q
			SET `+r.leaseSQL(n+2)+`
			FROM candidates c
			WHERE q.media_folder_id = c.media_folder_id
			  AND q.observed_root_path = c.observed_root_path
			RETURNING q.media_folder_id, q.observed_root_path, q.lease_token
		)
		SELECT
			u.media_folder_id,
			u.observed_root_path,
			COALESCE(loc.sample_file_path, ''),
			COALESCE(loc.observed_file_count, (
				SELECT COUNT(*)
				FROM media_files mf
				WHERE mf.media_folder_id = u.media_folder_id
				  AND mf.observed_root_path = u.observed_root_path
				  AND mf.missing_since IS NULL AND mf.extra_id IS NULL
			)),
			u.lease_token,
			c.rerun_requested
		FROM updated u
		JOIN candidates c
		  ON c.media_folder_id = u.media_folder_id
		 AND c.observed_root_path = u.observed_root_path
		LEFT JOIN observed_media_locations loc
		  ON loc.media_folder_id = u.media_folder_id
		 AND loc.observed_root_path = u.observed_root_path
		ORDER BY u.media_folder_id ASC, u.observed_root_path ASC
	`, append(scopeArgs, limit, leaseToken)...)
	if err != nil {
		return nil, fmt.Errorf("claiming series root queue rows: %w", err)
	}
	jobs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[models.SeriesRootMatchJob])
	if err != nil {
		return nil, r.releaseClaimAfterError(ctx, leaseToken, fmt.Errorf("reading claimed series root queue rows: %w", err))
	}
	return jobs, nil
}

// Release makes one unfinished job due again.
func (r *SeriesRootMatchQueueRepository) Release(ctx context.Context, folderID int, observedRootPath, leaseToken string) (int, error) {
	return r.releaseLease(ctx, leaseToken, ` AND media_folder_id = $2 AND observed_root_path = $3`, folderID, filepath.Clean(observedRootPath))
}

func (r *SeriesRootMatchQueueRepository) Delete(ctx context.Context, folderID int, observedRootPath, leaseToken string) error {
	if err := requireLeaseToken(leaseToken); err != nil {
		return err
	}
	_, err := r.exec(ctx, "completing a job in", `
		WITH rerun AS (
			UPDATE series_root_match_queue
			SET `+matchQueueHandBackSQL+`
			WHERE media_folder_id = $1 AND observed_root_path = $2 AND lease_token = $3 AND rerun_requested
		)
		DELETE FROM series_root_match_queue
		WHERE media_folder_id = $1 AND observed_root_path = $2 AND lease_token = $3 AND NOT rerun_requested
	`, folderID, filepath.Clean(observedRootPath), leaseToken)
	return err
}

// UpdateError is the movie queue's UpdateError for a root.
func (r *SeriesRootMatchQueueRepository) UpdateError(ctx context.Context, folderID int, observedRootPath, leaseToken, errText string) error {
	return r.UpdateFailure(ctx, folderID, observedRootPath, leaseToken, MatchFailure{Kind: MatchOutcomeProviderTransient, Message: errText})
}

func (r *SeriesRootMatchQueueRepository) UpdateFailure(ctx context.Context, folderID int, observedRootPath, leaseToken string, failure MatchFailure) error {
	args, err := matchFailureArgs(failure, seriesRootQueueRetryDelay, leaseToken, nil)
	if err != nil {
		return err
	}
	_, err = r.exec(ctx, "recording a failure in", `
		UPDATE series_root_match_queue
		SET `+matchQueueFailureSQL+`
		WHERE lease_token = $6 AND media_folder_id = $7 AND observed_root_path = $8
	`, append(args, folderID, filepath.Clean(observedRootPath))...)
	return err
}

// RetryNowByFolder explicitly wakes every queued root, including parked and
// future-backed-off work.
func (r *SeriesRootMatchQueueRepository) RetryNowByFolder(ctx context.Context, folderID int) (int, error) {
	if err := requirePositiveID("folder id", folderID); err != nil {
		return 0, err
	}
	return r.wake(ctx, seriesRootQueueInputs+` WHERE q.media_folder_id = $1`, `rerun_requested = true`, seriesRootInputsKeySQL, folderID)
}

// WakeForChangedInputs wakes the roots whose match could now come out
// differently.
func (r *SeriesRootMatchQueueRepository) WakeForChangedInputs(ctx context.Context) (int, error) {
	return r.wake(ctx, seriesRootQueueInputs, `rerun_requested = true`, seriesRootInputsKeySQL+` AND (`+r.inputsChangedSQL()+`)`)
}

// WakeRoot returns one root's parked or backed-off row to pending so the
// worker claims it again. Unlike RetryNowByFolder it requests no rerun, so
// files under the root that are already matched stay out of the attempt. A
// root without a queued row is left alone.
func (r *SeriesRootMatchQueueRepository) WakeRoot(ctx context.Context, folderID int, observedRootPath string) error {
	if err := requireSeriesRoot(folderID, observedRootPath); err != nil {
		return err
	}
	_, err := r.exec(ctx, "waking a root in", `
		UPDATE series_root_match_queue q
		SET `+matchQueueWakeSQL+`
		WHERE q.media_folder_id = $1 AND q.observed_root_path = $2
	`, folderID, filepath.Clean(observedRootPath))
	return err
}

// WakeInScope is WakeRoot for every root a scan of scopePath covers. It counts
// the next attempt as the first, so FlushQuietWindow still ends the quiet
// window that the scan's own enqueue starts. A row a worker holds runs again
// when that worker finishes, instead of going back into back-off.
func (r *SeriesRootMatchQueueRepository) WakeInScope(ctx context.Context, folderID int, scopePath string) error {
	if err := requirePositiveID("folder id", folderID); err != nil {
		return err
	}
	if strings.TrimSpace(scopePath) == "" {
		return errors.New("scope path is required")
	}
	scopePath = filepath.Clean(scopePath)
	_, err := r.exec(ctx, "waking the roots of a scope in", `
		UPDATE series_root_match_queue q
		SET `+matchQueueWakeSQL+`,
			attempt_count = 0,
			rerun_requested = q.rerun_requested OR q.lease_token <> ''
		WHERE q.media_folder_id = $1
		  AND `+seriesRootInScopeSQL+`
	`, folderID, scopePath, pathscope.PrefixLike(scopePath))
	return err
}

// FlushQuietWindow makes the first attempt at a root due now instead of when
// its quiet window ends. A scan that has finished listing its scope will queue
// no more files for these roots, so the wait that coalesces a burst of file
// events has no more to gain. Only rows never attempted and not leased move: a
// row backed off after a failure keeps its backoff. An empty pathPrefix flushes
// the whole folder. It returns the number of rows made due.
func (r *SeriesRootMatchQueueRepository) FlushQuietWindow(ctx context.Context, folderID int, pathPrefix string) (int, error) {
	if err := requirePositiveID("folder id", folderID); err != nil {
		return 0, err
	}
	scopeExact, scopeLike := "", ""
	if strings.TrimSpace(pathPrefix) != "" {
		scopeExact = filepath.Clean(pathPrefix)
		scopeLike = pathscope.PrefixLike(scopeExact)
	}
	return r.exec(ctx, "ending the quiet window in", `
		UPDATE series_root_match_queue q
		SET available_at = LEAST(q.available_at, NOW()),
			updated_at = NOW()
		WHERE q.media_folder_id = $1
		  AND q.state = 'pending'
		  AND q.attempt_count = 0
		  AND q.lease_token = ''
		  AND q.available_at > NOW()
		  AND ($2 = '' OR `+seriesRootInScopeSQL+`)
	`, folderID, scopeExact, scopeLike)
}

func (r *SeriesRootMatchQueueRepository) ListByFolder(ctx context.Context, folderID, limit, offset int) ([]models.SeriesRootMatchQueueEntry, int, error) {
	return listMatchQueue[models.SeriesRootMatchQueueEntry](ctx, r.matchQueue, folderID, limit, offset, `
			q.media_folder_id, q.observed_root_path, q.first_queued_at, q.available_at,
			q.last_attempted_at, q.attempt_count, q.last_error, q.state, q.failure_kind, q.failure_detail,
			q.deterministic_attempt_count, q.input_fingerprint, q.matcher_revision, q.parked_at, q.updated_at`,
		``, `q.observed_root_path`)
}

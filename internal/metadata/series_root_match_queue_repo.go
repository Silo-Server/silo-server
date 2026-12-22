package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/pathscope"
)

const seriesFileNeedsIdentitySQL = `(
	mf.content_id IS NULL OR mf.content_id = '' OR
	lower(trim(COALESCE(mi.status, ''))) IN ('pending', 'unmatched', 'ambiguous')
)`

// A shutdown can interrupt linking before or after placeholder creation.
// Synthesis can fill an empty slot or relist a secondary provider's
// default-order episode. An explicit order or renumbering protects the slot.
// An unchanged scan skips the quiet-window flush, so a root with only these
// repairs is due immediately. Existing leases and backoff still apply.
var seriesFileNeedsMatchSQL = `(` + seriesFileNeedsIdentitySQL + ` OR ` + seriesFileNeedsLinkSQL + ` OR ` + filenameLinkCandidateSQL + `)`

const unlinkedSeriesFileSQL = `mi.status = 'matched' AND mi.type = 'series'
		AND mf.episode_id IS NULL AND mf.match_suppressed_at IS NULL`

const filenameLinkCandidateSQL = `(` + unlinkedSeriesFileSQL + `
		AND (mf.episode_number IS NULL OR mf.season_number IS NULL))`

// A date or a bare number needs the linker's title, provider and order
// checks before it can create work. Once queued, a still-unlinked file
// keeps the job claimable and the worker resolves it again at write time.
func seriesRepairSQL(param string) string {
	return `(` + seriesFileNeedsIdentitySQL + ` OR ` + seriesFileNeedsLinkSQL + ` OR
		(` + filenameLinkCandidateSQL + ` AND mf.id = ANY(` + param + `::bigint[])))`
}

// Discover work before opening the queue transaction. Unchanged scans only
// need the stale-row delete. Return at most one ordinary match alongside the
// files that need individual filename checks.
func (r *SeriesRootMatchQueueRepository) discoverRepairs(ctx context.Context, scope string, args ...any) ([]int, bool, error) {
	rows, err := r.pool.Query(ctx, `
		WITH scoped_files AS MATERIALIZED (
			SELECT mf.id, mf.file_path, mf.media_folder_id, COALESCE(mf.content_id, '') AS content_id,
			       `+filenameLinkCandidateSQL+` IS TRUE AS by_name
			FROM media_folders folders
			JOIN media_files mf ON folders.id = mf.media_folder_id
			LEFT JOIN media_items mi ON mi.content_id = mf.content_id
			WHERE mf.media_folder_id = $1 AND `+scope+`
			  AND folders.enabled AND (lower(trim(folders.type)) IN ('series','tv','show','tvshows')
			    OR (lower(trim(folders.type)) = 'mixed' AND lower(trim(mf.base_type)) = 'series'))
			  AND mf.missing_since IS NULL AND mf.extra_id IS NULL AND mf.observed_root_path <> ''
			  AND mi.match_ignored_at IS NULL AND `+seriesFileNeedsMatchSQL+`
		)
		SELECT * FROM scoped_files WHERE by_name
		UNION ALL
		(SELECT * FROM scoped_files WHERE NOT by_name LIMIT 1)`, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var files []*models.MediaFile
	var ordinary bool
	for rows.Next() {
		var f models.MediaFile
		var byName bool
		if err := rows.Scan(&f.ID, &f.FilePath, &f.MediaFolderID, &f.ContentID, &byName); err != nil {
			return nil, false, err
		}
		if byName {
			files = append(files, &f)
		} else {
			ordinary = true
		}
	}
	if rows.Err() != nil || len(files) == 0 {
		return nil, ordinary, rows.Err()
	}
	ids, err := r.filenameRepairs(ctx, files)
	return ids, ordinary || len(ids) > 0, err
}

func (r *SeriesRootMatchQueueRepository) filenameRepairs(ctx context.Context, files []*models.MediaFile) ([]int, error) {
	reader := MetadataService{
		dbPool:      r.pool,
		folderRepo:  catalog.NewFolderRepository(r.pool),
		itemRepo:    catalog.NewItemRepository(r.pool),
		episodeRepo: catalog.NewEpisodeRepository(r.pool),
	}
	// Discovery never writes a link. If a lookup fails, queue the affected
	// files for the worker to resolve again without blocking unrelated roots.
	var ids []int
	deferLookup := func(group []*models.MediaFile, err error) {
		slog.WarnContext(ctx, "metadata: deferring episode lookup to the match worker", "files", len(group), "error", err)
		for _, f := range group {
			ids = append(ids, f.ID)
		}
	}
	roots, err := reader.configuredNamingRootsForFiles(ctx, files)
	if err != nil {
		deferLookup(files, err)
		return ids, ctx.Err()
	}
	bySeries := make(map[string][]*models.MediaFile)
	for _, f := range files {
		bySeries[f.ContentID] = append(bySeries[f.ContentID], f)
	}
	var numbered, seasons, episodes []int
	for series, group := range bySeries {
		lookup, err := reader.filenameEpisodeCandidates(ctx, series, group, roots)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			deferLookup(group, err)
			continue
		}
		for _, f := range group {
			hint := lookup.hints[f.ID]
			if hint.seasonKnown && hint.episodeNum > 0 {
				numbered = append(numbered, f.ID)
				seasons = append(seasons, hint.seasonNum)
				episodes = append(episodes, hint.episodeNum)
			} else if _, ok := lookup.resolve(f, roots[f.MediaFolderID]); ok {
				ids = append(ids, f.ID)
			}
		}
	}
	if len(numbered) > 0 {
		// A complete refresh clears both numbers. Check parsed coordinates
		// (including season zero) against the same slots as stored numbers.
		var eligible []int
		err := r.pool.QueryRow(ctx, `
			SELECT array_agg(mf.id) FROM (
				SELECT f.id, f.content_id, f.media_folder_id, f.episode_id, f.match_suppressed_at,
					n.season_number, n.episode_number
				FROM unnest($1::bigint[], $2::int[], $3::int[]) n(id, season_number, episode_number)
				JOIN media_files f ON f.id = n.id
			) mf
			JOIN media_items mi ON mi.content_id = mf.content_id
			WHERE `+eligibleEpisodeSlotSQL, numbered, seasons, episodes).Scan(&eligible)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			slog.WarnContext(ctx, "metadata: deferring episode slot lookup to the match worker", "error", err)
			eligible = numbered
		}
		ids = append(ids, eligible...)
	}
	return ids, nil
}

func (r *SeriesRootMatchQueueRepository) splitSeriesRepairs(ctx context.Context, job models.SeriesRootMatchJob) ([]string, error) {
	filesByName, _, err := r.discoverRepairs(ctx, "mf.observed_root_path = $2", job.MediaFolderID, job.ObservedRootPath)
	if err != nil {
		return nil, err
	}
	var repairs []string
	err = r.pool.QueryRow(ctx, `
			SELECT array_agg(DISTINCT mf.content_id)
			FROM media_files mf JOIN media_items mi ON mi.content_id = mf.content_id
			JOIN media_folders folders ON folders.id = mf.media_folder_id
			WHERE mf.media_folder_id = $1 AND mf.observed_root_path = $2
			  AND mf.missing_since IS NULL AND mf.extra_id IS NULL AND mi.match_ignored_at IS NULL
			  AND (lower(trim(folders.type)) <> 'mixed' OR lower(trim(mf.base_type)) = 'series')
			  AND (`+seriesFileNeedsLinkSQL+` OR (`+filenameLinkCandidateSQL+` AND mf.id = ANY($3::bigint[])))`,
		job.MediaFolderID, job.ObservedRootPath, filesByName).Scan(&repairs)
	return repairs, err
}

var seriesFileNeedsLinkSQL = `(mf.season_number IS NOT NULL AND ` + eligibleEpisodeSlotSQL + `)`

var eligibleEpisodeSlotSQL = `(` + unlinkedSeriesFileSQL + `
		AND mf.episode_number IS NOT NULL
		AND (EXISTS (
			SELECT 1 FROM episodes e
			CROSS JOIN LATERAL (SELECT COALESCE(mf.season_number, 0) AS season_number, mf.episode_number) numbers
			WHERE e.series_id = mf.content_id
			  AND ` + catalog.EpisodeNamedByFileSQL("e", "numbers", "mf.content_id") + `
		) OR (mf.episode_number > 0 AND NOT EXISTS (
			SELECT 1 FROM episodes slot
			WHERE slot.series_id = mf.content_id
			  AND slot.season_number = COALESCE(mf.season_number, 0)
			  AND slot.episode_number = mf.episode_number
			  AND NOT (` + relistableEpisodeSlotSQL + `)
		)))
)`

// A library that picks the first episode order provider still uses default
// numbering. As in GetChain, use the flat chain only without episode entries.
// Leave fallback chains and conflicting first priorities to a refresh.
const relistableEpisodeSlotSQL = `
	slot.unlisted AND slot.file_season_number IS NULL AND slot.provider_numbering IS NULL
	AND NOT EXISTS (
		SELECT 1 FROM series_episode_orders o WHERE o.series_id = slot.series_id
		  AND (o.provider <> '' OR o.order_id <> '' OR o.file_order <> '' OR o.layout <> 'seasons')
	)
	AND NOT EXISTS (
		SELECT 1 FROM episodes listed WHERE listed.series_id = slot.series_id AND NOT listed.unlisted
		  AND (listed.provider_season_number IS NOT NULL OR listed.file_season_number IS NOT NULL
		       OR listed.provider_numbering IS NOT NULL)
	)
	AND NOT EXISTS (
		SELECT 1 FROM media_item_libraries l
		JOIN media_folders f ON f.id = l.media_folder_id
		WHERE l.content_id = slot.series_id AND f.enabled AND f.episode_order_provider <> ''
		  AND (SELECT bool_and(first_provider.capability_id = f.episode_order_provider)
		       FROM (
		           SELECT c.capability_id FROM library_provider_chains c
		           JOIN plugin_installations pi ON pi.id = c.plugin_installation_id
		           WHERE c.media_folder_id = mf.media_folder_id AND c.enabled AND pi.enabled
		             AND pi.kind = 'plugin' AND c.capability_id IN ('tvdb', 'tmdb')
		             AND (c.content_level = 'episode' OR (c.content_level = '' AND NOT EXISTS (
		                 SELECT 1 FROM library_provider_chains ep
		                 WHERE ep.media_folder_id = mf.media_folder_id AND ep.content_level = 'episode'
		             )))
		           ORDER BY c.priority FETCH FIRST 1 ROW WITH TIES
		       ) first_provider) IS NOT TRUE
	)`

// A parked identity can share its root with a repair. Keep parked_at and
// the failure history while the worker repairs only the missing links. A changed
// fingerprint clears parked_at as usual and requests a fresh identity match.
// Parking itself sets a deadline no repair has to wait for: only a repair
// attempted since then (DeferRepair) backs the root off.
const parkedRepairSQL = `series_root_match_queue.state = 'parked'
	AND (series_root_match_queue.available_at <= NOW()
	     OR series_root_match_queue.last_attempted_at IS NULL
	     OR series_root_match_queue.last_attempted_at <= series_root_match_queue.parked_at)
	AND EXCLUDED.observed_root_path IN (
	SELECT observed_root_path FROM in_scope_roots WHERE has_repair
)`

// A changed fingerprint requests a fresh match even when the producer
// only found link repairs. Keep both the lease and the new quiet window
// in available_at in case the worker never acknowledges the job.
//
// A row without a failure kind can only be backed off by DeferRepair. That
// backoff must not hold up a file that now needs an identity match.
func seriesRootScheduleSQL(quietWindow string) string {
	return `state = CASE
				WHEN series_root_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR series_root_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN 'pending'
				WHEN ` + parkedRepairSQL + ` THEN 'pending'
				ELSE series_root_match_queue.state END,
			available_at = CASE
				WHEN series_root_match_queue.input_fingerprint = EXCLUDED.input_fingerprint
				  AND series_root_match_queue.matcher_revision = EXCLUDED.matcher_revision
				  AND ` + parkedRepairSQL + ` THEN NOW()
				WHEN series_root_match_queue.parked_at IS NOT NULL
				  AND series_root_match_queue.input_fingerprint = EXCLUDED.input_fingerprint
				  AND series_root_match_queue.matcher_revision = EXCLUDED.matcher_revision THEN series_root_match_queue.available_at
				WHEN series_root_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR series_root_match_queue.matcher_revision <> EXCLUDED.matcher_revision
				  THEN CASE WHEN series_root_match_queue.lease_token = '' THEN EXCLUDED.available_at
				            ELSE GREATEST(series_root_match_queue.available_at, NOW() + ` + quietWindow + `::interval) END
				WHEN series_root_match_queue.lease_token = '' AND series_root_match_queue.failure_kind = ''
				  AND EXCLUDED.observed_root_path IN (SELECT observed_root_path FROM in_scope_roots WHERE NOT repair_only)
				  THEN EXCLUDED.available_at
				ELSE GREATEST(series_root_match_queue.available_at, EXCLUDED.available_at)
			END`
}

type SeriesRootMatchQueueRepository struct {
	pool *pgxpool.Pool
}

func NewSeriesRootMatchQueueRepository(pool *pgxpool.Pool) *SeriesRootMatchQueueRepository {
	return &SeriesRootMatchQueueRepository{pool: pool}
}

func (r *SeriesRootMatchQueueRepository) requireConfigured() error {
	if r == nil || r.pool == nil {
		return errors.New("series root match queue repository is not configured")
	}
	return nil
}

func requirePositiveSeriesQueueID(label string, value int) error {
	if value <= 0 {
		return fmt.Errorf("%s must be positive", label)
	}
	return nil
}

func (r *SeriesRootMatchQueueRepository) CleanupLegacySeriesGroupQueue(ctx context.Context) (int, error) {
	if err := r.requireConfigured(); err != nil {
		return 0, err
	}
	tag, err := r.pool.Exec(ctx, `
		DELETE FROM series_match_queue q
		USING media_folders folders
		WHERE folders.id = q.media_folder_id
		  AND lower(trim(folders.type)) IN ('series', 'tv', 'show', 'tvshows')
	`)
	if err != nil {
		return 0, fmt.Errorf("cleaning legacy series group queue rows: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// EnqueueSeriesRoot queues the root for matching while any present file under
// it still needs a match, and drops its queue row otherwise. Every eligibility
// check in this file leaves out files of an item an admin ignored
// (media_items.match_ignored_at), so their roots leave the queue and are never
// claimed, even for a requested rerun.
func (r *SeriesRootMatchQueueRepository) EnqueueSeriesRoot(ctx context.Context, folderID int, observedRootPath string) error {
	if err := r.requireConfigured(); err != nil {
		return err
	}
	if err := requirePositiveSeriesQueueID("folder id", folderID); err != nil {
		return err
	}
	if strings.TrimSpace(observedRootPath) == "" {
		return errors.New("observed root path is required")
	}
	observedRootPath = filepath.Clean(observedRootPath)

	repairs, hasWork, err := r.discoverRepairs(ctx, "mf.observed_root_path = $2", folderID, observedRootPath)
	if err != nil {
		return fmt.Errorf("checking filename episode links: %w", err)
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin series root queue enqueue transaction: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if hasWork {
		if _, err := tx.Exec(ctx, `
		WITH in_scope_roots AS (
			SELECT
				mf.media_folder_id,
				mf.observed_root_path,
				COALESCE(folders.metadata_language, '') AS metadata_language,
				bool_and(mi.status IS NOT DISTINCT FROM 'matched') AS repair_only,
				bool_or(mi.status = 'matched') AS has_repair
			FROM media_files mf
			JOIN media_folders folders ON folders.id = mf.media_folder_id
			LEFT JOIN media_items mi ON mi.content_id = mf.content_id
			WHERE mf.media_folder_id = $1
			  AND mf.observed_root_path = $2
			  AND folders.enabled = true
			  AND (
				lower(trim(folders.type)) IN ('series', 'tv', 'show', 'tvshows') OR
				(lower(trim(folders.type)) = 'mixed' AND lower(trim(mf.base_type)) = 'series')
			  )
			  AND mf.missing_since IS NULL AND mf.extra_id IS NULL
			  AND mf.observed_root_path <> ''
			  AND mi.match_ignored_at IS NULL
			  AND `+seriesRepairSQL("$4")+`
			GROUP BY mf.media_folder_id, mf.observed_root_path, folders.metadata_language
		)
		INSERT INTO series_root_match_queue (
			media_folder_id,
			observed_root_path,
			input_fingerprint,
			matcher_revision,
			available_at,
			updated_at
		)
		SELECT
			roots.media_folder_id,
			roots.observed_root_path,
			`+seriesMatchQueueInputFingerprintSQL("roots.observed_root_path", "roots.media_folder_id", "roots.metadata_language")+`,
			`+fmt.Sprintf("%d", seriesMatcherRevision)+`,
			CASE WHEN roots.repair_only THEN NOW() ELSE NOW() + $3::interval END,
			NOW()
		FROM in_scope_roots roots
		ON CONFLICT (media_folder_id, observed_root_path)
		DO UPDATE SET
			`+seriesRootScheduleSQL("$3")+`,
			deterministic_attempt_count = CASE WHEN series_root_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR series_root_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN 0 ELSE series_root_match_queue.deterministic_attempt_count END,
			failure_kind = CASE WHEN series_root_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR series_root_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN '' ELSE series_root_match_queue.failure_kind END,
			failure_detail = CASE WHEN series_root_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR series_root_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN '{}'::jsonb ELSE series_root_match_queue.failure_detail END,
			last_error = CASE WHEN series_root_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR series_root_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN '' ELSE series_root_match_queue.last_error END,
			parked_at = CASE WHEN series_root_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR series_root_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN NULL ELSE series_root_match_queue.parked_at END,
			rerun_requested = CASE WHEN series_root_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR series_root_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN true ELSE series_root_match_queue.rerun_requested END,
			input_fingerprint = EXCLUDED.input_fingerprint,
			matcher_revision = EXCLUDED.matcher_revision,
			updated_at = NOW()
	`, folderID, observedRootPath, intervalLiteral(seriesRootQueueQuietWindow), repairs); err != nil {
			return fmt.Errorf("upserting series root queue row: %w", err)
		}
	}

	if _, err := tx.Exec(ctx, `
		DELETE FROM series_root_match_queue q
		WHERE q.media_folder_id = $1
		  AND q.observed_root_path = $2
		  AND NOT EXISTS (
			SELECT 1
			FROM media_files mf
			JOIN media_folders folders ON folders.id = mf.media_folder_id
			LEFT JOIN media_items mi ON mi.content_id = mf.content_id
			WHERE mf.media_folder_id = q.media_folder_id
			  AND mf.observed_root_path = q.observed_root_path
			  AND folders.enabled = true
			  AND (
				lower(trim(folders.type)) IN ('series', 'tv', 'show', 'tvshows') OR
				(lower(trim(folders.type)) = 'mixed' AND lower(trim(mf.base_type)) = 'series')
			  )
			  AND mf.missing_since IS NULL AND mf.extra_id IS NULL
			  AND mf.observed_root_path <> ''
			  AND mi.match_ignored_at IS NULL
			  AND (q.rerun_requested OR q.lease_forced_rerun OR `+seriesFileNeedsMatchSQL+`)
		  )
	`, folderID, observedRootPath); err != nil {
		return fmt.Errorf("deleting stale series root queue row: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit series root queue enqueue transaction: %w", err)
	}
	return nil
}

func (r *SeriesRootMatchQueueRepository) SyncForFolder(ctx context.Context, folderID int) error {
	if err := r.requireConfigured(); err != nil {
		return err
	}
	if err := requirePositiveSeriesQueueID("folder id", folderID); err != nil {
		return err
	}

	repairs, hasWork, err := r.discoverRepairs(ctx, "true", folderID)
	if err != nil {
		return fmt.Errorf("checking filename episode links: %w", err)
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin series root queue sync transaction: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if hasWork {
		if _, err := tx.Exec(ctx, `
		WITH in_scope_roots AS (
			SELECT
				mf.media_folder_id,
				mf.observed_root_path,
				COALESCE(folders.metadata_language, '') AS metadata_language,
				bool_and(mi.status IS NOT DISTINCT FROM 'matched') AS repair_only,
				bool_or(mi.status = 'matched') AS has_repair
			FROM media_files mf
			JOIN media_folders folders ON folders.id = mf.media_folder_id
			LEFT JOIN media_items mi ON mi.content_id = mf.content_id
			WHERE mf.media_folder_id = $1
			  AND folders.enabled = true
			  AND (
				lower(trim(folders.type)) IN ('series', 'tv', 'show', 'tvshows') OR
				(lower(trim(folders.type)) = 'mixed' AND lower(trim(mf.base_type)) = 'series')
			  )
			  AND mf.missing_since IS NULL AND mf.extra_id IS NULL
			  AND mf.observed_root_path IS NOT NULL
			  AND mf.observed_root_path <> ''
			  AND mi.match_ignored_at IS NULL
			  AND `+seriesRepairSQL("$3")+`
			GROUP BY mf.media_folder_id, mf.observed_root_path, folders.metadata_language
		)
		INSERT INTO series_root_match_queue (
			media_folder_id,
			observed_root_path,
			input_fingerprint,
			matcher_revision,
			available_at,
			updated_at
		)
		SELECT
			roots.media_folder_id,
			roots.observed_root_path,
			`+seriesMatchQueueInputFingerprintSQL("roots.observed_root_path", "roots.media_folder_id", "roots.metadata_language")+`,
			`+fmt.Sprintf("%d", seriesMatcherRevision)+`,
			CASE WHEN roots.repair_only THEN NOW() ELSE NOW() + $2::interval END,
			NOW()
		FROM in_scope_roots roots
		ON CONFLICT (media_folder_id, observed_root_path)
		DO UPDATE SET
			`+seriesRootScheduleSQL("$2")+`,
			deterministic_attempt_count = CASE WHEN series_root_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR series_root_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN 0 ELSE series_root_match_queue.deterministic_attempt_count END,
			failure_kind = CASE WHEN series_root_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR series_root_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN '' ELSE series_root_match_queue.failure_kind END,
			failure_detail = CASE WHEN series_root_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR series_root_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN '{}'::jsonb ELSE series_root_match_queue.failure_detail END,
			last_error = CASE WHEN series_root_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR series_root_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN '' ELSE series_root_match_queue.last_error END,
			parked_at = CASE WHEN series_root_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR series_root_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN NULL ELSE series_root_match_queue.parked_at END,
			rerun_requested = CASE WHEN series_root_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR series_root_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN true ELSE series_root_match_queue.rerun_requested END,
			input_fingerprint = EXCLUDED.input_fingerprint,
			matcher_revision = EXCLUDED.matcher_revision,
			updated_at = NOW()
	`, folderID, intervalLiteral(seriesRootQueueQuietWindow), repairs); err != nil {
			return fmt.Errorf("upserting series root queue rows for folder: %w", err)
		}
	}

	if _, err := tx.Exec(ctx, `
		DELETE FROM series_root_match_queue q
		WHERE q.media_folder_id = $1
		  AND NOT EXISTS (
			SELECT 1
			FROM media_files mf
			JOIN media_folders folders ON folders.id = mf.media_folder_id
			LEFT JOIN media_items mi ON mi.content_id = mf.content_id
			WHERE mf.media_folder_id = q.media_folder_id
			  AND mf.observed_root_path = q.observed_root_path
			  AND folders.enabled = true
			  AND (
				lower(trim(folders.type)) IN ('series', 'tv', 'show', 'tvshows') OR
				(lower(trim(folders.type)) = 'mixed' AND lower(trim(mf.base_type)) = 'series')
			  )
			  AND mf.missing_since IS NULL AND mf.extra_id IS NULL
			  AND mf.observed_root_path <> ''
			  AND mi.match_ignored_at IS NULL
			  AND (q.rerun_requested OR q.lease_forced_rerun OR `+seriesFileNeedsMatchSQL+`)
		  )
	`, folderID); err != nil {
		return fmt.Errorf("deleting stale series root queue rows for folder: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit series root queue sync transaction: %w", err)
	}
	return nil
}

func (r *SeriesRootMatchQueueRepository) SyncInScope(ctx context.Context, folderID int, scopePath string) error {
	if err := r.requireConfigured(); err != nil {
		return err
	}
	if err := requirePositiveSeriesQueueID("folder id", folderID); err != nil {
		return err
	}
	if strings.TrimSpace(scopePath) == "" {
		return errors.New("scope path is required")
	}
	scopePath = filepath.Clean(scopePath)
	scopeLike := pathPrefixLike(scopePath)

	// A root is in scope only through its files: every file sits at or under
	// its observed_root_path (deriveObservedRootPath returns the file itself or
	// an ancestor), so a scope that covers a root's path covers its files and a
	// scope inside a root covers only that root's files. The file_path range
	// keeps root discovery on idx_media_files_folder_file_path_pattern under a
	// generic plan; no clause on observed_root_path is needed.
	fileClauses, fileArgs := pathscope.RangeCoverageClauses("mf.file_path", []string{scopePath}, 2)
	upsertArgs := append([]any{folderID}, fileArgs...)
	repairs, hasWork, err := r.discoverRepairs(ctx, fileClauses[0], upsertArgs...)
	if err != nil {
		return fmt.Errorf("checking filename episode links: %w", err)
	}

	intervalParam := fmt.Sprintf("$%d", len(upsertArgs)+1)
	repairParam := fmt.Sprintf("$%d", len(upsertArgs)+2)
	upsertArgs = append(upsertArgs, intervalLiteral(seriesRootQueueQuietWindow), repairs)

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin series root queue scoped sync transaction: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if hasWork {
		if _, err := tx.Exec(ctx, `
		WITH in_scope_roots AS (
			SELECT
				mf.media_folder_id,
				mf.observed_root_path,
				COALESCE(folders.metadata_language, '') AS metadata_language,
				bool_and(mi.status IS NOT DISTINCT FROM 'matched') AS repair_only,
				bool_or(mi.status = 'matched') AS has_repair
			FROM media_files mf
			JOIN media_folders folders ON folders.id = mf.media_folder_id
			LEFT JOIN media_items mi ON mi.content_id = mf.content_id
			WHERE mf.media_folder_id = $1
			  AND folders.enabled = true
			  AND (
				lower(trim(folders.type)) IN ('series', 'tv', 'show', 'tvshows') OR
				(lower(trim(folders.type)) = 'mixed' AND lower(trim(mf.base_type)) = 'series')
			  )
			  AND mf.missing_since IS NULL AND mf.extra_id IS NULL
			  AND mf.observed_root_path IS NOT NULL
			  AND mf.observed_root_path <> ''
			  AND `+fileClauses[0]+`
			  AND mi.match_ignored_at IS NULL
			  AND `+seriesRepairSQL(repairParam)+`
			GROUP BY mf.media_folder_id, mf.observed_root_path, folders.metadata_language
		)
		INSERT INTO series_root_match_queue (
			media_folder_id,
			observed_root_path,
			input_fingerprint,
			matcher_revision,
			available_at,
			updated_at
		)
		SELECT roots.media_folder_id, roots.observed_root_path,
			`+seriesMatchQueueInputFingerprintSQL("roots.observed_root_path", "roots.media_folder_id", "roots.metadata_language")+`,
			`+strconv.Itoa(seriesMatcherRevision)+`, CASE WHEN roots.repair_only AND NOT EXISTS (
				-- The worker loads the whole root, including sibling seasons outside the scope.
				SELECT 1 FROM media_files mf
				LEFT JOIN media_items mi ON mi.content_id = mf.content_id
				WHERE mf.media_folder_id = roots.media_folder_id
				  AND mf.observed_root_path = roots.observed_root_path
				  AND mf.missing_since IS NULL AND mf.extra_id IS NULL
				  AND mi.match_ignored_at IS NULL
				  AND `+seriesFileNeedsIdentitySQL+`
			) THEN NOW() ELSE NOW() + `+intervalParam+`::interval END, NOW()
		FROM in_scope_roots roots
		ON CONFLICT (media_folder_id, observed_root_path)
		DO UPDATE SET
			`+seriesRootScheduleSQL(intervalParam)+`,
			deterministic_attempt_count = CASE WHEN series_root_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR series_root_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN 0 ELSE series_root_match_queue.deterministic_attempt_count END,
			failure_kind = CASE WHEN series_root_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR series_root_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN '' ELSE series_root_match_queue.failure_kind END,
			failure_detail = CASE WHEN series_root_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR series_root_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN '{}'::jsonb ELSE series_root_match_queue.failure_detail END,
			last_error = CASE WHEN series_root_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR series_root_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN '' ELSE series_root_match_queue.last_error END,
			parked_at = CASE WHEN series_root_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR series_root_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN NULL ELSE series_root_match_queue.parked_at END,
			rerun_requested = CASE WHEN series_root_match_queue.input_fingerprint <> EXCLUDED.input_fingerprint OR series_root_match_queue.matcher_revision <> EXCLUDED.matcher_revision THEN true ELSE series_root_match_queue.rerun_requested END,
			input_fingerprint = EXCLUDED.input_fingerprint,
			matcher_revision = EXCLUDED.matcher_revision,
			updated_at = NOW()
	`, upsertArgs...); err != nil {
			return fmt.Errorf("upserting series root queue rows in scope: %w", err)
		}
	}

	if _, err := tx.Exec(ctx, `
		DELETE FROM series_root_match_queue q
		WHERE q.media_folder_id = $1
		  AND (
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
		  )
		  AND NOT EXISTS (
			SELECT 1
			FROM media_files mf
			JOIN media_folders folders ON folders.id = mf.media_folder_id
			LEFT JOIN media_items mi ON mi.content_id = mf.content_id
			WHERE mf.media_folder_id = q.media_folder_id
			  AND mf.observed_root_path = q.observed_root_path
			  AND folders.enabled = true
			  AND (
				lower(trim(folders.type)) IN ('series', 'tv', 'show', 'tvshows') OR
				(lower(trim(folders.type)) = 'mixed' AND lower(trim(mf.base_type)) = 'series')
			  )
			  AND mf.missing_since IS NULL AND mf.extra_id IS NULL
			  AND mf.observed_root_path <> ''
			  AND mi.match_ignored_at IS NULL
			  AND (q.rerun_requested OR q.lease_forced_rerun OR `+seriesFileNeedsMatchSQL+`)
		  )
	`, folderID, scopePath, scopeLike); err != nil {
		return fmt.Errorf("deleting stale series root queue rows in scope: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit series root queue scoped sync transaction: %w", err)
	}
	return nil
}

func (r *SeriesRootMatchQueueRepository) Claim(ctx context.Context, limit int) ([]models.SeriesRootMatchJob, error) {
	if err := r.requireConfigured(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 500
	}
	leaseToken := uuid.NewString()

	rows, err := r.pool.Query(ctx, `
		WITH candidates AS (
			SELECT q.media_folder_id, q.observed_root_path,
				(q.rerun_requested OR q.lease_forced_rerun) AS rerun_requested,
				q.parked_at IS NOT NULL AS repair_only
			FROM series_root_match_queue q
			JOIN media_folders folders ON folders.id = q.media_folder_id
			WHERE q.state = 'pending'
			  AND q.available_at <= NOW()
			  AND folders.enabled = true
			  AND lower(trim(folders.type)) IN ('series', 'tv', 'show', 'tvshows', 'mixed')
			  AND EXISTS (
				SELECT 1
				FROM media_files mf
				LEFT JOIN media_items mi ON mi.content_id = mf.content_id
				WHERE mf.media_folder_id = q.media_folder_id
				  AND mf.observed_root_path = q.observed_root_path
				  AND (
					lower(trim(folders.type)) IN ('series', 'tv', 'show', 'tvshows') OR
					lower(trim(mf.base_type)) = 'series'
				  )
				  AND mf.missing_since IS NULL AND mf.extra_id IS NULL
				  AND mf.observed_root_path <> ''
				  AND mi.match_ignored_at IS NULL
				  AND (q.rerun_requested OR q.lease_forced_rerun OR `+seriesFileNeedsMatchSQL+`)
			  )
			ORDER BY q.available_at ASC, q.last_attempted_at ASC NULLS FIRST, q.media_folder_id ASC, q.observed_root_path ASC
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		),
		updated AS (
			UPDATE series_root_match_queue q
			SET last_attempted_at = NOW(),
				attempt_count = q.attempt_count + 1,
				available_at = NOW() + $2::interval,
				lease_token = $3,
				lease_forced_rerun = c.rerun_requested,
				rerun_requested = false,
				updated_at = NOW()
			FROM candidates c
			WHERE q.media_folder_id = c.media_folder_id
			  AND q.observed_root_path = c.observed_root_path
			RETURNING q.media_folder_id, q.observed_root_path
		)
		SELECT
			u.media_folder_id,
			u.observed_root_path,
			COALESCE(loc.sample_file_path, '') AS sample_file_path,
			COALESCE(loc.observed_file_count, (
				SELECT COUNT(*)
				FROM media_files mf
				WHERE mf.media_folder_id = u.media_folder_id
				  AND mf.observed_root_path = u.observed_root_path
				  AND mf.missing_since IS NULL AND mf.extra_id IS NULL
			)) AS observed_file_count,
			c.rerun_requested, c.repair_only
		FROM updated u
		JOIN candidates c
		  ON c.media_folder_id = u.media_folder_id
		 AND c.observed_root_path = u.observed_root_path
		LEFT JOIN observed_media_locations loc
		  ON loc.media_folder_id = u.media_folder_id
		 AND loc.observed_root_path = u.observed_root_path
		ORDER BY u.media_folder_id ASC, u.observed_root_path ASC
	`, limit, intervalLiteral(matchQueueClaimLease), leaseToken)
	if err != nil {
		return nil, fmt.Errorf("claiming series root queue rows: %w", err)
	}
	defer rows.Close()

	jobs, err := scanSeriesRootJobs(rows)
	if err != nil {
		rows.Close()
		return nil, r.releaseClaimAfterError(ctx, leaseToken, err)
	}
	for i := range jobs {
		jobs[i].LeaseToken = leaseToken
	}
	return jobs, nil
}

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

func (r *SeriesRootMatchQueueRepository) ClaimByFolderAndPathPrefix(
	ctx context.Context,
	folderID int,
	pathPrefix string,
	limit int,
	attemptBefore time.Time,
) ([]models.SeriesRootMatchJob, error) {
	if err := r.requireConfigured(); err != nil {
		return nil, err
	}
	if err := requirePositiveSeriesQueueID("folder id", folderID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(pathPrefix) == "" {
		return nil, errors.New("path prefix is required")
	}
	if limit <= 0 {
		limit = 500
	}
	leaseToken := uuid.NewString()
	pathPrefix = filepath.Clean(pathPrefix)
	scopeLike := pathPrefixLike(pathPrefix)

	rows, err := r.pool.Query(ctx, `
		WITH candidates AS (
			SELECT q.media_folder_id, q.observed_root_path,
				(q.rerun_requested OR q.lease_forced_rerun) AS rerun_requested,
				q.parked_at IS NOT NULL AS repair_only
			FROM series_root_match_queue q
			JOIN media_folders folders ON folders.id = q.media_folder_id
			WHERE q.media_folder_id = $1
			  AND q.state = 'pending'
			  AND q.available_at <= NOW()
			  AND folders.enabled = true
			  AND lower(trim(folders.type)) IN ('series', 'tv', 'show', 'tvshows', 'mixed')
			  AND `+seriesRootInScopeSQL+`
			  AND EXISTS (
				SELECT 1
				FROM media_files mf
				LEFT JOIN media_items mi ON mi.content_id = mf.content_id
				WHERE mf.media_folder_id = q.media_folder_id
				  AND mf.observed_root_path = q.observed_root_path
				  AND (
					lower(trim(folders.type)) IN ('series', 'tv', 'show', 'tvshows') OR
					lower(trim(mf.base_type)) = 'series'
				  )
				  AND mf.missing_since IS NULL AND mf.extra_id IS NULL
				  AND mf.observed_root_path <> ''
				  AND mi.match_ignored_at IS NULL
				  AND (q.rerun_requested OR q.lease_forced_rerun OR `+seriesFileNeedsMatchSQL+`)
			  )
			  AND ($4::timestamptz IS NULL OR q.last_attempted_at IS NULL OR q.last_attempted_at < $4)
			ORDER BY q.available_at ASC, q.last_attempted_at ASC NULLS FIRST, q.observed_root_path ASC
			LIMIT $5
			FOR UPDATE SKIP LOCKED
		),
		updated AS (
			UPDATE series_root_match_queue q
			SET last_attempted_at = NOW(),
				attempt_count = q.attempt_count + 1,
				available_at = NOW() + $6::interval,
				lease_token = $7,
				lease_forced_rerun = c.rerun_requested,
				rerun_requested = false,
				updated_at = NOW()
			FROM candidates c
			WHERE q.media_folder_id = c.media_folder_id
			  AND q.observed_root_path = c.observed_root_path
			RETURNING q.media_folder_id, q.observed_root_path
		)
		SELECT
			u.media_folder_id,
			u.observed_root_path,
			COALESCE(loc.sample_file_path, '') AS sample_file_path,
			COALESCE(loc.observed_file_count, (
				SELECT COUNT(*)
				FROM media_files mf
				WHERE mf.media_folder_id = u.media_folder_id
				  AND mf.observed_root_path = u.observed_root_path
				  AND mf.missing_since IS NULL AND mf.extra_id IS NULL
			)) AS observed_file_count,
			c.rerun_requested, c.repair_only
		FROM updated u
		JOIN candidates c
		  ON c.media_folder_id = u.media_folder_id
		 AND c.observed_root_path = u.observed_root_path
		LEFT JOIN observed_media_locations loc
		  ON loc.media_folder_id = u.media_folder_id
		 AND loc.observed_root_path = u.observed_root_path
		ORDER BY u.observed_root_path ASC
	`, folderID, pathPrefix, scopeLike, nullTime(attemptBefore), limit, intervalLiteral(matchQueueClaimLease), leaseToken)
	if err != nil {
		return nil, fmt.Errorf("claiming series root queue rows by scope: %w", err)
	}
	defer rows.Close()

	jobs, err := scanSeriesRootJobs(rows)
	if err != nil {
		rows.Close()
		return nil, r.releaseClaimAfterError(ctx, leaseToken, err)
	}
	for i := range jobs {
		jobs[i].LeaseToken = leaseToken
	}
	return jobs, nil
}

func (r *SeriesRootMatchQueueRepository) Delete(ctx context.Context, folderID int, observedRootPath, leaseToken string) error {
	if err := r.requireConfigured(); err != nil {
		return err
	}
	if err := requirePositiveSeriesQueueID("folder id", folderID); err != nil {
		return err
	}
	if strings.TrimSpace(observedRootPath) == "" {
		return errors.New("observed root path is required")
	}
	if strings.TrimSpace(leaseToken) == "" {
		return errors.New("lease token is required")
	}
	_, err := r.pool.Exec(ctx, `
		WITH rerun AS (
			UPDATE series_root_match_queue
			SET state = CASE WHEN parked_at IS NULL THEN 'pending' ELSE 'parked' END,
				available_at = CASE WHEN rerun_requested THEN updated_at + $4::interval ELSE NOW() END,
				lease_token = '',
				lease_forced_rerun = false,
				updated_at = NOW()
			WHERE media_folder_id = $1
			  AND observed_root_path = $2
			  AND lease_token = $3
			  AND (rerun_requested OR parked_at IS NOT NULL)
			RETURNING media_folder_id
		)
		DELETE FROM series_root_match_queue
		WHERE media_folder_id = $1
		  AND observed_root_path = $2
		  AND lease_token = $3
		  AND NOT rerun_requested AND parked_at IS NULL
	`, folderID, filepath.Clean(observedRootPath), leaseToken, intervalLiteral(seriesRootQueueQuietWindow))
	if err != nil {
		return fmt.Errorf("deleting series root queue row: %w", err)
	}
	return nil
}

func (r *SeriesRootMatchQueueRepository) DeleteByFolder(ctx context.Context, folderID int) (int, error) {
	if err := r.requireConfigured(); err != nil {
		return 0, err
	}
	if err := requirePositiveSeriesQueueID("folder id", folderID); err != nil {
		return 0, err
	}
	tag, err := r.pool.Exec(ctx, `
		DELETE FROM series_root_match_queue
		WHERE media_folder_id = $1
	`, folderID)
	if err != nil {
		return 0, fmt.Errorf("deleting series root queue rows for folder: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

const unlinkedRepairMessage = "files that look linkable matched no episode; the repair will retry"

// DeferRepair ends a lease whose link pass left files unlinked. The row keeps
// its attempt count and backs off. The match itself did not fail, so unlike
// UpdateFailure this neither repeats a forced rematch nor counts as a match
// failure, and a parked root stays parked with its original failure. A rerun
// requested during the lease keeps its quiet window.
func (r *SeriesRootMatchQueueRepository) DeferRepair(ctx context.Context, folderID int, observedRootPath, leaseToken string) error {
	if err := r.requireConfigured(); err != nil {
		return err
	}
	if err := requirePositiveSeriesQueueID("folder id", folderID); err != nil {
		return err
	}
	if strings.TrimSpace(observedRootPath) == "" {
		return errors.New("observed root path is required")
	}
	if strings.TrimSpace(leaseToken) == "" {
		return errors.New("lease token is required")
	}
	_, err := r.pool.Exec(ctx, `
		UPDATE series_root_match_queue
		SET state = CASE WHEN parked_at IS NULL THEN 'pending' ELSE 'parked' END,
			available_at = CASE WHEN rerun_requested THEN updated_at + $4::interval ELSE `+matchQueueBackoffExpr("$5", "$6")+` END,
			last_error = CASE WHEN rerun_requested OR parked_at IS NOT NULL THEN last_error ELSE $7 END,
			failure_kind = CASE WHEN rerun_requested OR parked_at IS NOT NULL THEN failure_kind ELSE '' END,
			failure_detail = CASE WHEN rerun_requested OR parked_at IS NOT NULL THEN failure_detail ELSE '{}'::jsonb END,
			deterministic_attempt_count = CASE WHEN rerun_requested OR parked_at IS NOT NULL THEN deterministic_attempt_count ELSE 0 END,
			lease_token = '',
			lease_forced_rerun = false,
			updated_at = NOW()
		WHERE media_folder_id = $1 AND observed_root_path = $2 AND lease_token = $3
	`, folderID, filepath.Clean(observedRootPath), leaseToken, intervalLiteral(seriesRootQueueQuietWindow),
		intervalLiteral(seriesRootQueueRetryDelay), intervalLiteral(matchQueueRetryMaxDelay), unlinkedRepairMessage)
	if err != nil {
		return fmt.Errorf("deferring series root repair: %w", err)
	}
	return nil
}

func (r *SeriesRootMatchQueueRepository) UpdateError(ctx context.Context, folderID int, observedRootPath, leaseToken, errText string) error {
	return r.UpdateFailure(ctx, folderID, observedRootPath, leaseToken, MatchFailure{Kind: MatchOutcomeProviderTransient, Message: errText})
}

func (r *SeriesRootMatchQueueRepository) UpdateFailure(ctx context.Context, folderID int, observedRootPath, leaseToken string, failure MatchFailure) error {
	if err := r.requireConfigured(); err != nil {
		return err
	}
	if err := requirePositiveSeriesQueueID("folder id", folderID); err != nil {
		return err
	}
	if strings.TrimSpace(observedRootPath) == "" {
		return errors.New("observed root path is required")
	}
	if strings.TrimSpace(leaseToken) == "" {
		return errors.New("lease token is required")
	}
	kind := normalizeMatchFailureKind(failure.Kind)
	message := boundedMatchFailureMessage(failure.Message)
	detail, err := json.Marshal(map[string]any{"message": message, "decision": boundedMatchDecision(failure.Decision)})
	if err != nil {
		return fmt.Errorf("encoding series root queue failure: %w", err)
	}
	_, err = r.pool.Exec(ctx, `
		UPDATE series_root_match_queue
		SET last_error = CASE WHEN rerun_requested OR parked_at IS NOT NULL THEN last_error ELSE left($3, 2000) END,
			failure_kind = CASE WHEN rerun_requested OR parked_at IS NOT NULL THEN failure_kind ELSE $4 END,
			failure_detail = CASE WHEN rerun_requested OR parked_at IS NOT NULL THEN failure_detail ELSE $5::jsonb END,
			deterministic_attempt_count = CASE
				WHEN rerun_requested THEN deterministic_attempt_count
				ELSE deterministic_attempt_count + CASE WHEN $4 = 'provider_transient' THEN 0 ELSE 1 END
			END,
			state = CASE
				WHEN rerun_requested THEN 'pending'
				WHEN $4 <> 'provider_transient' AND deterministic_attempt_count + 1 >= 3 THEN 'parked'
				ELSE 'pending'
			END,
			parked_at = CASE
				WHEN parked_at IS NOT NULL THEN parked_at
				WHEN rerun_requested THEN NULL
				WHEN $4 <> 'provider_transient' AND deterministic_attempt_count + 1 >= 3 THEN NOW()
				ELSE NULL
			END,
			available_at = CASE
				WHEN rerun_requested THEN updated_at + $9::interval
				WHEN $4 = 'provider_transient' THEN `+matchQueueBackoffExpr("$6", "$7")+`
				WHEN deterministic_attempt_count + 1 = 1 THEN NOW() + interval '1 hour'
				ELSE NOW() + interval '24 hours'
			END,
			lease_token = '',
			rerun_requested = rerun_requested OR lease_forced_rerun,
			lease_forced_rerun = false,
			updated_at = NOW()
		WHERE media_folder_id = $1 AND observed_root_path = $2 AND lease_token = $8
	`, folderID, filepath.Clean(observedRootPath), message, kind, detail, intervalLiteral(seriesRootQueueRetryDelay), intervalLiteral(matchQueueRetryMaxDelay), leaseToken, intervalLiteral(seriesRootQueueQuietWindow))
	if err != nil {
		return fmt.Errorf("updating series root queue error: %w", err)
	}
	return nil
}

func (r *SeriesRootMatchQueueRepository) RetryNowByFolder(ctx context.Context, folderID int) (int, error) {
	if err := r.requireConfigured(); err != nil {
		return 0, err
	}
	if err := requirePositiveSeriesQueueID("folder id", folderID); err != nil {
		return 0, err
	}
	tag, err := r.pool.Exec(ctx, `
		WITH current_inputs AS (
			SELECT q.media_folder_id, q.observed_root_path,
				`+seriesMatchQueueInputFingerprintSQL("q.observed_root_path", "q.media_folder_id", "folders.metadata_language")+` AS input_fingerprint
			FROM series_root_match_queue q
			JOIN media_folders folders ON folders.id = q.media_folder_id
			WHERE q.media_folder_id = $1
		)
		UPDATE series_root_match_queue
		SET state = 'pending',
			available_at = CASE WHEN series_root_match_queue.lease_token = '' THEN NOW() ELSE series_root_match_queue.available_at END,
			deterministic_attempt_count = 0,
			failure_kind = '', failure_detail = '{}'::jsonb, last_error = '', parked_at = NULL,
			rerun_requested = true,
			input_fingerprint = current_inputs.input_fingerprint, matcher_revision = `+fmt.Sprintf("%d", seriesMatcherRevision)+`, updated_at = NOW()
		FROM current_inputs
		WHERE series_root_match_queue.media_folder_id = current_inputs.media_folder_id
		  AND series_root_match_queue.observed_root_path = current_inputs.observed_root_path
	`, folderID)
	if err != nil {
		return 0, fmt.Errorf("retrying series root queue now: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// FlushQuietWindow makes the first attempt at a root due now instead of when
// its quiet window ends. A scan that has finished listing its scope will queue
// no more files for these roots, so the wait that coalesces a burst of file
// events has no more to gain. Only unleased rows that wait for no backoff move:
// those never attempted, and those whose files changed since the last attempt.
// An empty pathPrefix flushes the whole folder. It returns the number of rows made due.
func (r *SeriesRootMatchQueueRepository) FlushQuietWindow(ctx context.Context, folderID int, pathPrefix string) (int, error) {
	if err := r.requireConfigured(); err != nil {
		return 0, err
	}
	if err := requirePositiveSeriesQueueID("folder id", folderID); err != nil {
		return 0, err
	}
	scopeExact, scopeLike := "", ""
	if strings.TrimSpace(pathPrefix) != "" {
		scopeExact = filepath.Clean(pathPrefix)
		scopeLike = pathPrefixLike(scopeExact)
	}
	tag, err := r.pool.Exec(ctx, `
		UPDATE series_root_match_queue q
		SET available_at = LEAST(q.available_at, NOW()),
			updated_at = NOW()
		WHERE q.media_folder_id = $1
		  AND q.state = 'pending'
		  AND (q.attempt_count = 0 OR (q.rerun_requested AND q.failure_kind = ''))
		  AND q.lease_token = ''
		  AND q.available_at > NOW()
		  AND ($2 = '' OR `+seriesRootInScopeSQL+`)
	`, folderID, scopeExact, scopeLike)
	if err != nil {
		return 0, fmt.Errorf("flushing series root queue quiet window: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// WakeRoot returns one root's parked or backed-off row to pending so the
// worker claims it again. Unlike RetryNowByFolder it requests no rerun, so
// files under the root that are already matched stay out of the attempt. A
// root without a queued row is left alone.
func (r *SeriesRootMatchQueueRepository) WakeRoot(ctx context.Context, folderID int, observedRootPath string) error {
	if err := r.requireConfigured(); err != nil {
		return err
	}
	if err := requirePositiveSeriesQueueID("folder id", folderID); err != nil {
		return err
	}
	if strings.TrimSpace(observedRootPath) == "" {
		return errors.New("observed root path is required")
	}
	if _, err := r.pool.Exec(ctx, `
		UPDATE series_root_match_queue
		SET state = 'pending',
			available_at = CASE WHEN lease_token = '' THEN NOW() ELSE available_at END,
			deterministic_attempt_count = 0,
			failure_kind = '', failure_detail = '{}'::jsonb, last_error = '', parked_at = NULL,
			updated_at = NOW()
		WHERE media_folder_id = $1 AND observed_root_path = $2
	`, folderID, filepath.Clean(observedRootPath)); err != nil {
		return fmt.Errorf("waking series root queue row: %w", err)
	}
	return nil
}

func (r *SeriesRootMatchQueueRepository) WakeForChangedInputs(ctx context.Context) (int, error) {
	if err := r.requireConfigured(); err != nil {
		return 0, err
	}
	tag, err := r.pool.Exec(ctx, `
		WITH changed AS (
			SELECT q.media_folder_id, q.observed_root_path,
				`+seriesMatchQueueInputFingerprintSQL("q.observed_root_path", "q.media_folder_id", "folders.metadata_language")+` AS input_fingerprint
			FROM series_root_match_queue q
			JOIN media_folders folders ON folders.id = q.media_folder_id
		)
		UPDATE series_root_match_queue q
		SET state = 'pending',
			available_at = CASE WHEN q.lease_token = '' THEN NOW() ELSE q.available_at END,
			deterministic_attempt_count = 0,
			failure_kind = '', failure_detail = '{}'::jsonb, last_error = '', parked_at = NULL,
			rerun_requested = true,
			input_fingerprint = changed.input_fingerprint, matcher_revision = `+fmt.Sprintf("%d", seriesMatcherRevision)+`, updated_at = NOW()
		FROM changed
		WHERE changed.media_folder_id = q.media_folder_id
		  AND changed.observed_root_path = q.observed_root_path
		  AND (q.input_fingerprint <> changed.input_fingerprint OR q.matcher_revision <> `+fmt.Sprintf("%d", seriesMatcherRevision)+`)
	`)
	if err != nil {
		return 0, fmt.Errorf("waking series matches with changed inputs: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// ReleaseLease makes unfinished rows claimable again. A requested rerun
// keeps the quiet window that began during the lease.
func (r *SeriesRootMatchQueueRepository) ReleaseLease(ctx context.Context, leaseToken string) (int, error) {
	if err := r.requireConfigured(); err != nil {
		return 0, err
	}
	if strings.TrimSpace(leaseToken) == "" {
		return 0, errors.New("lease token is required")
	}
	tag, err := r.pool.Exec(ctx, `
		UPDATE series_root_match_queue
		SET available_at = CASE WHEN rerun_requested THEN updated_at + $2::interval ELSE NOW() END,
			lease_token = '',
			rerun_requested = rerun_requested OR lease_forced_rerun,
			lease_forced_rerun = false,
			attempt_count = GREATEST(attempt_count - 1, 0), updated_at = NOW()
		WHERE lease_token = $1 AND state = 'pending'
	`, leaseToken, intervalLiteral(seriesRootQueueQuietWindow))
	if err != nil {
		return 0, fmt.Errorf("releasing series root match lease: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

func (r *SeriesRootMatchQueueRepository) releaseClaimAfterError(ctx context.Context, leaseToken string, claimErr error) error {
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if _, releaseErr := r.ReleaseLease(releaseCtx, leaseToken); releaseErr != nil {
		return errors.Join(claimErr, releaseErr)
	}
	return claimErr
}

func (r *SeriesRootMatchQueueRepository) ListByFolder(ctx context.Context, folderID int, limit int, offset int) ([]models.SeriesRootMatchQueueEntry, int, error) {
	if err := r.requireConfigured(); err != nil {
		return nil, 0, err
	}
	if err := requirePositiveSeriesQueueID("folder id", folderID); err != nil {
		return nil, 0, err
	}

	var total int
	if err := r.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM series_root_match_queue WHERE media_folder_id = $1
	`, folderID).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("counting series root queue rows: %w", err)
	}

	rows, err := r.pool.Query(ctx, `
		SELECT media_folder_id, observed_root_path, first_queued_at, available_at, last_attempted_at, attempt_count, last_error,
			state, failure_kind, failure_detail, deterministic_attempt_count, input_fingerprint, matcher_revision, parked_at, updated_at
		FROM series_root_match_queue
		WHERE media_folder_id = $1
		ORDER BY (state = 'parked') DESC, available_at ASC, last_attempted_at ASC NULLS FIRST, observed_root_path ASC
		LIMIT $2 OFFSET $3
	`, folderID, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("listing series root queue rows: %w", err)
	}
	defer rows.Close()

	out := make([]models.SeriesRootMatchQueueEntry, 0)
	for rows.Next() {
		var entry models.SeriesRootMatchQueueEntry
		if err := rows.Scan(
			&entry.MediaFolderID,
			&entry.ObservedRootPath,
			&entry.FirstQueuedAt,
			&entry.AvailableAt,
			&entry.LastAttemptedAt,
			&entry.AttemptCount,
			&entry.LastError,
			&entry.State,
			&entry.FailureKind,
			&entry.FailureDetail,
			&entry.DeterministicAttemptCount,
			&entry.InputFingerprint,
			&entry.MatcherRevision,
			&entry.ParkedAt,
			&entry.UpdatedAt,
		); err != nil {
			return nil, 0, fmt.Errorf("scanning series root queue row: %w", err)
		}
		out = append(out, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterating series root queue rows: %w", err)
	}
	return out, total, nil
}

func (r *SeriesRootMatchQueueRepository) CountByFolder(ctx context.Context, folderID int) (int, error) {
	if err := r.requireConfigured(); err != nil {
		return 0, err
	}
	if err := requirePositiveSeriesQueueID("folder id", folderID); err != nil {
		return 0, err
	}
	var total int
	if err := r.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM series_root_match_queue WHERE media_folder_id = $1
	`, folderID).Scan(&total); err != nil {
		return 0, fmt.Errorf("counting series root queue rows: %w", err)
	}
	return total, nil
}

func (r *SeriesRootMatchQueueRepository) CountStatesByFolder(ctx context.Context, folderID int) (int, int, error) {
	if err := r.requireConfigured(); err != nil {
		return 0, 0, err
	}
	if err := requirePositiveSeriesQueueID("folder id", folderID); err != nil {
		return 0, 0, err
	}
	var pending, parked int
	if err := r.pool.QueryRow(ctx, `
		SELECT
			COUNT(*) FILTER (WHERE state = 'pending'),
			COUNT(*) FILTER (WHERE state = 'parked')
		FROM series_root_match_queue
		WHERE media_folder_id = $1
	`, folderID).Scan(&pending, &parked); err != nil {
		return 0, 0, fmt.Errorf("counting series queue states: %w", err)
	}
	return pending, parked, nil
}

// CountStatesByFolders returns queue aggregates for every requested library in
// one query. Libraries without rows are omitted from the result map.
func (r *SeriesRootMatchQueueRepository) CountStatesByFolders(ctx context.Context, folderIDs []int) (map[int]MatchQueueStateCounts, error) {
	if err := r.requireConfigured(); err != nil {
		return nil, err
	}
	counts := make(map[int]MatchQueueStateCounts, len(folderIDs))
	if len(folderIDs) == 0 {
		return counts, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT
			media_folder_id,
			COUNT(*) FILTER (WHERE state = 'pending'),
			COUNT(*) FILTER (WHERE state = 'parked')
		FROM series_root_match_queue
		WHERE media_folder_id = ANY($1)
		GROUP BY media_folder_id
	`, folderIDs)
	if err != nil {
		return nil, fmt.Errorf("counting series queue states by folders: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var folderID int
		var count MatchQueueStateCounts
		if err := rows.Scan(&folderID, &count.Pending, &count.Parked); err != nil {
			return nil, fmt.Errorf("scanning series queue state counts: %w", err)
		}
		counts[folderID] = count
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating series queue state counts: %w", err)
	}
	return counts, nil
}

func (r *SeriesRootMatchQueueRepository) CountByFolderAndState(ctx context.Context, folderID int, state string) (int, error) {
	if err := r.requireConfigured(); err != nil {
		return 0, err
	}
	var total int
	if err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM series_root_match_queue WHERE media_folder_id = $1 AND state = $2`, folderID, state).Scan(&total); err != nil {
		return 0, fmt.Errorf("counting series root queue state: %w", err)
	}
	return total, nil
}

func scanSeriesRootJobs(rows pgx.Rows) ([]models.SeriesRootMatchJob, error) {
	jobs := make([]models.SeriesRootMatchJob, 0)
	for rows.Next() {
		var job models.SeriesRootMatchJob
		if err := rows.Scan(
			&job.MediaFolderID,
			&job.ObservedRootPath,
			&job.SampleFilePath,
			&job.ObservedFileCount,
			&job.RerunRequested,
			&job.RepairOnly,
		); err != nil {
			return nil, fmt.Errorf("scanning series root job: %w", err)
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating series root jobs: %w", err)
	}
	return jobs, nil
}

func nullTime(ts time.Time) *time.Time {
	if ts.IsZero() {
		return nil
	}
	return &ts
}

func pathPrefixLike(pathPrefix string) string {
	return pathscope.PrefixLike(pathPrefix)
}

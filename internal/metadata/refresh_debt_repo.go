package metadata

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/models"
)

var ErrRefreshDebtNotFound = errors.New("metadata refresh debt not found")

const metadataRefreshDebtColumns = `target_type, content_id, priority, reason_mask, next_refresh_at,
	claimed_at, lease_expires_at, last_attempt_at, last_success_at, attempt_count, last_error, updated_at,
	COALESCE(match_folder_id, 0), COALESCE(match_request_id::text, '')`

const metadataRefreshDebtReturningColumns = `d.target_type, d.content_id, d.priority, d.reason_mask, d.next_refresh_at,
	d.claimed_at, d.lease_expires_at, d.last_attempt_at, d.last_success_at, d.attempt_count, d.last_error, d.updated_at,
	COALESCE(d.match_folder_id, 0), COALESCE(d.match_request_id::text, '')`

// RefreshDebtLeaseDuration is how long a claim on a due refresh debt row lasts.
// A row whose lease expires unsettled can be claimed again by any node.
const RefreshDebtLeaseDuration = 15 * time.Minute

const metadataRefreshAttemptBucketCount = 5

const metadataRefreshAttemptBucketCountsSQL = `
	SELECT
		COUNT(*) FILTER (WHERE attempt_count = 0),
		COUNT(*) FILTER (WHERE attempt_count = 1),
		COUNT(*) FILTER (WHERE attempt_count BETWEEN 2 AND 3),
		COUNT(*) FILTER (WHERE attempt_count BETWEEN 4 AND 7),
		COUNT(*) FILTER (WHERE attempt_count >= 8)
	FROM metadata_refresh_debt
`

var metadataRefreshAttemptBucketLabels = [metadataRefreshAttemptBucketCount]string{
	"0",
	"1",
	"2-3",
	"4-7",
	"8+",
}

const metadataRefreshDebtEnabledAccessPredicate = `(
		(d.target_type = 'item' AND EXISTS (
			SELECT 1
			FROM media_item_libraries mil
			JOIN media_folders folders ON folders.id = mil.media_folder_id
			WHERE mil.content_id = d.content_id
			  AND folders.enabled = TRUE
		))
		OR (d.target_type = 'season' AND EXISTS (
			SELECT 1
			FROM seasons s
			JOIN media_item_libraries mil ON mil.content_id = s.series_id
			JOIN media_folders folders ON folders.id = mil.media_folder_id
			WHERE s.content_id = d.content_id
			  AND folders.enabled = TRUE
		))
		OR (d.target_type = 'episode' AND EXISTS (
			SELECT 1
			FROM episode_libraries el
			JOIN media_folders folders ON folders.id = el.media_folder_id
			WHERE el.episode_id = d.content_id
			  AND folders.enabled = TRUE
		))
	)`

// libraryAsksProviderSQL reports whether the library folders asks a provider at
// a content level, by the rule ResolveChain follows: the level's own entries
// decide, else the legacy unlevelled ones, else the default providers apply. An
// entry of a disabled plugin still counts as an entry but asks nobody.
func libraryAsksProviderSQL(level string) string {
	return `(EXISTS (
				SELECT 1 FROM library_provider_chains c
				JOIN plugin_installations pi ON pi.id = c.plugin_installation_id AND pi.enabled
				WHERE c.media_folder_id = folders.id AND c.enabled
				  AND c.content_level = CASE WHEN EXISTS (
					SELECT 1 FROM library_provider_chains l
					WHERE l.media_folder_id = folders.id AND l.content_level = ` + level + `
				  ) THEN ` + level + ` ELSE '' END
			) OR NOT EXISTS (
				SELECT 1 FROM library_provider_chains c
				WHERE c.media_folder_id = folders.id AND c.content_level IN (` + level + `, '')
			))`
}

// metadataRefreshDebtProvidersPredicate leaves out a target when no library
// that could refresh it asks a provider: its refresh would ask nobody and only
// record a failure. The row stays, so the target is due again once a provider
// is switched on. A saved match is refreshed by its own library alone. A series
// refresh asks the providers of its seasons and episodes too, and a season or
// episode refresh those of both levels, in any library of the series. A trailer
// request is always claimed: settling it hands back the viewer's cooldown slot.
var metadataRefreshDebtProvidersPredicate = `(
		((d.reason_mask & ` + strconv.FormatInt(RefreshDebtReasonTrailersRequested, 10) + `) <> 0 AND ` + metadataRefreshDebtEnabledAccessPredicate + `)
		OR
		(d.target_type = 'item' AND EXISTS (
			SELECT 1
			FROM media_item_libraries mil
			JOIN media_folders folders ON folders.id = mil.media_folder_id
			JOIN media_items mi ON mi.content_id = mil.content_id
			WHERE mil.content_id = d.content_id
			  AND folders.enabled = TRUE
			  AND (d.match_folder_id IS NULL OR folders.id = d.match_folder_id)
			  AND (` + libraryAsksProviderSQL("mi.type") + `
			    OR (mi.type = 'series' AND (` + libraryAsksProviderSQL("'season'") + ` OR ` + libraryAsksProviderSQL("'episode'") + `)))
		))
		OR (d.target_type = 'season' AND EXISTS (
			SELECT 1
			FROM seasons s
			JOIN media_item_libraries mil ON mil.content_id = s.series_id
			JOIN media_folders folders ON folders.id = mil.media_folder_id
			WHERE s.content_id = d.content_id
			  AND folders.enabled = TRUE
			  AND (` + libraryAsksProviderSQL("'season'") + ` OR ` + libraryAsksProviderSQL("'episode'") + `)
		))
		OR (d.target_type = 'episode' AND EXISTS (
			SELECT 1
			FROM episodes e
			JOIN media_item_libraries mil ON mil.content_id = e.series_id
			JOIN media_folders folders ON folders.id = mil.media_folder_id
			WHERE e.content_id = d.content_id
			  AND folders.enabled = TRUE
			  AND EXISTS (
				SELECT 1 FROM episode_libraries el
				JOIN media_folders own ON own.id = el.media_folder_id AND own.enabled
				WHERE el.episode_id = e.content_id
			  )
			  AND (` + libraryAsksProviderSQL("'season'") + ` OR ` + libraryAsksProviderSQL("'episode'") + `)
		))
	)`

const matchFolderAvailable = `(d.match_folder_id IS NULL OR EXISTS (
	SELECT 1 FROM media_item_libraries l JOIN media_folders f ON f.id=l.media_folder_id
	WHERE l.content_id=d.content_id AND l.media_folder_id=d.match_folder_id AND f.enabled
))`

type RefreshDebtRepository struct {
	pool *pgxpool.Pool
}

func NewRefreshDebtRepository(pool *pgxpool.Pool) *RefreshDebtRepository {
	return &RefreshDebtRepository{pool: pool}
}

func (r *RefreshDebtRepository) requireConfigured() error {
	if r == nil || r.pool == nil {
		return errors.New("metadata refresh debt repository is not configured")
	}
	return nil
}

func scanRefreshDebt(row pgx.Row) (*models.MetadataRefreshDebt, error) {
	var debt models.MetadataRefreshDebt
	if err := row.Scan(
		&debt.TargetType,
		&debt.ContentID,
		&debt.Priority,
		&debt.ReasonMask,
		&debt.NextRefreshAt,
		&debt.ClaimedAt,
		&debt.LeaseExpiresAt,
		&debt.LastAttemptAt,
		&debt.LastSuccessAt,
		&debt.AttemptCount,
		&debt.LastError,
		&debt.UpdatedAt,
		&debt.MatchFolderID,
		&debt.MatchRequestID,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrRefreshDebtNotFound
		}
		return nil, fmt.Errorf("scanning metadata refresh debt: %w", err)
	}
	return &debt, nil
}

func scanRefreshDebts(rows pgx.Rows) ([]*models.MetadataRefreshDebt, error) {
	var debts []*models.MetadataRefreshDebt
	for rows.Next() {
		debt, err := scanRefreshDebt(rows)
		if err != nil {
			return nil, err
		}
		debts = append(debts, debt)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating metadata refresh debt rows: %w", err)
	}
	if debts == nil {
		debts = []*models.MetadataRefreshDebt{}
	}
	return debts, nil
}

func (r *RefreshDebtRepository) Get(ctx context.Context, contentID string) (*models.MetadataRefreshDebt, error) {
	return r.GetTarget(ctx, RefreshTargetItem, contentID)
}

func (r *RefreshDebtRepository) GetTarget(ctx context.Context, targetType, contentID string) (*models.MetadataRefreshDebt, error) {
	if err := r.requireConfigured(); err != nil {
		return nil, err
	}
	targetType = NormalizeRefreshTargetType(targetType)
	contentID = strings.TrimSpace(contentID)
	if targetType == "" || contentID == "" {
		return nil, ErrRefreshDebtNotFound
	}

	return scanRefreshDebt(r.pool.QueryRow(ctx, `
		SELECT `+metadataRefreshDebtColumns+`
		FROM metadata_refresh_debt
		WHERE target_type = $1 AND content_id = $2
	`, targetType, contentID))
}

// ErrMatchRefreshPending protects a different library's unresolved match
// on the same destination. Its providers must still be able to finish.
var ErrMatchRefreshPending = errors.New("another library has an outstanding match on this series")

// RecordMatchRefreshTx gives an admin's split a durable recovery path if
// the server stops before Identify finishes. A successful Identify settles
// the debt. A delegated curator's work must never become automatic work.
func RecordMatchRefreshTx(ctx context.Context, tx pgx.Tx, contentID string, folderID int) error {
	if _, delegated := access.MetadataCurationScopeFrom(ctx); delegated {
		return nil
	}
	const recoveryDelay = 5 * time.Minute
	requestID := matchRefreshID(ctx)
	if requestID == nil {
		return errors.New("missing match refresh request ID")
	}
	mask := refreshDebtReasonSavedMatch
	tag, err := tx.Exec(ctx, upsertTargetDebtSQL, RefreshTargetItem, contentID, refreshDebtPriority(mask), mask, time.Now().UTC().Add(recoveryDelay), folderID, requestID)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrMatchRefreshPending
	}
	return err
}

const upsertTargetDebtSQL = `
		INSERT INTO metadata_refresh_debt (
			target_type,
			content_id,
			priority,
			reason_mask,
			next_refresh_at,
			match_folder_id,
			match_request_id,
			updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, NOW())
		ON CONFLICT (target_type, content_id) DO UPDATE SET
			match_folder_id = COALESCE(EXCLUDED.match_folder_id, metadata_refresh_debt.match_folder_id),
			match_request_id = COALESCE(EXCLUDED.match_request_id, metadata_refresh_debt.match_request_id),
			priority = GREATEST(metadata_refresh_debt.priority, EXCLUDED.priority),
			reason_mask = metadata_refresh_debt.reason_mask | EXCLUDED.reason_mask,
			-- A new choice supersedes the previous claim. Give its synchronous
			-- Identify time to finish before a worker can take the new request.
			claimed_at = CASE WHEN EXCLUDED.match_request_id IS NULL THEN metadata_refresh_debt.claimed_at END,
			lease_expires_at = CASE WHEN EXCLUDED.match_request_id IS NULL THEN metadata_refresh_debt.lease_expires_at END,
			next_refresh_at = CASE WHEN EXCLUDED.match_request_id IS NOT NULL THEN EXCLUDED.next_refresh_at
				ELSE LEAST(metadata_refresh_debt.next_refresh_at, EXCLUDED.next_refresh_at) END,
			updated_at = NOW()
		WHERE EXCLUDED.match_folder_id IS NULL OR metadata_refresh_debt.match_folder_id IS NULL
		   OR metadata_refresh_debt.match_folder_id = EXCLUDED.match_folder_id
		   OR NOT EXISTS (
				SELECT 1 FROM media_item_libraries l JOIN media_folders f ON f.id=l.media_folder_id
				WHERE l.content_id=metadata_refresh_debt.content_id
				  AND l.media_folder_id=metadata_refresh_debt.match_folder_id AND f.enabled
		   )
	`

func (r *RefreshDebtRepository) RequestDue(
	ctx context.Context,
	targetType string,
	contentID string,
	priority int,
	reasonMask int64,
	nextRefreshAt time.Time,
	cooldown time.Duration,
) error {
	return r.RequestDueMany(ctx, targetType, []string{contentID}, priority, reasonMask, nextRefreshAt, cooldown)
}

// RequestDueMany is RequestDue for several targets of one type, in one
// statement.
func (r *RefreshDebtRepository) RequestDueMany(
	ctx context.Context,
	targetType string,
	contentIDs []string,
	priority int,
	reasonMask int64,
	nextRefreshAt time.Time,
	cooldown time.Duration,
) error {
	if err := r.requireConfigured(); err != nil {
		return err
	}
	targetType = NormalizeRefreshTargetType(targetType)
	ids := make([]string, 0, len(contentIDs))
	for _, id := range contentIDs {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}
	if targetType == "" || len(ids) == 0 || reasonMask == 0 {
		return nil
	}
	if cooldown < 0 {
		cooldown = 0
	}

	_, err := r.pool.Exec(ctx, `
		INSERT INTO metadata_refresh_debt (
			target_type,
			content_id,
			priority,
			reason_mask,
			next_refresh_at,
			updated_at
		)
		SELECT DISTINCT $1, id, $3::integer, $4::bigint, $5::timestamptz, NOW()
		FROM unnest($2::text[]) AS id
		ON CONFLICT (target_type, content_id) DO UPDATE SET
			priority = GREATEST(metadata_refresh_debt.priority, EXCLUDED.priority),
			reason_mask = metadata_refresh_debt.reason_mask | EXCLUDED.reason_mask,
			next_refresh_at = CASE
				WHEN metadata_refresh_debt.lease_expires_at IS NOT NULL
				 AND metadata_refresh_debt.lease_expires_at >= NOW()
					THEN metadata_refresh_debt.next_refresh_at
				WHEN metadata_refresh_debt.last_attempt_at IS NOT NULL
				 AND metadata_refresh_debt.last_attempt_at > NOW() - $6::interval
					THEN metadata_refresh_debt.next_refresh_at
				WHEN metadata_refresh_debt.last_success_at IS NOT NULL
				 AND metadata_refresh_debt.last_success_at > NOW() - $6::interval
					THEN metadata_refresh_debt.next_refresh_at
				ELSE LEAST(metadata_refresh_debt.next_refresh_at, EXCLUDED.next_refresh_at)
			END,
			updated_at = NOW()
	`, targetType, ids, priority, reasonMask, nextRefreshAt.UTC(), intervalLiteral(cooldown))
	if err != nil {
		return fmt.Errorf("requesting due metadata refresh debt: %w", err)
	}
	return nil
}

func (r *RefreshDebtRepository) ClaimDue(ctx context.Context, limit int) ([]*models.MetadataRefreshDebt, error) {
	if err := r.requireConfigured(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return []*models.MetadataRefreshDebt{}, nil
	}

	rows, err := r.pool.Query(ctx, `
		WITH due AS (
			SELECT d.target_type, d.content_id
			FROM metadata_refresh_debt d
			WHERE d.next_refresh_at <= NOW()
			  AND (d.lease_expires_at IS NULL OR d.lease_expires_at < NOW())
			  AND `+metadataRefreshDebtProvidersPredicate+`
			  AND `+matchFolderAvailable+`
			ORDER BY d.priority DESC, d.next_refresh_at ASC, d.updated_at ASC
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		)
		UPDATE metadata_refresh_debt d
		SET claimed_at = NOW(),
			lease_expires_at = NOW() + $2::interval,
			last_attempt_at = NOW(),
			attempt_count = d.attempt_count + 1,
			updated_at = NOW()
		FROM due
		WHERE d.target_type = due.target_type
		  AND d.content_id = due.content_id
		RETURNING `+metadataRefreshDebtReturningColumns, limit, intervalLiteral(RefreshDebtLeaseDuration))
	if err != nil {
		return nil, fmt.Errorf("claiming due metadata refresh debt: %w", err)
	}
	defer rows.Close()

	return scanRefreshDebts(rows)
}

// RenewClaims extends the leases of rows still held by the claims described by
// targetTypes, contentIDs, and claimedAts (parallel slices, as ClaimDue
// returned them). A row that was settled, deleted, or claimed again since keeps
// its state, so a renewal never takes over another claim.
func (r *RefreshDebtRepository) RenewClaims(ctx context.Context, targetTypes, contentIDs []string, claimedAts []time.Time) error {
	if len(targetTypes) != len(contentIDs) || len(targetTypes) != len(claimedAts) {
		return fmt.Errorf("renewing metadata refresh debt claims: mismatched target lists")
	}
	if len(targetTypes) == 0 {
		return nil
	}
	if err := r.requireConfigured(); err != nil {
		return err
	}
	claimed := make([]time.Time, len(claimedAts))
	for i, at := range claimedAts {
		claimed[i] = at.UTC()
	}
	_, err := r.pool.Exec(ctx, `
		UPDATE metadata_refresh_debt d
		SET lease_expires_at = NOW() + $4::interval
		FROM unnest($1::text[], $2::text[], $3::timestamptz[]) AS held(target_type, content_id, claimed_at)
		WHERE d.target_type = held.target_type
		  AND d.content_id = held.content_id
		  AND d.claimed_at = held.claimed_at
	`, targetTypes, contentIDs, claimed, intervalLiteral(RefreshDebtLeaseDuration))
	if err != nil {
		return fmt.Errorf("renewing metadata refresh debt claims: %w", err)
	}
	return nil
}

func (r *RefreshDebtRepository) PruneDisabledLibraryDebt(ctx context.Context) error {
	if err := r.requireConfigured(); err != nil {
		return err
	}

	// Losing the library that requested a match must not erase unrelated
	// debt for another enabled library. The two writes affect disjoint rows.
	if _, err := r.pool.Exec(ctx, `
		WITH retained AS (
			UPDATE metadata_refresh_debt d
			SET match_folder_id=NULL, match_request_id=NULL, reason_mask=reason_mask & ~$1::bigint, updated_at=NOW()
			WHERE NOT `+matchFolderAvailable+`
			  AND d.reason_mask <> $1 AND `+metadataRefreshDebtEnabledAccessPredicate+`
		)
		DELETE FROM metadata_refresh_debt d
		WHERE NOT `+metadataRefreshDebtEnabledAccessPredicate+`
		   OR (d.reason_mask = $1 AND NOT `+matchFolderAvailable+`)
	`, refreshDebtReasonSavedMatch); err != nil {
		return fmt.Errorf("pruning disabled-library metadata refresh debt: %w", err)
	}
	return nil
}

func (r *RefreshDebtRepository) DeleteDebt(ctx context.Context, contentID string) error {
	return r.DeleteTargetDebt(ctx, RefreshTargetItem, contentID)
}

func (r *RefreshDebtRepository) DeleteTargetDebt(ctx context.Context, targetType, contentID string) error {
	if err := r.requireConfigured(); err != nil {
		return err
	}
	targetType = NormalizeRefreshTargetType(targetType)
	contentID = strings.TrimSpace(contentID)
	if targetType == "" || contentID == "" {
		return nil
	}

	_, err := r.pool.Exec(ctx, `
		DELETE FROM metadata_refresh_debt
		WHERE target_type = $1 AND content_id = $2
		  AND (match_request_id IS NULL OR match_request_id = $3)
	`, targetType, contentID, matchRefreshID(ctx))
	if err != nil {
		return fmt.Errorf("deleting metadata refresh debt: %w", err)
	}
	return nil
}

// RestartTerminalEpisodeDebt records the episode reason on an existing row.
// It also resets terminal debt to nextRefreshAt with no attempts when the row
// is not due or leased and was last attempted before attemptedBefore. Otherwise
// only the reason changes, so a running refresh retains it when settling core
// metadata. All conditions are evaluated against the current row atomically.
func (r *RefreshDebtRepository) RestartTerminalEpisodeDebt(
	ctx context.Context,
	targetType string,
	contentID string,
	attemptedBefore time.Time,
	nextRefreshAt time.Time,
) error {
	if err := r.requireConfigured(); err != nil {
		return err
	}
	targetType = NormalizeRefreshTargetType(targetType)
	contentID = strings.TrimSpace(contentID)
	if targetType == "" || contentID == "" {
		return nil
	}

	const canRestart = `attempt_count >= $6 AND last_attempt_at < $7
		AND next_refresh_at > NOW()
		AND (lease_expires_at IS NULL OR lease_expires_at < NOW())`
	_, err := r.pool.Exec(ctx, `
		UPDATE metadata_refresh_debt
		SET reason_mask = reason_mask | $3,
			priority = CASE WHEN `+canRestart+` THEN GREATEST(priority, $4) ELSE priority END,
			attempt_count = CASE WHEN `+canRestart+` THEN 0 ELSE attempt_count END,
			next_refresh_at = CASE WHEN `+canRestart+` THEN $5 ELSE next_refresh_at END,
			updated_at = NOW()
		WHERE target_type = $1 AND content_id = $2
		  AND ((reason_mask & $3) = 0 OR (`+canRestart+`))
	`, targetType, contentID, RefreshDebtReasonEpisodeIncomplete, refreshDebtPriority(RefreshDebtReasonEpisodeIncomplete),
		nextRefreshAt.UTC(), refreshDebtEpisodeTerminalAttempts, attemptedBefore.UTC())
	if err != nil {
		return fmt.Errorf("recording terminal episode refresh debt: %w", err)
	}
	return nil
}

// SnapshotEpisodeDebts captures short-lived PostgreSQL row-version tokens before
// the caller reads episode completeness. xmin changes across transactions; ctid
// also changes when a row is rewritten within the same transaction. These tokens
// are only for the current cleanup, never durable row identifiers.
func (r *RefreshDebtRepository) SnapshotEpisodeDebts(ctx context.Context, seriesID string) (map[string]string, error) {
	if err := r.requireConfigured(); err != nil {
		return nil, err
	}
	rows, err := r.pool.Query(ctx, `
		SELECT d.content_id, d.xmin::text || ':' || d.ctid::text
		FROM metadata_refresh_debt d
		JOIN episodes e ON e.content_id = d.content_id
		WHERE d.target_type = 'episode' AND e.series_id = $1
	`, seriesID)
	if err != nil {
		return nil, fmt.Errorf("snapshotting episode metadata refresh debt: %w", err)
	}
	defer rows.Close()
	versions := make(map[string]string)
	for rows.Next() {
		var id, version string
		if err := rows.Scan(&id, &version); err != nil {
			return nil, fmt.Errorf("scanning episode metadata refresh debt version: %w", err)
		}
		versions[id] = version
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating episode metadata refresh debt versions: %w", err)
	}
	return versions, nil
}

// DeleteEpisodeDebts clears only complete episode debt unchanged since the
// snapshot. Keep the version predicate on the DELETE target: PostgreSQL rechecks
// it against the new row version after waiting for a concurrent updater.
func (r *RefreshDebtRepository) DeleteEpisodeDebts(ctx context.Context, contentIDs []string, versions map[string]string) error {
	ids := make([]string, 0, len(contentIDs))
	observedVersions := make([]string, 0, len(contentIDs))
	for _, id := range contentIDs {
		if version, ok := versions[id]; ok {
			ids = append(ids, id)
			observedVersions = append(observedVersions, version)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	if err := r.requireConfigured(); err != nil {
		return err
	}
	_, err := r.pool.Exec(ctx, `
		DELETE FROM metadata_refresh_debt d
		USING unnest($1::text[], $2::text[]) AS observed(content_id, row_version)
		WHERE d.target_type = 'episode' AND d.content_id = observed.content_id
		  AND d.xmin::text || ':' || d.ctid::text = observed.row_version
	`, ids, observedVersions)
	if err != nil {
		return fmt.Errorf("deleting episode metadata refresh debt: %w", err)
	}
	return nil
}

func (r *RefreshDebtRepository) MarkFailure(
	ctx context.Context,
	contentID string,
	priority int,
	reasonMask int64,
	nextRefreshAt time.Time,
	attemptCount int,
	lastError string,
) error {
	return r.MarkTargetFailure(ctx, RefreshTargetItem, contentID, priority, reasonMask, nextRefreshAt, attemptCount, lastError)
}

func (r *RefreshDebtRepository) MarkTargetFailure(
	ctx context.Context,
	targetType string,
	contentID string,
	priority int,
	reasonMask int64,
	nextRefreshAt time.Time,
	attemptCount int,
	lastError string,
) error {
	if err := r.requireConfigured(); err != nil {
		return err
	}
	targetType = NormalizeRefreshTargetType(targetType)
	contentID = strings.TrimSpace(contentID)
	if targetType == "" || contentID == "" || reasonMask == 0 {
		return nil
	}

	// A failed match retries the same request. Its failure is not another
	// reason to refresh through a different library if this one disappears.
	// Keep the original reasons, including any independent work, and never
	// recreate a request that was settled or replaced during the lookup.
	if id := matchRefreshID(ctx); id != nil && targetType == RefreshTargetItem {
		_, err := r.pool.Exec(ctx, `
			UPDATE metadata_refresh_debt
			SET next_refresh_at=$4, claimed_at=NULL, lease_expires_at=NULL,
			    last_attempt_at=NOW(), attempt_count=GREATEST(attempt_count, $5),
			    last_error=$6, updated_at=NOW()
			WHERE target_type=$1 AND content_id=$2 AND match_request_id=$3`,
			targetType, contentID, id, nextRefreshAt.UTC(), attemptCount, strings.TrimSpace(lastError))
		if err != nil {
			return fmt.Errorf("rescheduling saved match: %w", err)
		}
		return nil
	}

	_, err := r.pool.Exec(ctx, `
		INSERT INTO metadata_refresh_debt (
			target_type,
			content_id,
			priority,
			reason_mask,
			next_refresh_at,
			claimed_at,
			lease_expires_at,
			last_attempt_at,
			attempt_count,
			last_error,
			updated_at
		) VALUES ($1, $2, $3, $4, $5, NULL, NULL, NOW(), $6, $7, NOW())
		ON CONFLICT (target_type, content_id) DO UPDATE SET
			priority = EXCLUDED.priority,
			reason_mask = EXCLUDED.reason_mask,
			next_refresh_at = EXCLUDED.next_refresh_at,
			claimed_at = NULL,
			lease_expires_at = NULL,
			last_attempt_at = NOW(),
			attempt_count = GREATEST(metadata_refresh_debt.attempt_count, EXCLUDED.attempt_count),
			last_error = EXCLUDED.last_error,
			updated_at = NOW()
		WHERE metadata_refresh_debt.match_request_id IS NULL
	`, targetType, contentID, priority, reasonMask, nextRefreshAt.UTC(), attemptCount, strings.TrimSpace(lastError))
	if err != nil {
		return fmt.Errorf("marking metadata refresh debt failure: %w", err)
	}
	return nil
}

func (r *RefreshDebtRepository) MarkSuccess(
	ctx context.Context,
	contentID string,
	priority int,
	reasonMask int64,
	nextRefreshAt time.Time,
) error {
	return r.MarkTargetSuccess(ctx, RefreshTargetItem, contentID, priority, reasonMask, nextRefreshAt)
}

func (r *RefreshDebtRepository) MarkTargetSuccess(
	ctx context.Context,
	targetType string,
	contentID string,
	priority int,
	reasonMask int64,
	nextRefreshAt time.Time,
) error {
	if err := r.requireConfigured(); err != nil {
		return err
	}
	targetType = NormalizeRefreshTargetType(targetType)
	contentID = strings.TrimSpace(contentID)
	if targetType == "" || contentID == "" {
		return nil
	}
	if reasonMask == 0 {
		return r.DeleteTargetDebt(ctx, targetType, contentID)
	}

	_, err := r.pool.Exec(ctx, `
		INSERT INTO metadata_refresh_debt (
			target_type,
			content_id,
			priority,
			reason_mask,
			next_refresh_at,
			claimed_at,
			lease_expires_at,
			last_success_at,
			last_error,
			updated_at
		) VALUES ($1, $2, $3, $4, $5, NULL, NULL, NOW(), '', NOW())
		ON CONFLICT (target_type, content_id) DO UPDATE SET
			priority = EXCLUDED.priority,
			reason_mask = EXCLUDED.reason_mask,
			next_refresh_at = EXCLUDED.next_refresh_at,
			claimed_at = NULL,
			lease_expires_at = NULL,
			last_success_at = NOW(),
			match_folder_id = NULL,
			match_request_id = NULL,
			last_error = '',
			updated_at = NOW()
		WHERE metadata_refresh_debt.match_request_id IS NULL OR metadata_refresh_debt.match_request_id = $6
	`, targetType, contentID, priority, reasonMask, nextRefreshAt.UTC(), matchRefreshID(ctx))
	if err != nil {
		return fmt.Errorf("marking metadata refresh debt success: %w", err)
	}
	return nil
}

// RefreshDebtSuccess is one target's debt state for MarkTargetSuccessMany.
type RefreshDebtSuccess struct {
	ContentID     string
	Priority      int
	ReasonMask    int64
	NextRefreshAt time.Time
}

// refreshDebtBatchSize bounds how many targets one batched debt statement
// names, so a series with a very long episode list still sends bounded
// arrays.
const refreshDebtBatchSize = 1000

// GetTargetAttemptCounts returns the attempt count of each listed target that
// has a debt row; targets without one are absent from the map. It is the
// batched form of reading GetTarget for each content ID, one statement per
// refreshDebtBatchSize targets.
func (r *RefreshDebtRepository) GetTargetAttemptCounts(ctx context.Context, targetType string, contentIDs []string) (map[string]int, error) {
	if err := r.requireConfigured(); err != nil {
		return nil, err
	}
	targetType = NormalizeRefreshTargetType(targetType)
	counts := make(map[string]int, len(contentIDs))
	if targetType == "" || len(contentIDs) == 0 {
		return counts, nil
	}
	for chunk := range slices.Chunk(contentIDs, refreshDebtBatchSize) {
		if err := r.readTargetAttemptCounts(ctx, targetType, chunk, counts); err != nil {
			return nil, err
		}
	}
	return counts, nil
}

func (r *RefreshDebtRepository) readTargetAttemptCounts(ctx context.Context, targetType string, contentIDs []string, counts map[string]int) error {
	rows, err := r.pool.Query(ctx, `
		SELECT content_id, attempt_count
		FROM metadata_refresh_debt
		WHERE target_type = $1 AND content_id = ANY($2::text[])
	`, targetType, contentIDs)
	if err != nil {
		return fmt.Errorf("reading metadata refresh debt attempt counts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var attempts int
		if err := rows.Scan(&id, &attempts); err != nil {
			return fmt.Errorf("scanning metadata refresh debt attempt count: %w", err)
		}
		counts[id] = attempts
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating metadata refresh debt attempt counts: %w", err)
	}
	return nil
}

// MarkTargetSuccessMany is MarkTargetSuccess for several targets of one type,
// in one statement per refreshDebtBatchSize targets. Entries with a blank content ID or no reason are skipped
// (MarkTargetSuccess would delete a no-reason row; callers delete those
// through DeleteEpisodeDebts or DeleteTargetDebt). A content ID listed twice
// keeps its last entry.
func (r *RefreshDebtRepository) MarkTargetSuccessMany(ctx context.Context, targetType string, entries []RefreshDebtSuccess) error {
	if err := r.requireConfigured(); err != nil {
		return err
	}
	targetType = NormalizeRefreshTargetType(targetType)
	if targetType == "" || len(entries) == 0 {
		return nil
	}
	last := make(map[string]int, len(entries))
	for i, entry := range entries {
		id := strings.TrimSpace(entry.ContentID)
		if id == "" || entry.ReasonMask == 0 {
			continue
		}
		last[id] = i
	}
	if len(last) == 0 {
		return nil
	}
	ids := make([]string, 0, len(last))
	priorities := make([]int64, 0, len(last))
	reasonMasks := make([]int64, 0, len(last))
	nextRefreshAts := make([]time.Time, 0, len(last))
	for i, entry := range entries {
		id := strings.TrimSpace(entry.ContentID)
		if idx, ok := last[id]; !ok || idx != i {
			continue
		}
		ids = append(ids, id)
		priorities = append(priorities, int64(entry.Priority))
		reasonMasks = append(reasonMasks, entry.ReasonMask)
		nextRefreshAts = append(nextRefreshAts, entry.NextRefreshAt.UTC())
	}

	for start := 0; start < len(ids); start += refreshDebtBatchSize {
		end := min(start+refreshDebtBatchSize, len(ids))
		if err := r.markTargetSuccessBatch(ctx, targetType,
			ids[start:end], priorities[start:end], reasonMasks[start:end], nextRefreshAts[start:end]); err != nil {
			return err
		}
	}
	return nil
}

func (r *RefreshDebtRepository) markTargetSuccessBatch(ctx context.Context, targetType string, ids []string, priorities, reasonMasks []int64, nextRefreshAts []time.Time) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO metadata_refresh_debt (
			target_type,
			content_id,
			priority,
			reason_mask,
			next_refresh_at,
			claimed_at,
			lease_expires_at,
			last_success_at,
			last_error,
			updated_at
		)
		SELECT $1, v.content_id, v.priority::integer, v.reason_mask, v.next_refresh_at, NULL, NULL, NOW(), '', NOW()
		FROM unnest($2::text[], $3::bigint[], $4::bigint[], $5::timestamptz[])
			AS v(content_id, priority, reason_mask, next_refresh_at)
		ON CONFLICT (target_type, content_id) DO UPDATE SET
			priority = EXCLUDED.priority,
			reason_mask = EXCLUDED.reason_mask,
			next_refresh_at = EXCLUDED.next_refresh_at,
			claimed_at = NULL,
			lease_expires_at = NULL,
			last_success_at = NOW(),
			match_folder_id = NULL,
			match_request_id = NULL,
			last_error = '',
			updated_at = NOW()
		WHERE metadata_refresh_debt.match_request_id IS NULL
	`, targetType, ids, priorities, reasonMasks, nextRefreshAts)
	if err != nil {
		return fmt.Errorf("marking metadata refresh debt success: %w", err)
	}
	return nil
}

func buildMetadataRefreshAttemptBuckets(counts [metadataRefreshAttemptBucketCount]int) []models.MetadataRefreshAttemptBucket {
	buckets := make([]models.MetadataRefreshAttemptBucket, 0, metadataRefreshAttemptBucketCount)
	for i, label := range metadataRefreshAttemptBucketLabels {
		buckets = append(buckets, models.MetadataRefreshAttemptBucket{
			Label: label,
			Count: counts[i],
		})
	}
	return buckets
}

func (r *RefreshDebtRepository) GetMetrics(ctx context.Context, sampleLimit int) (*models.MetadataRefreshMetrics, error) {
	if err := r.requireConfigured(); err != nil {
		return nil, err
	}
	if sampleLimit <= 0 {
		sampleLimit = 10
	}

	metrics := &models.MetadataRefreshMetrics{
		ReasonCounts:   []models.MetadataRefreshReasonCount{},
		AttemptBuckets: []models.MetadataRefreshAttemptBucket{},
		DueSamples:     []models.MetadataRefreshDebtSample{},
		RecentErrors:   []models.MetadataRefreshDebtSample{},
	}

	if err := r.pool.QueryRow(ctx, `
		SELECT
			COUNT(*) AS total,
			COUNT(*) FILTER (WHERE next_refresh_at <= NOW() AND `+metadataRefreshDebtProvidersPredicate+`) AS due,
			COUNT(*) FILTER (WHERE lease_expires_at IS NOT NULL AND lease_expires_at >= NOW()) AS leased,
			MIN(next_refresh_at) FILTER (WHERE next_refresh_at <= NOW() AND `+metadataRefreshDebtProvidersPredicate+`) AS oldest_due_at,
			MIN(lease_expires_at) FILTER (WHERE lease_expires_at IS NOT NULL AND lease_expires_at >= NOW()) AS oldest_lease_expires_at
		FROM metadata_refresh_debt d
	`).Scan(
		&metrics.Total,
		&metrics.Due,
		&metrics.Leased,
		&metrics.OldestDueAt,
		&metrics.OldestLeaseExpiresAt,
	); err != nil {
		return nil, fmt.Errorf("querying metadata refresh metrics summary: %w", err)
	}

	reasonDefs := []struct {
		reason string
		mask   int64
	}{
		{reason: "episode_incomplete", mask: RefreshDebtReasonEpisodeIncomplete},
		{reason: "stale_provider_id", mask: RefreshDebtReasonStaleProviderID},
		{reason: "provider_id_incomplete", mask: RefreshDebtReasonProviderIDIncomplete},
		{reason: "refresh_failure", mask: RefreshDebtReasonRefreshFailure},
		{reason: "core_metadata_incomplete", mask: RefreshDebtReasonCoreMetadataIncomplete},
		{reason: "trailers_requested", mask: RefreshDebtReasonTrailersRequested},
		{reason: "provider_artwork", mask: RefreshDebtReasonProviderArtwork},
	}
	for _, def := range reasonDefs {
		var count int
		if err := r.pool.QueryRow(ctx, `
			SELECT COUNT(*)
			FROM metadata_refresh_debt
			WHERE (reason_mask & $1) <> 0
		`, def.mask).Scan(&count); err != nil {
			return nil, fmt.Errorf("querying metadata refresh reason count for %s: %w", def.reason, err)
		}
		metrics.ReasonCounts = append(metrics.ReasonCounts, models.MetadataRefreshReasonCount{
			Reason: def.reason,
			Count:  count,
		})
	}

	var attemptBucketCounts [metadataRefreshAttemptBucketCount]int
	if err := r.pool.QueryRow(ctx, metadataRefreshAttemptBucketCountsSQL).Scan(
		&attemptBucketCounts[0],
		&attemptBucketCounts[1],
		&attemptBucketCounts[2],
		&attemptBucketCounts[3],
		&attemptBucketCounts[4],
	); err != nil {
		return nil, fmt.Errorf("querying metadata refresh attempt buckets: %w", err)
	}
	metrics.AttemptBuckets = buildMetadataRefreshAttemptBuckets(attemptBucketCounts)

	dueSamples, err := r.querySamples(ctx, metadataRefreshDebtSampleSelect+`
		WHERE d.next_refresh_at <= NOW()
		  AND `+metadataRefreshDebtProvidersPredicate+`
		ORDER BY d.priority DESC, d.next_refresh_at ASC, d.updated_at ASC
		LIMIT $1
	`, sampleLimit)
	if err != nil {
		return nil, err
	}
	metrics.DueSamples = dueSamples

	recentErrors, err := r.querySamples(ctx, metadataRefreshDebtSampleSelect+`
		WHERE COALESCE(d.last_error, '') <> ''
		ORDER BY d.updated_at DESC
		LIMIT $1
	`, sampleLimit)
	if err != nil {
		return nil, err
	}
	metrics.RecentErrors = recentErrors

	return metrics, nil
}

// metadataRefreshDebtSampleSelect reads a debt row with its target's own title,
// and for a season or episode the series title and numbers, so a client can
// label the target in its own language.
const metadataRefreshDebtSampleSelect = `
	SELECT
		d.target_type,
		d.content_id,
		COALESCE(CASE d.target_type
			WHEN 'item' THEN mi.title
			WHEN 'season' THEN s.title
			WHEN 'episode' THEN e.title
		END, '') AS title,
		CASE d.target_type
			WHEN 'item' THEN COALESCE(mi.type, '')
			ELSE d.target_type
		END AS type,
		COALESCE(smi.title, emi.title, '') AS series_title,
		COALESCE(s.season_number, e.season_number) AS season_number,
		e.episode_number,
		d.reason_mask,
		d.next_refresh_at,
		d.last_attempt_at,
		d.attempt_count,
		d.last_error
	FROM metadata_refresh_debt d
	LEFT JOIN media_items mi ON d.target_type = 'item' AND mi.content_id = d.content_id
	LEFT JOIN seasons s ON d.target_type = 'season' AND s.content_id = d.content_id
	LEFT JOIN media_items smi ON smi.content_id = s.series_id
	LEFT JOIN episodes e ON d.target_type = 'episode' AND e.content_id = d.content_id
	LEFT JOIN media_items emi ON emi.content_id = e.series_id
`

func (r *RefreshDebtRepository) querySamples(ctx context.Context, query string, limit int) ([]models.MetadataRefreshDebtSample, error) {
	rows, err := r.pool.Query(ctx, query, limit)
	if err != nil {
		return nil, fmt.Errorf("querying metadata refresh debt samples: %w", err)
	}
	defer rows.Close()

	samples := make([]models.MetadataRefreshDebtSample, 0, limit)
	for rows.Next() {
		var sample models.MetadataRefreshDebtSample
		if err := rows.Scan(
			&sample.TargetType,
			&sample.ContentID,
			&sample.Title,
			&sample.Type,
			&sample.SeriesTitle,
			&sample.SeasonNumber,
			&sample.EpisodeNumber,
			&sample.ReasonMask,
			&sample.NextRefreshAt,
			&sample.LastAttemptAt,
			&sample.AttemptCount,
			&sample.LastError,
		); err != nil {
			return nil, fmt.Errorf("scanning metadata refresh debt sample: %w", err)
		}
		samples = append(samples, sample)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating metadata refresh debt samples: %w", err)
	}
	return samples, nil
}

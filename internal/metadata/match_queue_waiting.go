package metadata

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/pathscope"
)

// A title that was searched without a match waits in its queue: an hour, then a
// day, and then parked. A scan leaves it alone, because the same search would
// give the same answer, unless
//
//   - the scan's queue sync found a changed input fingerprint, which wakes the
//     row (match_queue_policy.go),
//   - its NFO or artwork files or its item's provider IDs changed, which that
//     fingerprint does not cover (matchInputDigest),
//   - it has been parked for matchQueueParkedRecheck, since a provider may have
//     added it by now, or
//   - its last attempt failed because a provider was unavailable, and the next
//     one is not already minutes away.

// matchQueueParkedRecheck is how long a parked title waits until a scan looks
// it up again.
const matchQueueParkedRecheck = 7 * 24 * time.Hour

// matchQueueSoon is how far away an attempt may be for a scan to leave it to
// the match task. The first ones after a provider failure are that close, so an
// outage during a scan does not try each new title twice.
const matchQueueSoon = 5 * time.Minute

const waitingMatchBatchSize = 1000

// matchQueueWaitingSQL holds for a row (q) whose title was searched and waits
// for its next attempt. A failure without a decision never got as far as a
// search, so it does not count.
const matchQueueWaitingSQL = `(
		q.lease_token = '' AND NOT q.rerun_requested AND NOT q.lease_forced_rerun
		AND jsonb_typeof(q.failure_detail->'decision') = 'object'
		AND (q.state = 'parked' OR q.available_at > NOW())
	  )`

// waitingMatch is a queued title that waits for its next attempt.
type waitingMatch struct {
	key string
	// overdue is set when a scan tries the title although nothing about it
	// changed.
	overdue bool
	// inputDigest is the matchInputDigest of the last attempt, and the rest is
	// what it takes to compute it again.
	inputDigest string
	files       []string
	folders     []string
	storedIDs   map[string]string
}

// waiting returns the waiting rows of a library that satisfy scope, a condition
// on q and its files mf.
func (q matchQueue) waiting(ctx context.Context, folderID int, scope, pathPrefix string) ([]waitingMatch, error) {
	if err := requirePositiveID("folder id", folderID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(pathPrefix) == "" {
		return nil, errors.New("path prefix is required")
	}
	pathPrefix = filepath.Clean(pathPrefix)
	rows, err := q.pool.Query(ctx, `
		SELECT q.`+q.key+`::text,
		       (q.failure_kind = 'provider_transient' AND q.available_at > NOW() + $4::interval)
		         OR COALESCE(q.parked_at < NOW() - $5::interval, false),
		       COALESCE(q.failure_detail->>'local_digest', ''),
		       COALESCE(ids.stored, '{}'), mf.file_path, COALESCE(l.observed_root_path, ''),
		       COALESCE(mf.group_key_version, 0), COALESCE(mf.content_group_key, ''),
		       COALESCE(l.content_group_count, 0), COALESCE(l.primary_group_key_version, 0), COALESCE(l.primary_content_group_key, '')
		FROM `+q.table+` q
		JOIN media_files mf ON `+q.filesSQL+` AND mf.missing_since IS NULL
		LEFT JOIN observed_media_locations l ON l.media_folder_id = mf.media_folder_id AND l.observed_root_path = mf.observed_root_path
		LEFT JOIN LATERAL (
			SELECT jsonb_object_agg(p.provider, p.provider_id) AS stored
			FROM media_item_provider_ids p
			WHERE p.content_id = mf.content_id
		) ids ON true
		WHERE q.media_folder_id = $1 AND mf.media_folder_id = $1 AND `+scope+`
		  AND `+matchQueueWaitingSQL+`
		ORDER BY q.`+q.key+`, mf.file_path
	`, folderID, pathPrefix, pathscope.PrefixLike(pathPrefix), intervalLiteral(matchQueueSoon), intervalLiteral(matchQueueParkedRecheck))
	if err != nil {
		return nil, fmt.Errorf("listing waiting titles in %s: %w", q.table, err)
	}
	defer rows.Close()
	var waiting []waitingMatch
	for rows.Next() {
		var (
			row          waitingMatch
			storedIDs    map[string]string
			file         string
			location     models.ObservedMediaLocation
			groupVersion int
			groupKey     string
		)
		if err := rows.Scan(&row.key, &row.overdue, &row.inputDigest, &storedIDs, &file, &location.ObservedRootPath, &groupVersion, &groupKey,
			&location.ContentGroupCount, &location.PrimaryGroupKeyVersion, &location.PrimaryContentGroupKey); err != nil {
			return nil, fmt.Errorf("reading waiting titles in %s: %w", q.table, err)
		}
		if len(waiting) == 0 || waiting[len(waiting)-1].key != row.key {
			waiting = append(waiting, row)
		}
		title := &waiting[len(waiting)-1]
		title.files = append(title.files, file)
		if len(title.storedIDs) == 0 {
			// As loadDurableProviderIDs reads them.
			maps.DeleteFunc(storedIDs, func(provider, id string) bool { return id == "" || isEphemeralProviderIDKey(provider) })
			title.storedIDs = storedIDs
		}
		if root := location.ObservedRootPath; root != "" && !slices.Contains(title.folders, root) && usableSidecarLocation(&location, groupVersion, groupKey) {
			title.folders = append(title.folders, root)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading waiting titles in %s: %w", q.table, err)
	}
	return waiting, nil
}

// wakeWaiting makes waiting rows due. A title whose files changed starts its
// attempts over. An overdue one keeps its count, so a parked title parks again
// after one attempt. It returns when it woke them, by the clock that dates their
// attempts.
//
// A row that another worker tried since it was read is woken too: that attempt
// may have read the files as they were before the change.
func (q matchQueue) wakeWaiting(ctx context.Context, folderID int, waiting []waitingMatch) (woken time.Time, err error) {
	for batch := range slices.Chunk(waiting, waitingMatchBatchSize) {
		keys := make([]string, len(batch))
		overdue := make([]bool, len(batch))
		for i, row := range batch {
			keys[i], overdue[i] = row.key, row.overdue
		}
		if err := q.pool.QueryRow(ctx, `
			WITH woken AS (
				UPDATE `+q.table+` q
				SET state = 'pending', parked_at = NULL, available_at = NOW(), updated_at = NOW(),
					deterministic_attempt_count = CASE WHEN due.overdue THEN q.deterministic_attempt_count ELSE 0 END
				FROM unnest($2::text[], $3::boolean[]) AS due(key, overdue)
				WHERE q.media_folder_id = $1 AND q.`+q.key+` = due.key::`+q.keyType+`
				  AND `+matchQueueWaitingSQL+`
			)
			SELECT NOW()`, folderID, keys, overdue).Scan(&woken); err != nil {
			return time.Time{}, fmt.Errorf("waking waiting titles in %s: %w", q.table, err)
		}
	}
	return woken, nil
}

// waitingContentIDs returns the listed items whose every present file waits in
// the queue. It leaves out an item with a locked field, whose title an admin
// may have corrected since the queue searched for it.
func (q matchQueue) waitingContentIDs(ctx context.Context, contentIDs []string) ([]string, error) {
	var waiting []string
	for batch := range slices.Chunk(contentIDs, waitingMatchBatchSize) {
		rows, err := q.pool.Query(ctx, `
			SELECT mf.content_id
			FROM media_files mf
			JOIN media_items mi ON mi.content_id = mf.content_id AND COALESCE(cardinality(mi.locked_fields), 0) = 0
			LEFT JOIN `+q.table+` q ON `+q.filesSQL+`
			WHERE mf.content_id = ANY($1::text[])
			  AND mf.missing_since IS NULL AND mf.extra_id IS NULL
			GROUP BY mf.content_id
			HAVING bool_and(q.media_folder_id IS NOT NULL AND `+matchQueueWaitingSQL+`)
		`, batch)
		if err != nil {
			return nil, fmt.Errorf("listing waiting items in %s: %w", q.table, err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, fmt.Errorf("reading waiting items in %s: %w", q.table, err)
		}
		waiting = append(waiting, ids...)
	}
	return waiting, nil
}

// matchInputDigest sums up what a match takes from outside the queue's input
// fingerprint: the title's NFO and artwork files, and the provider IDs of its
// item, which an admin can edit. It begins with the type the title was matched
// as, which decides which files count and which a group override can force.
func (s *MetadataService) matchInputDigest(ctx context.Context, folderID int, contentType string, files, folders []string, storedIDs map[string]string) (string, error) {
	var sources localSources
	if s.chainRepo != nil || len(s.staticProviders) > 0 {
		var err error
		if sources, err = s.localSidecarProviders(ctx, folderID, providerChainContentLevel(contentType)); err != nil {
			return "", err
		}
	}
	files, folders = compactUniqueFilePaths(files), compactUniqueFilePaths(folders)
	query := SearchQuery{ContentType: contentType, AllGroupFilePaths: files, PrimarySidecarSearchPaths: folders}
	fingerprint, err := itemSidecarFingerprint(ctx, sources, MetadataRequest{
		ContentType: contentType, AllGroupFilePaths: files, PrimarySidecarSearchPaths: folders,
	})
	if err != nil {
		return "", err
	}
	entries := []string{fingerprint, fmt.Sprintf("%v", storedIDs)}
	for _, source := range sources {
		search, ok := source.(SearchProvider)
		if !ok {
			continue
		}
		// The files' contents count as well: a corrected NFO can keep its size
		// and time.
		found, err := search.Search(ctx, query)
		if err != nil {
			return "", err
		}
		for _, result := range found {
			entries = append(entries, fmt.Sprintf("%s\x00%s\x00%d\x00%v", result.Provider, result.Name, result.Year, result.ProviderIDs))
		}
	}
	return contentType + ":" + hashSidecarEntries(entries), nil
}

// failedMatchDigest is the matchInputDigest of a match that req asked for, which
// failed for a queue row that covers files. It is empty, which the next scan
// takes for a change, when the files changed under the match.
func (s *MetadataService) failedMatchDigest(ctx context.Context, folderID int, req ProcessRequest, files []string, decision *MatchDecision) string {
	digest, err := s.matchInputDigest(ctx, folderID, req.Hints.Type, files, req.Hints.PrimarySidecarSearchPaths, decision.storedIDs)
	if err != nil || decision.sidecars.itemChanged(ctx) {
		return ""
	}
	return digest
}

// matchInputsChanged reports whether what a waiting title's match would read
// differs from what its last attempt read. Files that cannot be read prove
// nothing.
func (s *MetadataService) matchInputsChanged(ctx context.Context, folderID int, contentType string, title waitingMatch) bool {
	if matchedAs, _, ok := strings.Cut(title.inputDigest, ":"); ok {
		contentType = matchedAs
	}
	digest, err := s.matchInputDigest(ctx, folderID, contentType, title.files, title.folders, title.storedIDs)
	return err == nil && digest != title.inputDigest
}

// waitingMatchQueue is implemented by both match queues.
type waitingMatchQueue interface {
	waitingInScope(ctx context.Context, folderID int, pathPrefix string) ([]waitingMatch, error)
	wakeWaiting(ctx context.Context, folderID int, waiting []waitingMatch) (time.Time, error)
	waitingContentIDs(ctx context.Context, contentIDs []string) ([]string, error)
}

// titleQueue is a match queue and the type of title it holds.
type titleQueue struct {
	waitingMatchQueue
	contentType string
}

// waitingQueues returns the match queues a library uses.
func (w *MatchWorker) waitingQueues(ctx context.Context, folderID int) ([]titleQueue, error) {
	useSeriesQueue, useMovieQueue, err := w.queueUsageForFolder(ctx, folderID)
	if err != nil {
		return nil, err
	}
	var queues []titleQueue
	if queue, ok := w.seriesClaimer.(waitingMatchQueue); ok && useSeriesQueue {
		queues = append(queues, titleQueue{queue, matchContentTypeSeries})
	}
	if queue, ok := w.movieClaimer.(waitingMatchQueue); ok && useMovieQueue {
		queues = append(queues, titleQueue{queue, matchContentTypeMovie})
	}
	return queues, nil
}

// retryWaitingMatches tries the waiting titles of a subtree that a scan should
// not leave waiting, with the match workers. It returns how many files it
// settled and whether there were any such titles.
func (w *MatchWorker) retryWaitingMatches(ctx context.Context, folderID int, pathPrefix string) (processed int, tried bool, err error) {
	queues, err := w.waitingQueues(ctx, folderID)
	if err != nil {
		return 0, false, err
	}
	var lastWoken time.Time
	for _, queue := range queues {
		woken, err := w.wakeWaitingMatches(ctx, queue, folderID, pathPrefix)
		if err != nil {
			return 0, false, err
		}
		if !woken.IsZero() {
			lastWoken = woken
		}
	}
	if lastWoken.IsZero() {
		return 0, false, nil
	}
	processed, err = w.ProcessAllByFolderAndPathPrefix(ctx, folderID, pathPrefix, lastWoken)
	return processed, true, err
}

// wakeWaitingMatches makes the waiting titles of a subtree due that are overdue
// or whose own files or IDs changed. It returns when it did, or a zero time when
// there were none.
func (w *MatchWorker) wakeWaitingMatches(ctx context.Context, queue titleQueue, folderID int, pathPrefix string) (time.Time, error) {
	waiting, err := queue.waitingInScope(ctx, folderID, pathPrefix)
	if err != nil {
		return time.Time{}, err
	}
	due := waiting[:0]
	for _, title := range waiting {
		if err := ctx.Err(); err != nil {
			return time.Time{}, err
		}
		if title.overdue || w.service.matchInputsChanged(ctx, folderID, queue.contentType, title) {
			due = append(due, title)
		}
	}
	return queue.wakeWaiting(ctx, folderID, due)
}

// waitingItems returns the listed items of a library that one of its match
// queues will come back to by itself. When it cannot tell, it leaves the item
// out, and the scan tries it.
func (w *MatchWorker) waitingItems(ctx context.Context, folderID int, contentIDs []string) map[string]struct{} {
	if len(contentIDs) == 0 {
		return nil
	}
	waiting := make(map[string]struct{})
	queues, err := w.waitingQueues(ctx, folderID)
	for _, queue := range queues {
		var ids []string
		if ids, err = queue.waitingContentIDs(ctx, contentIDs); err != nil {
			break
		}
		for _, id := range ids {
			waiting[id] = struct{}{}
		}
	}
	if err != nil {
		slog.WarnContext(ctx, "metadata: failed to read which unmatched items wait in a match queue; retrying them", "component", "metadata",
			"folder_id", folderID, "error", err)
	}
	return waiting
}

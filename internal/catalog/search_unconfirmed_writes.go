package catalog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// searchSettleTimeout bounds the statement that records what a run's writes
// came to. It runs on a context detached from the run's, so a graceful shutdown
// in the middle of a run still records its outcomes.
const searchSettleTimeout = 10 * time.Second

// The catalog_search_unconfirmed_writes table holds the titles whose last write
// to an index Silo has not seen finish. A title with a row is written in full
// and never skipped: a write that may still apply could undo what a skip leaves
// in place. The rules are in docs/architecture/meilisearch-index.md.
//
// A row's task_uid is the Meilisearch task known to carry the title's only write
// that may still apply, and NULL when it is unknown which writes may still apply.
// In this file a run is one round of the sync task (syncPendingRoundLocked).

// searchIndexSession is the database session that holds the search index
// maintenance lock (pglock.Lock.Conn).
type searchIndexSession interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// PinnedTitles returns the titles of contentIDs that have a row for the index.
func (r *SearchIndexEventRepository) PinnedTitles(ctx context.Context, provider, indexUID string, contentIDs []string) (map[string]struct{}, error) {
	pinned := map[string]struct{}{}
	if r == nil || r.pool == nil || len(contentIDs) == 0 {
		return pinned, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT content_id
		FROM catalog_search_unconfirmed_writes
		WHERE provider = $1
		  AND index_uid = $2
		  AND content_id = ANY($3::text[])
	`, provider, indexUID, contentIDs)
	if err != nil {
		return nil, fmt.Errorf("read unconfirmed catalog search writes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var contentID string
		if err := rows.Scan(&contentID); err != nil {
			return nil, fmt.Errorf("scan unconfirmed catalog search write: %w", err)
		}
		pinned[contentID] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read unconfirmed catalog search writes: %w", err)
	}
	return pinned, nil
}

// priorWrite is what a title's row held before a run replaced it: no taskUID
// means an earlier run left the row with its writes of unknown fate.
type priorWrite struct {
	taskUID *int64
}

// MarkUnconfirmedWrites gives every title of contentIDs a row with no task UID
// and returns what each row held before: a title with no earlier row is absent
// from the result. The one statement reads and replaces in the same snapshot, and
// the caller commits it before the first HTTP call of its run, so a crash or a
// failed settle leaves a title pinned, never skippable. A write of this run may
// apply after an earlier write the row named, so the earlier task no longer
// speaks for the title.
//
// It runs on session, the one holding the maintenance lock, as
// SettleUnconfirmedWrites does: a run whose lock session ended no longer owns
// the rows, and another server's run may already have marked them for a write
// of its own.
func (r *SearchIndexEventRepository) MarkUnconfirmedWrites(ctx context.Context, session searchIndexSession, provider, indexUID string, contentIDs []string) (map[string]priorWrite, error) {
	if len(contentIDs) == 0 {
		return nil, nil
	}
	rows, err := session.Query(ctx, `
		WITH prior AS (
			SELECT content_id, task_uid
			FROM catalog_search_unconfirmed_writes
			WHERE provider = $1
			  AND index_uid = $2
			  AND content_id = ANY($3::text[])
		), marked AS (
			INSERT INTO catalog_search_unconfirmed_writes AS w (provider, index_uid, content_id)
			SELECT $1::text, $2::text, unnest($3::text[])
			ON CONFLICT (provider, index_uid, content_id)
			DO UPDATE SET task_uid = NULL WHERE w.task_uid IS NOT NULL
		)
		SELECT content_id, task_uid FROM prior
	`, provider, indexUID, contentIDs)
	if err != nil {
		return nil, fmt.Errorf("record unconfirmed catalog search writes: %w", err)
	}
	defer rows.Close()
	prior := map[string]priorWrite{}
	for rows.Next() {
		var contentID string
		var taskUID *int64
		if err := rows.Scan(&contentID, &taskUID); err != nil {
			return nil, fmt.Errorf("scan recorded catalog search write: %w", err)
		}
		prior[contentID] = priorWrite{taskUID: taskUID}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("record unconfirmed catalog search writes: %w", err)
	}
	return prior, nil
}

// unconfirmedSettle is what one run's outcomes do to the rows it marked: delete
// the rows in remove and give each title in setTask its task UID. Every other
// marked row stays without a UID.
type unconfirmedSettle struct {
	remove  []string
	setTask map[string]int64
}

// SettleUnconfirmedWrites applies a run's settle in one statement on session,
// the one holding the maintenance lock. If that session ended, the statement
// fails and the rows stay without a task UID.
func (r *SearchIndexEventRepository) SettleUnconfirmedWrites(ctx context.Context, session searchIndexSession, provider, indexUID string, settle unconfirmedSettle) error {
	if len(settle.remove) == 0 && len(settle.setTask) == 0 {
		return nil
	}
	ids := make([]string, 0, len(settle.setTask))
	uids := make([]int64, 0, len(settle.setTask))
	for id, uid := range settle.setTask {
		ids = append(ids, id)
		uids = append(uids, uid)
	}
	_, err := session.Exec(ctx, `
		WITH removed AS (
			DELETE FROM catalog_search_unconfirmed_writes
			WHERE provider = $1
			  AND index_uid = $2
			  AND content_id = ANY($3::text[])
		)
		UPDATE catalog_search_unconfirmed_writes AS w
		SET task_uid = s.task_uid
		FROM unnest($4::text[], $5::bigint[]) AS s(content_id, task_uid)
		WHERE w.provider = $1
		  AND w.index_uid = $2
		  AND w.content_id = s.content_id
	`, provider, indexUID, settle.remove, ids, uids)
	if err != nil {
		return fmt.Errorf("settle unconfirmed catalog search writes: %w", err)
	}
	return nil
}

// UnconfirmedTaskUIDs returns the distinct task UIDs the index's rows hold.
func (r *SearchIndexEventRepository) UnconfirmedTaskUIDs(ctx context.Context, provider, indexUID string) ([]int64, error) {
	if r == nil || r.pool == nil {
		return nil, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT DISTINCT task_uid
		FROM catalog_search_unconfirmed_writes
		WHERE provider = $1
		  AND index_uid = $2
		  AND task_uid IS NOT NULL
		ORDER BY task_uid
	`, provider, indexUID)
	if err != nil {
		return nil, fmt.Errorf("read unconfirmed catalog search tasks: %w", err)
	}
	defer rows.Close()
	var uids []int64
	for rows.Next() {
		var uid int64
		if err := rows.Scan(&uid); err != nil {
			return nil, fmt.Errorf("scan unconfirmed catalog search task: %w", err)
		}
		uids = append(uids, uid)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read unconfirmed catalog search tasks: %w", err)
	}
	return uids, nil
}

// ClearUnconfirmedTask deletes the rows whose only possibly pending task is
// taskUID.
func (r *SearchIndexEventRepository) ClearUnconfirmedTask(ctx context.Context, provider, indexUID string, taskUID int64) error {
	if r == nil || r.pool == nil {
		return nil
	}
	if _, err := r.pool.Exec(ctx, `
		DELETE FROM catalog_search_unconfirmed_writes
		WHERE provider = $1
		  AND index_uid = $2
		  AND task_uid = $3
	`, provider, indexUID, taskUID); err != nil {
		return fmt.Errorf("clear unconfirmed catalog search task %d: %w", taskUID, err)
	}
	return nil
}

// searchWriteOutcome is what a run knows about a write it sent.
type searchWriteOutcome uint8

const (
	// searchWriteFinished: Meilisearch finished the task (any final status),
	// refused the request with an error code, or the request never left the
	// process. No write of the run can still apply. It is the zero value, which
	// a request the run never reached keeps.
	searchWriteFinished searchWriteOutcome = iota
	// searchWriteRegistered: a task UID came back, then polling failed or timed
	// out. The write may still apply.
	searchWriteRegistered
	// searchWriteUnknown: the request may or may not have registered a task.
	searchWriteUnknown
)

func (o searchWriteOutcome) String() string {
	switch o {
	case searchWriteRegistered:
		return "registered"
	case searchWriteUnknown:
		return "unknown"
	default:
		return "finished"
	}
}

// searchWriteTracker collects what a run learns about each title it writes, and
// turns it into the statement that settles the run's rows.
type searchWriteTracker struct {
	prior    map[string]priorWrite
	outcomes map[string]searchWriteResult
}

type searchWriteResult struct {
	outcome searchWriteOutcome
	taskUID int64
}

// newSearchWriteTracker starts every title as finished, which is what a title
// whose request the run never reached stays: nothing of the run can apply.
func newSearchWriteTracker(prior map[string]priorWrite) *searchWriteTracker {
	return &searchWriteTracker{prior: prior, outcomes: map[string]searchWriteResult{}}
}

func (t *searchWriteTracker) record(titles []string, outcome searchWriteOutcome, taskUID int64) {
	for _, title := range titles {
		t.outcomes[title] = searchWriteResult{outcome: outcome, taskUID: taskUID}
	}
}

// settle turns the outcomes into what the marked rows become. A title whose
// outcome is unknown, or whose earlier row was already unknown, stays without a
// task UID, and so does a title whose earlier task and new task both may still
// apply: with two writes in flight the row names neither.
//
//	earlier row   finished              registered(v)   unknown
//	none          row deleted           task v          no task
//	task u        task u (restored)     no task         no task
//	no task       no task               no task         no task
func (t *searchWriteTracker) settle(titles []string) unconfirmedSettle {
	settle := unconfirmedSettle{setTask: map[string]int64{}}
	for _, title := range titles {
		prior, hadRow := t.prior[title]
		result := t.outcomes[title]
		switch {
		case result.outcome == searchWriteFinished && !hadRow:
			settle.remove = append(settle.remove, title)
		case result.outcome == searchWriteFinished && prior.taskUID != nil:
			settle.setTask[title] = *prior.taskUID
		case result.outcome == searchWriteRegistered && !hadRow:
			settle.setTask[title] = result.taskUID
		}
	}
	return settle
}

// send runs one request that writes titles and waits for its task, and records
// the outcome the failure it returns, if any, leaves the titles in.
func (t *searchWriteTracker) send(ctx context.Context, client *meilisearchClient, titles []string, request func() (meilisearchTaskRef, error)) error {
	ref, err := request()
	if err != nil {
		t.record(titles, classifySearchSendError(ctx, err), 0)
		return err
	}
	if err := client.WaitTask(ctx, ref); err != nil {
		if _, finished := errors.AsType[*meilisearchTaskFinishedError](err); !finished && ref.hasTask {
			t.record(titles, searchWriteRegistered, ref.uid)
		} else {
			t.record(titles, searchWriteFinished, 0)
		}
		return err
	}
	t.record(titles, searchWriteFinished, 0)
	return nil
}

// classifySearchSendError says what a failed write request leaves behind.
//
// Refused: Meilisearch answered with an error code, or the connection was never
// made, so nothing applies. Unknown: anything else, including a timeout or reset
// after the connection opened, a non-2xx answer without a code (a proxy's 502 or
// 504), a 2xx answer whose task UID does not decode, and a canceled context.
func classifySearchSendError(ctx context.Context, err error) searchWriteOutcome {
	if ctx.Err() != nil {
		return searchWriteUnknown
	}
	if httpErr, ok := errors.AsType[*meilisearchHTTPError](err); ok {
		if strings.TrimSpace(httpErr.Code) != "" {
			return searchWriteFinished
		}
		return searchWriteUnknown
	}
	if opErr, ok := errors.AsType[*net.OpError](err); ok && opErr.Op == "dial" {
		return searchWriteFinished
	}
	return searchWriteUnknown
}

// isMeilisearchErrorCode reports whether err is a Meilisearch error response
// that carries code. A bare status, as a proxy gives, does not count.
func isMeilisearchErrorCode(err error, code string) bool {
	httpErr, ok := errors.AsType[*meilisearchHTTPError](err)
	return ok && strings.EqualFold(strings.TrimSpace(httpErr.Code), code)
}

// resolveUnconfirmedTasks asks Meilisearch about each task UID the index's rows
// hold and deletes the rows of a task that finished. Meilisearch deletes only
// finished tasks, so task_not_found means the task finished too. A failed lookup
// leaves its rows, and the next run asks again.
func (i *CatalogSearchIndexer) resolveUnconfirmedTasks(ctx context.Context, client *meilisearchClient, indexUID string) error {
	uids, err := i.events.UnconfirmedTaskUIDs(ctx, SearchProviderMeilisearch, indexUID)
	if err != nil {
		return err
	}
	for _, uid := range uids {
		task, err := client.GetTask(ctx, uid)
		switch {
		case err == nil && !meilisearchTaskIsFinished(task.Status):
			continue
		case err != nil && !isMeilisearchErrorCode(err, "task_not_found"):
			if ctx.Err() != nil {
				return ctx.Err()
			}
			slog.WarnContext(ctx, "catalog search: could not look up an unconfirmed write's task; its titles are sent in full until a later run does",
				"component", "catalog", "index", indexUID, "task", uid, "err", err)
			continue
		}
		if err := i.events.ClearUnconfirmedTask(ctx, SearchProviderMeilisearch, indexUID, uid); err != nil {
			return err
		}
	}
	return nil
}

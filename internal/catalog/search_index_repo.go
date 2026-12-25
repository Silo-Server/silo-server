package catalog

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database"
)

const (
	SearchIndexEventUpsert = "upsert"
	SearchIndexEventDelete = "delete"
	SearchIndexEventRename = "rename"

	searchIndexMaintenanceLockID int64 = 0x53494c4f5345531
	searchIndexEventMaxAttempts        = 10
)

type SearchIndexEvent struct {
	ID                int64
	Provider          string
	Action            string
	ContentID         string
	PreviousContentID string
	Attempts          int
	CreatedAt         time.Time
}

type SearchIndexState struct {
	Provider             string
	ActiveIndexUID       string
	SchemaVersion        int
	DocumentCount        int
	LastRebuildAt        *time.Time
	LastSyncAt           *time.Time
	LastProcessedEventID int64
	UpdatedAt            time.Time
	// SettingsFingerprint is catalogSearchMeilisearchSettingsFingerprint as of
	// the last rebuild or in-place settings update of the active index; empty
	// when unknown, which the sync task treats as different.
	SettingsFingerprint string
}

type SearchIndexEventRepository struct {
	pool                *pgxpool.Pool
	activeProvider      string
	activeProviderKnown bool
}

func NewSearchIndexEventRepository(pool *pgxpool.Pool) *SearchIndexEventRepository {
	return &SearchIndexEventRepository{pool: pool}
}

func (r *SearchIndexEventRepository) WithActiveProvider(provider string) *SearchIndexEventRepository {
	if r == nil {
		return nil
	}
	provider = normalizeCatalogSearchProvider(provider)
	if provider == "" {
		provider = SearchProviderPostgres
	}
	r.activeProvider = provider
	r.activeProviderKnown = true
	return r
}

// enqueueKnownDisabled reports, without a query, that enqueues on ctx are
// no-ops: the repository, the process latch, or ctx's provider memo already
// resolved a provider other than Meilisearch. A write that queues no event can
// then skip the transaction it would otherwise share with the event.
func (r *SearchIndexEventRepository) enqueueKnownDisabled(ctx context.Context) bool {
	if r == nil {
		return false
	}
	if r.activeProviderKnown {
		return r.activeProvider != SearchProviderMeilisearch
	}
	if provider, ok := globalActiveSearchProvider.Load().(string); ok {
		return provider != SearchProviderMeilisearch
	}
	enabled, known := searchIndexProviderMemoFrom(ctx).load()
	return known && !enabled
}

// globalActiveSearchProvider latches the resolved catalog search provider for
// the process. catalog.search.provider is restart-keyed, so the value cannot
// change while the process runs; latching it lets the package-level
// EnqueueSearchIndex* helpers (used from metadata, scanner, catalogseed, ...)
// decide enqueue-or-skip without re-querying server_settings inside every
// write transaction. Unset (early bootstrap, unit tests) falls back to the
// settings query.
var globalActiveSearchProvider atomic.Value // string

// SetActiveSearchIndexProvider records the provider resolved at startup.
// Called from server wiring after the catalog search service is constructed.
func SetActiveSearchIndexProvider(provider string) {
	provider = normalizeCatalogSearchProvider(provider)
	if provider == "" {
		provider = SearchProviderPostgres
	}
	globalActiveSearchProvider.Store(provider)
}

// searchIndexProviderMemo remembers the settings lookup that shouldEnqueue
// falls back to while the process provider is unlatched, for one bounded unit
// of work. Without it a match batch re-reads server_settings, inside a
// savepoint, in every write transaction that queues a search event.
type searchIndexProviderMemo struct {
	state atomic.Int32
}

const (
	searchIndexMemoUnknown int32 = iota
	searchIndexMemoDisabled
	searchIndexMemoEnabled
)

type searchIndexProviderMemoKey struct{}

// searchIndexProviderMemoFrom returns ctx's memo, or nil.
func searchIndexProviderMemoFrom(ctx context.Context) *searchIndexProviderMemo {
	memo, _ := ctx.Value(searchIndexProviderMemoKey{}).(*searchIndexProviderMemo)
	return memo
}

// load reports the remembered provider check; known is false until a lookup
// is stored. A nil memo knows nothing.
func (m *searchIndexProviderMemo) load() (enabled, known bool) {
	if m == nil {
		return false, false
	}
	state := m.state.Load()
	return state == searchIndexMemoEnabled, state != searchIndexMemoUnknown
}

func (m *searchIndexProviderMemo) store(enabled bool) {
	state := searchIndexMemoDisabled
	if enabled {
		state = searchIndexMemoEnabled
	}
	m.state.Store(state)
}

// WithSearchIndexProviderMemo returns a context whose search-event enqueues
// share one catalog.search.provider lookup. Scope it to a unit of work, such
// as one match batch: the memo never expires, and a setting written after the
// first lookup is not seen until the next unit. The setting is restart-keyed,
// so that only matters before SetActiveSearchIndexProvider latches it. A
// context that already carries a memo is returned as is.
func WithSearchIndexProviderMemo(ctx context.Context) context.Context {
	if searchIndexProviderMemoFrom(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, searchIndexProviderMemoKey{}, &searchIndexProviderMemo{})
}

// WithResolvedSearchIndexProvider is WithSearchIndexProviderMemo with the
// lookup done now, on querier, so the unit's first writes can already skip
// the transaction an event would need. It queries nothing when the provider
// is latched or the memo is already resolved; a failed lookup leaves the memo
// to the first enqueue.
func WithResolvedSearchIndexProvider(ctx context.Context, querier searchIndexProviderQuerier) context.Context {
	ctx = WithSearchIndexProviderMemo(ctx)
	if _, latched := globalActiveSearchProvider.Load().(string); latched || querier == nil {
		return ctx
	}
	memo := searchIndexProviderMemoFrom(ctx)
	if _, known := memo.load(); known {
		return ctx
	}
	enabled, err := querySearchIndexProviderEnabled(ctx, querier)
	if isSearchIndexSchemaUnavailable(err) {
		enabled, err = false, nil
	}
	if err == nil {
		memo.store(enabled)
	}
	return ctx
}

func (r *SearchIndexEventRepository) EnqueueUpsert(ctx context.Context, execer itemExecer, contentID string) error {
	return r.enqueue(ctx, execer, SearchProviderMeilisearch, SearchIndexEventUpsert, contentID, "")
}

func (r *SearchIndexEventRepository) EnqueueUpserts(ctx context.Context, execer itemExecer, contentIDs []string) error {
	if r == nil || execer == nil {
		return nil
	}
	contentIDs = compactNonEmptyStrings(contentIDs)
	if len(contentIDs) == 0 {
		return nil
	}
	if ok, err := r.shouldEnqueue(ctx, execer); err != nil || !ok {
		return err
	}
	err := execSearchIndexEventInsert(ctx, execer, `
		INSERT INTO catalog_search_index_events (provider, action, content_id, previous_content_id)
		SELECT $1, $2, ids.content_id, ''
		FROM unnest($3::text[]) AS ids(content_id)
	`, SearchProviderMeilisearch, SearchIndexEventUpsert, contentIDs)
	return err
}

func (r *SearchIndexEventRepository) EnqueueDelete(ctx context.Context, execer itemExecer, contentID string) error {
	return r.enqueue(ctx, execer, SearchProviderMeilisearch, SearchIndexEventDelete, contentID, "")
}

func (r *SearchIndexEventRepository) EnqueueDeletes(ctx context.Context, execer itemExecer, contentIDs []string) error {
	if r == nil || execer == nil {
		return nil
	}
	contentIDs = compactNonEmptyStrings(contentIDs)
	if len(contentIDs) == 0 {
		return nil
	}
	if ok, err := r.shouldEnqueue(ctx, execer); err != nil || !ok {
		return err
	}
	err := execSearchIndexEventInsert(ctx, execer, `
		INSERT INTO catalog_search_index_events (provider, action, content_id, previous_content_id)
		SELECT $1, $2, ids.content_id, ''
		FROM unnest($3::text[]) AS ids(content_id)
	`, SearchProviderMeilisearch, SearchIndexEventDelete, contentIDs)
	return err
}

func (r *SearchIndexEventRepository) EnqueueRename(ctx context.Context, execer itemExecer, previousContentID, contentID string) error {
	return r.enqueue(ctx, execer, SearchProviderMeilisearch, SearchIndexEventRename, contentID, previousContentID)
}

func (r *SearchIndexEventRepository) enqueue(ctx context.Context, execer itemExecer, provider, action, contentID, previousContentID string) error {
	if r == nil || execer == nil {
		return nil
	}
	contentID = strings.TrimSpace(contentID)
	previousContentID = strings.TrimSpace(previousContentID)
	if contentID == "" {
		return nil
	}
	if ok, err := r.shouldEnqueue(ctx, execer); err != nil || !ok {
		return err
	}
	err := execSearchIndexEventInsert(ctx, execer, `
		INSERT INTO catalog_search_index_events (provider, action, content_id, previous_content_id)
		VALUES ($1, $2, $3, $4)
	`, provider, action, contentID, previousContentID)
	return err
}

func (r *SearchIndexEventRepository) shouldEnqueue(ctx context.Context, execer itemExecer) (bool, error) {
	if r == nil || execer == nil {
		return false, nil
	}
	if r.activeProviderKnown {
		return r.activeProvider == SearchProviderMeilisearch, nil
	}
	if provider, ok := globalActiveSearchProvider.Load().(string); ok {
		return provider == SearchProviderMeilisearch, nil
	}
	memo := searchIndexProviderMemoFrom(ctx)
	if enabled, known := memo.load(); known {
		return enabled, nil
	}
	enabled, err := searchIndexProviderEnabled(ctx, execer)
	if err == nil && memo != nil {
		if _, queried := execer.(searchIndexProviderQuerier); queried {
			memo.store(enabled)
		}
	}
	return enabled, err
}

type searchIndexProviderQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func searchIndexProviderEnabled(ctx context.Context, execer itemExecer) (bool, error) {
	querier, ok := execer.(searchIndexProviderQuerier)
	if !ok {
		return true, nil
	}
	if tx, ok := execer.(pgx.Tx); ok {
		return searchIndexProviderEnabledTx(ctx, tx)
	}
	enabled, err := querySearchIndexProviderEnabled(ctx, querier)
	if isSearchIndexSchemaUnavailable(err) {
		return false, nil
	}
	return enabled, err
}

func searchIndexProviderEnabledTx(ctx context.Context, tx pgx.Tx) (bool, error) {
	if _, err := tx.Exec(ctx, "SAVEPOINT catalog_search_index_provider_check"); err != nil {
		return false, err
	}
	enabled, err := querySearchIndexProviderEnabled(ctx, tx)
	if err == nil {
		if _, releaseErr := tx.Exec(ctx, "RELEASE SAVEPOINT catalog_search_index_provider_check"); releaseErr != nil {
			return false, releaseErr
		}
		return enabled, nil
	}
	if rollbackErr := rollbackSearchIndexSavepoint(ctx, tx, "catalog_search_index_provider_check"); rollbackErr != nil {
		return false, rollbackErr
	}
	if isSearchIndexSchemaUnavailable(err) {
		return false, nil
	}
	return false, err
}

func querySearchIndexProviderEnabled(ctx context.Context, querier searchIndexProviderQuerier) (bool, error) {
	var enabled bool
	err := querier.QueryRow(ctx, `
		SELECT lower(COALESCE(
			(SELECT value FROM server_settings WHERE key = $1),
			$2
		)) = $3
	`, SearchSettingProvider, SearchProviderPostgres, SearchProviderMeilisearch).Scan(&enabled)
	return enabled, err
}

func execSearchIndexEventInsert(ctx context.Context, execer itemExecer, sql string, args ...any) error {
	if tx, ok := execer.(pgx.Tx); ok {
		return execSearchIndexEventInsertTx(ctx, tx, sql, args...)
	}
	_, err := execer.Exec(ctx, sql, args...)
	if isSearchIndexSchemaUnavailable(err) {
		return nil
	}
	return err
}

func execSearchIndexEventInsertTx(ctx context.Context, tx pgx.Tx, sql string, args ...any) error {
	if _, err := tx.Exec(ctx, "SAVEPOINT catalog_search_index_events_insert"); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, sql, args...)
	if err == nil {
		if _, releaseErr := tx.Exec(ctx, "RELEASE SAVEPOINT catalog_search_index_events_insert"); releaseErr != nil {
			return releaseErr
		}
		return nil
	}
	if isSearchIndexSchemaUnavailable(err) {
		if rollbackErr := rollbackSearchIndexSavepoint(ctx, tx, "catalog_search_index_events_insert"); rollbackErr != nil {
			return rollbackErr
		}
		return nil
	}
	return err
}

func rollbackSearchIndexSavepoint(ctx context.Context, tx pgx.Tx, name string) error {
	if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT "+name); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "RELEASE SAVEPOINT "+name); err != nil {
		return err
	}
	return nil
}

func EnqueueSearchIndexUpserts(ctx context.Context, execer itemExecer, contentIDs []string) error {
	return NewSearchIndexEventRepository(nil).EnqueueUpserts(ctx, execer, contentIDs)
}

// EnqueueSearchIndexDelete queues the event for a title the caller removes.
// Pass the transaction that writes the catalog change, so the event commits
// with it: the sync task reconciles each named title against PostgreSQL, and an
// event committed apart from its change can leave a stale document.
func EnqueueSearchIndexDelete(ctx context.Context, execer itemExecer, contentID string) error {
	return NewSearchIndexEventRepository(nil).EnqueueDelete(ctx, execer, contentID)
}

// EnqueueSearchIndexDeletes is EnqueueSearchIndexDelete for several titles; the
// same rule holds: pass the transaction that writes the catalog change.
func EnqueueSearchIndexDeletes(ctx context.Context, execer itemExecer, contentIDs []string) error {
	return NewSearchIndexEventRepository(nil).EnqueueDeletes(ctx, execer, contentIDs)
}

// EnqueueSearchIndexRename queues the event for a title whose content ID
// changes. Pass the transaction that writes the change, so the event commits
// with it: the sync task reconciles the new and the previous title against
// PostgreSQL, and an event committed apart from its change can leave a stale
// document.
func EnqueueSearchIndexRename(ctx context.Context, execer itemExecer, previousContentID, contentID string) error {
	return NewSearchIndexEventRepository(nil).EnqueueRename(ctx, execer, previousContentID, contentID)
}

// ListPending returns up to limit ready pending events, oldest first. It orders
// by the columns of idx_catalog_search_index_events_ready, so the read walks the
// index to its first rows instead of passing every processed row of the primary
// key.
func (r *SearchIndexEventRepository) ListPending(ctx context.Context, provider string, limit int) ([]SearchIndexEvent, error) {
	if r == nil || r.pool == nil || limit <= 0 {
		return nil, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT id, provider, action, content_id, previous_content_id, attempts, created_at
		FROM catalog_search_index_events
		WHERE provider = $1
		  AND processed_at IS NULL
		  AND available_at <= NOW()
		ORDER BY available_at ASC, id ASC
		LIMIT $2
	`, provider, limit)
	if err != nil {
		if isSearchIndexSchemaUnavailable(err) {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()

	var events []SearchIndexEvent
	for rows.Next() {
		var event SearchIndexEvent
		if err := rows.Scan(
			&event.ID,
			&event.Provider,
			&event.Action,
			&event.ContentID,
			&event.PreviousContentID,
			&event.Attempts,
			&event.CreatedAt,
		); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return events, nil
}

// ListPendingForTitles returns up to limit pending upsert and delete events,
// ready or backed off, whose content ID is one of contentIDs. It reads only what
// a sync round merges: the ID, action and content IDs. Rename events are left out:
// a rename merges into a round only when it is one of the round's own oldest ready
// events. Events past limit stay pending for a later round. The result has no
// order: an ORDER BY would make a reused generic plan walk the ready index and
// test every row against the whole contentIDs array, or sort every matching row
// before the first leaves. The result may include some of the round's own upsert
// and delete anchors and leave others out. The caller skips the ones it gets by
// ID and already holds the rest, so the statement has no parameter-sized filter
// that a reused generic plan would scan once per row.
//
// Each execution is planned for its own titles. A run's rounds repeat the
// statement on one connection, and with statistics older than the backlog the
// generic plan PostgreSQL would switch to tests every pending row against
// contentIDs: 20 ms became 4.8 s for 5,000 titles and 55,000 pending events.
func (r *SearchIndexEventRepository) ListPendingForTitles(ctx context.Context, provider string, contentIDs []string, limit int) ([]SearchIndexEvent, error) {
	if r == nil || r.pool == nil || len(contentIDs) == 0 || limit <= 0 {
		return nil, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT id, action, content_id, previous_content_id
		FROM catalog_search_index_events
		WHERE provider = $1
		  AND processed_at IS NULL
		  AND action <> 'rename'
		  AND content_id = ANY($2::text[])
		LIMIT $3
	`, database.PlanPerRunArgs(r.pool, []any{provider, contentIDs, limit})...)
	if err != nil {
		if isSearchIndexSchemaUnavailable(err) {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()

	var events []SearchIndexEvent
	for rows.Next() {
		event := SearchIndexEvent{Provider: provider}
		if err := rows.Scan(&event.ID, &event.Action, &event.ContentID, &event.PreviousContentID); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return events, nil
}

// HasPending reports whether any event of provider is pending, backed-off ones
// included. It answers the question PendingCount's `> 0` answers, without
// counting every pending row. The statement reads the oldest pending row through
// a scalar subquery, not EXISTS: PostgreSQL drops the ORDER BY and LIMIT inside
// EXISTS and plans it for the first row, which picks a sequential scan once about
// 7-9% of the table is pending, while the ORDER BY here can only be served by
// idx_catalog_search_index_events_ready.
func (r *SearchIndexEventRepository) HasPending(ctx context.Context, provider string) (bool, error) {
	if r == nil || r.pool == nil {
		return false, nil
	}
	var pending bool
	err := r.pool.QueryRow(ctx, `
		SELECT (
			SELECT id
			FROM catalog_search_index_events
			WHERE provider = $1
			  AND processed_at IS NULL
			ORDER BY available_at, id
			LIMIT 1
		) IS NOT NULL
	`, provider).Scan(&pending)
	if isSearchIndexSchemaUnavailable(err) {
		return false, nil
	}
	return pending, err
}

func (r *SearchIndexEventRepository) PendingCount(ctx context.Context, provider string) (int, error) {
	if r == nil || r.pool == nil {
		return 0, nil
	}
	var count int
	err := r.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM catalog_search_index_events
		WHERE provider = $1
		  AND processed_at IS NULL
	`, provider).Scan(&count)
	if isSearchIndexSchemaUnavailable(err) {
		return 0, nil
	}
	return count, err
}

// DeadLetterCount reports how many outbox events exhausted their retry budget
// and were dead-lettered (MarkFailed sets processed_at with the final error
// once attempts reach searchIndexEventMaxAttempts). Each one is an item whose
// index document stays silently stale until the next rebuild, so the admin
// status surfaces this count.
func (r *SearchIndexEventRepository) DeadLetterCount(ctx context.Context, provider string) (int, error) {
	if r == nil || r.pool == nil {
		return 0, nil
	}
	var count int
	err := r.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM catalog_search_index_events
		WHERE provider = $1
		  AND processed_at IS NOT NULL
		  AND attempts >= $2
		  AND last_error <> ''
	`, provider, searchIndexEventMaxAttempts).Scan(&count)
	if isSearchIndexSchemaUnavailable(err) {
		return 0, nil
	}
	return count, err
}

func (r *SearchIndexEventRepository) MarkProcessed(ctx context.Context, ids []int64) error {
	if r == nil || r.pool == nil || len(ids) == 0 {
		return nil
	}
	_, err := r.pool.Exec(ctx, `
		UPDATE catalog_search_index_events
		SET processed_at = NOW(),
		    last_error = ''
		WHERE id = ANY($1)
	`, ids)
	if isSearchIndexSchemaUnavailable(err) {
		return nil
	}
	return err
}

func (r *SearchIndexEventRepository) MaxEventID(ctx context.Context, provider string) (int64, error) {
	if r == nil || r.pool == nil {
		return 0, nil
	}
	var maxID int64
	err := r.pool.QueryRow(ctx, `
		SELECT COALESCE(MAX(id), 0)
		FROM catalog_search_index_events
		WHERE provider = $1
	`, provider).Scan(&maxID)
	if isSearchIndexSchemaUnavailable(err) {
		return 0, nil
	}
	return maxID, err
}

// PendingEventIDs returns the ID of every pending event of provider, backed-off
// ones included, in ID order. A rebuild reads it before it scans the catalog:
// each of those events committed before the scan began, so the scan reads the
// committed state of its title, and the rebuild marks exactly these events
// processed. The partial index idx_catalog_search_index_events_ready serves it.
func (r *SearchIndexEventRepository) PendingEventIDs(ctx context.Context, provider string) ([]int64, error) {
	if r == nil || r.pool == nil {
		return nil, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT id
		FROM catalog_search_index_events
		WHERE provider = $1
		  AND processed_at IS NULL
		ORDER BY id
	`, provider)
	if err != nil {
		if isSearchIndexSchemaUnavailable(err) {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		if isSearchIndexSchemaUnavailable(err) {
			return nil, nil
		}
		return nil, err
	}
	return ids, nil
}

func (r *SearchIndexEventRepository) MarkFailed(ctx context.Context, ids []int64, cause error) error {
	if r == nil || r.pool == nil || len(ids) == 0 {
		return nil
	}
	message := "search index sync failed"
	if cause != nil {
		message = cause.Error()
	}
	_, err := r.pool.Exec(ctx, `
		UPDATE catalog_search_index_events
		SET attempts = attempts + 1,
		    available_at = CASE
		        WHEN attempts + 1 >= $3 THEN available_at
		        ELSE NOW() + LEAST(((attempts + 1) * INTERVAL '30 seconds'), INTERVAL '15 minutes')
		    END,
		    processed_at = CASE
		        WHEN attempts + 1 >= $3 THEN NOW()
		        ELSE processed_at
		    END,
		    last_error = CASE
		        WHEN attempts + 1 >= $3 THEN 'dead-lettered after ' || $3::text || ' attempts: ' || $2
		        ELSE $2
		    END
		WHERE id = ANY($1)
	`, ids, message, searchIndexEventMaxAttempts)
	if isSearchIndexSchemaUnavailable(err) {
		return nil
	}
	return err
}

// PruneProcessed deletes one bounded batch of processed outbox events older
// than cutoff and after the caller's keyset cursor. The persisted state
// watermark is the recovery fence. Dead letters remain observable until a
// later successful rebuild supersedes them; pending and newer events remain.
func (r *SearchIndexEventRepository) PruneProcessed(ctx context.Context, provider string, cutoff time.Time, afterID int64, limit int) (deleted, lastID int64, err error) {
	if r == nil || r.pool == nil || limit <= 0 {
		return 0, afterID, nil
	}
	err = r.pool.QueryRow(ctx, `
		WITH candidates AS (
			SELECT events.id
			FROM catalog_search_index_events AS events
			JOIN catalog_search_index_state AS state
			  ON state.provider = events.provider
			WHERE events.provider = $1
			  AND events.id <= state.last_processed_event_id
			  AND events.processed_at < $2
			  AND events.id > $4
			  AND (
			      (events.attempts < $3 AND events.last_error = '')
			      OR (
			          events.attempts >= $3
			          AND events.last_error <> ''
			          AND state.last_rebuild_at IS NOT NULL
			          AND state.last_rebuild_at >= events.processed_at
			      )
			  )
			ORDER BY events.id
			LIMIT $5
			FOR UPDATE OF events SKIP LOCKED
		), deleted AS (
			DELETE FROM catalog_search_index_events AS events
			USING candidates
			WHERE events.id = candidates.id
			RETURNING events.id
		)
		SELECT COUNT(*), COALESCE(MAX(id), $4)
		FROM deleted
	`, provider, cutoff, searchIndexEventMaxAttempts, afterID, limit).Scan(&deleted, &lastID)
	if isSearchIndexSchemaUnavailable(err) {
		return 0, afterID, nil
	}
	if err != nil {
		return 0, afterID, err
	}
	return deleted, lastID, nil
}

func (r *SearchIndexEventRepository) GetState(ctx context.Context, provider string) (SearchIndexState, error) {
	state := SearchIndexState{Provider: provider}
	if r == nil || r.pool == nil {
		return state, nil
	}
	err := r.pool.QueryRow(ctx, `
		SELECT provider, active_index_uid, schema_version, document_count,
		       last_rebuild_at, last_sync_at, last_processed_event_id, updated_at,
		       COALESCE(settings_fingerprint, '')
		FROM catalog_search_index_state
		WHERE provider = $1
	`, provider).Scan(
		&state.Provider,
		&state.ActiveIndexUID,
		&state.SchemaVersion,
		&state.DocumentCount,
		&state.LastRebuildAt,
		&state.LastSyncAt,
		&state.LastProcessedEventID,
		&state.UpdatedAt,
		&state.SettingsFingerprint,
	)
	if errors.Is(err, pgx.ErrNoRows) || isSearchIndexSchemaUnavailable(err) {
		return state, nil
	}
	return state, err
}

// UpdateStateAfterRebuild publishes activeIndexUID as the active index. In the
// same statement it deletes the unconfirmed-write rows of every other index:
// they name writes to an index that is no longer served. A rebuild that reused
// the active UID (two in one second) keeps its rows.
func (r *SearchIndexEventRepository) UpdateStateAfterRebuild(ctx context.Context, provider, activeIndexUID string, schemaVersion int, settingsFingerprint string, documentCount int, lastProcessedEventID int64) error {
	if r == nil || r.pool == nil {
		return nil
	}
	_, err := r.pool.Exec(ctx, `
		WITH retired AS (
			DELETE FROM catalog_search_unconfirmed_writes
			WHERE provider = $1
			  AND index_uid <> $2
		)
		INSERT INTO catalog_search_index_state (
			provider, active_index_uid, schema_version, document_count,
			last_rebuild_at, last_sync_at, last_processed_event_id, updated_at,
			settings_fingerprint
		)
		VALUES ($1, $2, $3, $4, NOW(), NOW(), $5, NOW(), $6)
		ON CONFLICT (provider) DO UPDATE SET
			active_index_uid = EXCLUDED.active_index_uid,
			schema_version = EXCLUDED.schema_version,
			settings_fingerprint = EXCLUDED.settings_fingerprint,
			document_count = EXCLUDED.document_count,
			last_rebuild_at = EXCLUDED.last_rebuild_at,
			last_sync_at = EXCLUDED.last_sync_at,
			last_processed_event_id = GREATEST(catalog_search_index_state.last_processed_event_id, EXCLUDED.last_processed_event_id),
			updated_at = NOW()
	`, provider, activeIndexUID, schemaVersion, documentCount, lastProcessedEventID, settingsFingerprint)
	if isSearchIndexSchemaUnavailable(err) {
		return nil
	}
	return err
}

// UpdateSettingsFingerprint records that activeIndexUID now has the index
// settings settingsFingerprint identifies. It changes nothing when another
// index has become active since.
func (r *SearchIndexEventRepository) UpdateSettingsFingerprint(ctx context.Context, provider, activeIndexUID, settingsFingerprint string) error {
	if r == nil || r.pool == nil {
		return nil
	}
	_, err := r.pool.Exec(ctx, `
		UPDATE catalog_search_index_state
		SET settings_fingerprint = $3,
		    updated_at = NOW()
		WHERE provider = $1
		  AND active_index_uid = $2
	`, provider, activeIndexUID, settingsFingerprint)
	if isSearchIndexSchemaUnavailable(err) {
		return nil
	}
	return err
}

func (r *SearchIndexEventRepository) UpdateStateAfterSync(ctx context.Context, provider string, lastProcessedEventID int64, documentCount int) error {
	if r == nil || r.pool == nil {
		return nil
	}
	_, err := r.pool.Exec(ctx, `
		INSERT INTO catalog_search_index_state (
			provider, document_count, last_sync_at, last_processed_event_id, updated_at
		)
		VALUES ($1, $2, NOW(), $3, NOW())
		ON CONFLICT (provider) DO UPDATE SET
			document_count = EXCLUDED.document_count,
			last_sync_at = EXCLUDED.last_sync_at,
			last_processed_event_id = GREATEST(catalog_search_index_state.last_processed_event_id, EXCLUDED.last_processed_event_id),
			updated_at = NOW()
	`, provider, documentCount, lastProcessedEventID)
	if isSearchIndexSchemaUnavailable(err) {
		return nil
	}
	return err
}

func isSearchIndexSchemaUnavailable(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "42P01"
	}
	return false
}

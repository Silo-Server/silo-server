package catalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"

	"github.com/Silo-Server/silo-server/internal/database/pglock"
	"github.com/Silo-Server/silo-server/internal/embeddingvectors"
)

type SearchIndexProgressReporter interface {
	Report(percent float64, message string)
	SetResultData(data json.RawMessage)
}

type CatalogSearchIndexSyncStats struct {
	Configured       bool   `json:"configured"`
	Skipped          bool   `json:"skipped"`
	Reason           string `json:"reason,omitempty"`
	RebuildAttempted bool   `json:"rebuild_attempted"`
	Rebuilt          bool   `json:"rebuilt"`
	Events           int    `json:"events"`
	Upserted         int    `json:"upserted"`
	Deleted          int    `json:"deleted"`
	// Unchanged counts the titles a run needed no write for, and VectorsOmitted
	// the non-empty vectors it left out of a document the index already held.
	Unchanged       int    `json:"unchanged"`
	VectorsOmitted  int    `json:"vectors_omitted"`
	ActiveIndexUID  string `json:"active_index_uid,omitempty"`
	DocumentCount   int    `json:"document_count"`
	VectorDocCount  int    `json:"vector_document_count"`
	RemovedIndexes  int    `json:"removed_indexes"`
	LastProcessedID int64  `json:"last_processed_event_id,omitempty"`
}

type CatalogSearchIndexRebuildStats struct {
	Configured     bool   `json:"configured"`
	Skipped        bool   `json:"skipped"`
	Reason         string `json:"reason,omitempty"`
	ActiveIndexUID string `json:"active_index_uid,omitempty"`
	DocumentCount  int    `json:"document_count"`
	VectorDocCount int    `json:"vector_document_count"`
	RemovedIndexes int    `json:"removed_indexes"`
}

type queuedMeilisearchTask struct {
	task     meilisearchTaskRef
	docCount int
	vecCount int
}

// meilisearchMaxDocumentPayloadBytes caps one documents request body, as
// encoded (see forEachCatalogSearchDocumentPayload). Meilisearch rejects a
// body over its http-payload-size-limit, 100 MB (100,000,000 bytes) by
// default; 80 MiB stays under it.
const meilisearchMaxDocumentPayloadBytes = 80 * 1024 * 1024

// meilisearchIndexingTimeout bounds a single indexing HTTP call (document
// batches run up to meilisearchMaxDocumentPayloadBytes). It is deliberately
// independent of catalog.search.meilisearch.timeout_ms: that setting protects
// the interactive search hot path and defaults to 800ms, which is far too
// tight to upload a multi-megabyte rebuild batch to a non-loopback
// Meilisearch — and raising it to make indexing work would loosen search
// fallback latency at the same time.
const meilisearchIndexingTimeout = 2 * time.Minute

// catalogSearchListedSQL leaves out of the search documents and the semantic
// coverage counts the rows that search never returns by themselves: a manga's
// chapters, reached through their series, which would otherwise flood the index,
// and an edition that has a book, whose documents are another matter
// (editionDocumentWhere). The predicate expects media_items to be aliased as `mi`.
var catalogSearchListedSQL = MangaChapterExclusionWhere("mi") + " AND " + LinkedEditionExclusionWhere("mi")

type CatalogSearchIndexer struct {
	pool          *pgxpool.Pool
	settingsStore SearchSettingsStore
	runtime       *CatalogSearchSettings
	events        *SearchIndexEventRepository
	// models names the locked embedding model. Documents carry only vectors
	// of that model, the ones the coverage gate counts and query vectors are
	// compared with. Nil indexes every stored vector.
	models CatalogSemanticModelProvider

	// clientMu guards the cached indexing client, which loadClient reuses while
	// the Meilisearch URL and key stay the same, so the client's per-endpoint
	// state (the gzip-refused flag, the fetch-failing flag) outlives one run.
	clientMu  sync.Mutex
	client    *meilisearchClient
	clientURL string
	clientKey string
}

func NewCatalogSearchIndexer(pool *pgxpool.Pool, settingsStore SearchSettingsStore) *CatalogSearchIndexer {
	return &CatalogSearchIndexer{
		pool:          pool,
		settingsStore: settingsStore,
		events:        NewSearchIndexEventRepository(pool),
	}
}

// NewCatalogSearchIndexerFromSettings binds scheduled and manual maintenance
// to the same process-lifetime settings snapshot as the serving search
// provider. Catalog search settings are restart-bound; rereading saved values
// on the minute interval could otherwise publish an index the live provider
// does not understand before the server restarts.
func NewCatalogSearchIndexerFromSettings(pool *pgxpool.Pool, settingsStore SearchSettingsStore, settings CatalogSearchSettings) *CatalogSearchIndexer {
	settings.IndexTypes = slices.Clone(settings.IndexTypes)
	return &CatalogSearchIndexer{
		pool:          pool,
		settingsStore: settingsStore,
		runtime:       new(settings),
		events:        NewSearchIndexEventRepository(pool),
	}
}

// WithSemanticModelProvider indexes only vectors of the embedding model
// models reports, the same provider the semantic coverage gate uses, and
// returns the indexer.
func (i *CatalogSearchIndexer) WithSemanticModelProvider(models CatalogSemanticModelProvider) *CatalogSearchIndexer {
	if i != nil {
		i.models = models
	}
	return i
}

func (i *CatalogSearchIndexer) ShouldSyncRun(ctx context.Context) (bool, error) {
	settings, ok, err := i.loadMeilisearchRuntime(ctx)
	if err != nil || !ok || settings.Provider != SearchProviderMeilisearch {
		return false, err
	}
	client, err := newMeilisearchClient(settings.MeilisearchURL, settings.MeilisearchAPIKey, settings.Timeout)
	if err != nil {
		return false, err
	}
	state, err := i.events.GetState(ctx, SearchProviderMeilisearch)
	if err != nil {
		return false, err
	}
	maintenance, err := planCatalogSearchIndexMaintenance(ctx, client, state, settings)
	if err != nil {
		return false, err
	}
	switch maintenance {
	case catalogSearchIndexRebuild:
		if catalogSearchIndexHasNewerSchema(state) {
			return false, nil
		}
		matches, err := i.runtimeMatchesDesiredSettings(ctx, settings)
		if err != nil || !matches {
			return false, err
		}
		return true, nil
	case catalogSearchIndexApplySettings:
		return true, nil
	}
	return i.events.HasPending(ctx, SearchProviderMeilisearch)
}

// SyncOutbox brings the active index up to date: it rebuilds an index that
// needs it, otherwise applies changed index settings in place, then syncs
// pending catalog events.
func (i *CatalogSearchIndexer) SyncOutbox(ctx context.Context, progress SearchIndexProgressReporter) (CatalogSearchIndexSyncStats, error) {
	return i.SyncOutboxBatch(ctx, progress, 0)
}

// SyncOutboxBatch syncs pending events for up to size titles at once, when so many wait,
// within what the admin's batch size allows. A write to the index can take seconds however
// few titles it has. With a size it leaves a rebuild of the index to SyncOutbox: a rebuild
// can take an hour, and the caller has other work.
func (i *CatalogSearchIndexer) SyncOutboxBatch(ctx context.Context, progress SearchIndexProgressReporter, size int) (CatalogSearchIndexSyncStats, error) {
	stats := CatalogSearchIndexSyncStats{}
	settings, client, ok, err := i.loadClient(ctx)
	if err != nil {
		return stats, err
	}
	if !ok {
		stats.Skipped = true
		stats.Reason = "meilisearch is not configured"
		setSearchIndexTaskResult(progress, stats)
		reportSearchIndexProgress(progress, 100, "Meilisearch is not configured")
		return stats, nil
	}
	stats.Configured = true

	lock, locked, err := pglock.TryAcquire(ctx, i.pool, searchIndexMaintenanceLockID)
	if err != nil {
		return stats, err
	}
	if !locked {
		stats.Skipped = true
		stats.Reason = "another search index maintenance task is running"
		setSearchIndexTaskResult(progress, stats)
		reportSearchIndexProgress(progress, 100, "Another catalog search index maintenance task is already running")
		return stats, nil
	}
	defer func() {
		if err := lock.Release(ctx); err != nil {
			slog.WarnContext(ctx, "releasing catalog search index maintenance lock",
				"component", "catalog", "error", err)
		}
	}()

	state, err := i.events.GetState(ctx, SearchProviderMeilisearch)
	if err != nil {
		return stats, err
	}
	maintenance, err := planCatalogSearchIndexMaintenance(ctx, client, state, settings)
	if err != nil {
		return stats, err
	}
	if maintenance == catalogSearchIndexRebuild && size > 0 {
		stats.Skipped = true
		stats.Reason = "the search index waits to be rebuilt"
		return stats, nil
	}
	if maintenance == catalogSearchIndexRebuild {
		return i.rebuildForSync(ctx, progress, settings, client, state, stats)
	}
	var settingsErr error
	if maintenance == catalogSearchIndexApplySettings {
		// A failure leaves the recorded fingerprint, so the next run retries.
		// Pending events still sync: the index keeps serving searches with
		// its current settings meanwhile. The task still reports the failure.
		reportSearchIndexProgress(progress, 0, "Applying catalog search index settings")
		if settingsErr = i.applyIndexSettingsLocked(ctx, client, state.ActiveIndexUID); settingsErr != nil {
			slog.WarnContext(ctx, "catalog search: failed to apply index settings in place; the next sync retries",
				"component", "catalog", "index", state.ActiveIndexUID, "err", settingsErr)
		}
	}
	settings.SyncBatchSize = max(settings.SyncBatchSize, min(size, searchIndexBacklogBatchMultiple*settings.SyncBatchSize))
	stats, err = i.syncPendingEventsLocked(ctx, lock.Conn(), progress, settings, client, state, stats)
	if err == nil && settingsErr != nil {
		err = fmt.Errorf("applying catalog search index settings: %w", settingsErr)
	}
	return stats, err
}

// rebuildForSync rebuilds the index for SyncOutbox unless a newer server owns
// it or the saved search settings wait for a restart.
func (i *CatalogSearchIndexer) rebuildForSync(ctx context.Context, progress SearchIndexProgressReporter, settings CatalogSearchSettings, client *meilisearchClient, state SearchIndexState, stats CatalogSearchIndexSyncStats) (CatalogSearchIndexSyncStats, error) {
	if catalogSearchIndexHasNewerSchema(state) {
		stats.Skipped = true
		stats.Reason = "active search index was built by a newer server version"
		setSearchIndexTaskResult(progress, stats)
		reportSearchIndexProgress(progress, 100, "A newer server version owns the active search index")
		return stats, nil
	}
	matches, matchErr := i.runtimeMatchesDesiredSettings(ctx, settings)
	if matchErr != nil {
		return stats, matchErr
	}
	if !matches {
		stats.Skipped = true
		stats.Reason = "saved search settings are waiting for a server restart"
		setSearchIndexTaskResult(progress, stats)
		reportSearchIndexProgress(progress, 100, "Restart Silo before rebuilding the catalog search index")
		return stats, nil
	}
	stats.RebuildAttempted = true
	rebuildStats, rebuildErr := i.rebuildLocked(ctx, progress, settings, client)
	stats.Rebuilt = !rebuildStats.Skipped && rebuildErr == nil
	stats.Skipped = rebuildStats.Skipped
	stats.Reason = rebuildStats.Reason
	stats.ActiveIndexUID = rebuildStats.ActiveIndexUID
	stats.DocumentCount = rebuildStats.DocumentCount
	stats.VectorDocCount = rebuildStats.VectorDocCount
	stats.RemovedIndexes = rebuildStats.RemovedIndexes
	setSearchIndexTaskResult(progress, stats)
	return stats, rebuildErr
}

// searchIndexSyncBudget is how long a sync run keeps starting rounds. It is
// checked between rounds, so it never interrupts one. It bounds how long a run
// keeps going under the maintenance lock, not how many events it may sync.
const searchIndexSyncBudget = 45 * time.Second

// searchIndexBacklogBatchMultiple sets how many events a sync run's rounds after
// the first read, as a multiple of the sync batch size. A server whose admin
// lowered that size to limit memory or Meilisearch load keeps smaller rounds
// through a backlog too. At the default sizes it reaches RebuildBatchSize.
const searchIndexBacklogBatchMultiple = 10

// searchIndexRebuildLockWait is how long a requested rebuild waits for the
// maintenance lock: long enough for a sync run to use up searchIndexSyncBudget
// and finish its last round, unless that round is unusually slow.
const searchIndexRebuildLockWait = 2 * time.Minute

// searchIndexRebuildLockRetry is how often a waiting rebuild tries the lock.
const searchIndexRebuildLockRetry = time.Second

// syncPendingEventsLocked applies pending catalog events to the active index in
// rounds (syncPendingRoundLocked) until a round's read of ready events comes
// back short, a round fails, or searchIndexSyncBudget is spent. The caller must
// hold searchIndexMaintenanceLockID on session.
//
// The first round reads settings.SyncBatchSize events. When that read is full,
// the later rounds read searchIndexBacklogBatchMultiple times as many, because
// much of what Meilisearch spends on a write is paid once per batch. They read
// no more than RebuildBatchSize, the number of titles a rebuild loads at a
// time, or MaxMeilisearchSyncBatchSize, unless SyncBatchSize itself is larger.
//
// Each round marks its own events, so a failure keeps what the earlier rounds
// synced. A run with a deadline (a trigger's maximum runtime) starts no round in
// the second half of its time, so that limit is less likely to cut off a round
// the run did not have to start. A round it does cut off stays pending.
func (i *CatalogSearchIndexer) syncPendingEventsLocked(ctx context.Context, session searchIndexSession, progress SearchIndexProgressReporter, settings CatalogSearchSettings, client *meilisearchClient, state SearchIndexState, stats CatalogSearchIndexSyncStats) (CatalogSearchIndexSyncStats, error) {
	stats.ActiveIndexUID = state.ActiveIndexUID
	stats.DocumentCount = state.DocumentCount

	budget := searchIndexSyncBudget
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)/2)
	}
	started := time.Now()

	reportSearchIndexProgress(progress, 0, "Loading pending catalog search events")
	batchSize := settings.SyncBatchSize
	more, err := i.syncPendingRoundLocked(ctx, session, progress, settings, batchSize, client, state, &stats)
	batchSize = max(batchSize, min(searchIndexBacklogBatchMultiple*batchSize, settings.RebuildBatchSize, MaxMeilisearchSyncBatchSize))
	for err == nil && more && time.Since(started) < budget {
		reportSearchIndexProgress(progress, 0, fmt.Sprintf("Synced %d catalog search events; loading more", stats.Events))
		// The lock ends with its session. Another server may then have published
		// a new index, and this run must not mark events against the old one.
		if _, err = session.Exec(ctx, `SELECT 1`); err != nil {
			err = fmt.Errorf("checking the search index maintenance lock session: %w", err)
			break
		}
		if time.Since(started) >= budget {
			break
		}
		more, err = i.syncPendingRoundLocked(ctx, session, progress, settings, batchSize, client, state, &stats)
	}
	if err != nil && stats.Events == 0 {
		return stats, err
	}

	if vectorCount, countErr := i.countIndexedVectors(ctx, settings.IndexTypes); countErr == nil {
		stats.VectorDocCount = vectorCount
	}
	setSearchIndexTaskResult(progress, stats)
	if err != nil {
		return stats, err
	}
	message := "Catalog search index is already current"
	if stats.Events > 0 {
		message = fmt.Sprintf("Synced %d catalog search events", stats.Events)
	}
	reportSearchIndexProgress(progress, 100, message)
	return stats, nil
}

// syncPendingRoundLocked applies one round of pending catalog events to the
// active index, adds what it did to stats, and reports whether its read of
// ready events was full, so more may be waiting.
//
// A round starts from the oldest ready events (the anchors, at most batchSize)
// and merges other pending upsert and delete events of the anchors' titles, at
// most searchIndexFanOutBatchMultiple times the batch size of them, so a title
// with many pending events is sent once per round, not once per batch. It
// reconciles each title the events name against PostgreSQL: a title with a row
// is upserted, one without is deleted, whatever action the events carry. It
// marks exactly the events its two reads returned, the anchors and the fan-out,
// in one statement, so a round marks at most the anchors plus the cap. A
// matching event that commits before the fan-out read can be read, and only the
// events a read returns are marked: one that neither read returns, including
// one the cap leaves out, stays pending for a later round. A node lost before
// the mark commits leaves every event the round read pending.
//
// Only a failure before the mark (a read, the document load or Meilisearch)
// backs off the anchors, and only in a round no larger than
// settings.SyncBatchSize; the merged events keep their attempts and stay
// pending. A larger round backs off nothing, because its size may be what
// failed. The failure ends the run, and the next run starts with the same oldest
// events in a round of the normal size, which backs them off if it fails too.
func (i *CatalogSearchIndexer) syncPendingRoundLocked(ctx context.Context, session searchIndexSession, progress SearchIndexProgressReporter, settings CatalogSearchSettings, batchSize int, client *meilisearchClient, state SearchIndexState, stats *CatalogSearchIndexSyncStats) (more bool, err error) {
	anchors, err := i.events.ListPending(ctx, SearchProviderMeilisearch, batchSize)
	if err != nil || len(anchors) == 0 {
		return false, err
	}
	var backOffIDs []int64
	if batchSize <= settings.SyncBatchSize {
		backOffIDs = searchIndexEventIDs(anchors)
	}

	ids, titles, err := i.mergePendingEvents(ctx, anchors, searchIndexFanOutBatchMultiple*batchSize)
	if err != nil {
		_ = i.events.MarkFailed(ctx, backOffIDs, err)
		return false, err
	}
	docCount, err := i.reconcileTitles(ctx, session, progress, settings, client, state, titles, stats)
	if err != nil {
		_ = i.events.MarkFailed(ctx, backOffIDs, err)
		return false, err
	}
	stats.DocumentCount = docCount

	if err := i.events.MarkProcessed(ctx, ids); err != nil {
		return false, err
	}
	maxID := slices.Max(ids)
	stats.Events += len(ids)
	stats.LastProcessedID = max(stats.LastProcessedID, maxID)
	if err := i.events.UpdateStateAfterSync(ctx, SearchProviderMeilisearch, maxID, docCount); err != nil {
		return false, err
	}
	return len(anchors) == batchSize, nil
}

func searchIndexEventIDs(events []SearchIndexEvent) []int64 {
	ids := make([]int64, 0, len(events))
	for _, event := range events {
		ids = append(ids, event.ID)
	}
	return ids
}

// searchIndexFanOutBatchMultiple sets how many other events one round's fan-out
// read may return, as a multiple of the batch size. The measured backlog head
// held about 23 more pending events per anchor title, so 25 leaves such a round
// whole, and an outlier title with a huge backlog costs at most 25 batches of
// fan-out reads per round. The anchors add one more batch to the mark, so a
// round marks at most 26 batches. Events the cap leaves out stay pending,
// because a round marks exactly the events it read.
const searchIndexFanOutBatchMultiple = 25

// mergePendingEvents returns the IDs a round marks and the titles it reconciles.
// The IDs are the anchors' followed by those of up to fanOutLimit other pending
// upsert and delete events of the anchors' titles, so at most the anchors plus
// fanOutLimit. The titles are the distinct non-blank content IDs of the anchors,
// plus the previous content ID of each rename anchor. Fan-out events name anchor
// titles only and are never renames, so they add no title and the title set is
// sized by the anchors. The action of an event does not decide whether its title
// is upserted or deleted; PostgreSQL does.
func (i *CatalogSearchIndexer) mergePendingEvents(ctx context.Context, anchors []SearchIndexEvent, fanOutLimit int) ([]int64, []string, error) {
	ids := make([]int64, 0, len(anchors))
	anchorSet := make(map[int64]struct{}, len(anchors))
	anchorTitles := make([]string, 0, len(anchors))
	for _, event := range anchors {
		ids = append(ids, event.ID)
		anchorSet[event.ID] = struct{}{}
		anchorTitles = append(anchorTitles, event.ContentID)
	}
	anchorTitles = compactNonEmptyStrings(anchorTitles)

	fanOut, err := i.events.ListPendingForTitles(ctx, SearchProviderMeilisearch, anchorTitles, fanOutLimit)
	if err != nil {
		return nil, nil, err
	}
	for _, event := range fanOut {
		if _, isAnchor := anchorSet[event.ID]; !isAnchor {
			ids = append(ids, event.ID)
		}
	}

	titles := anchorTitles
	for _, event := range anchors {
		if event.Action == SearchIndexEventRename {
			titles = append(titles, event.PreviousContentID)
		}
	}
	return ids, compactNonEmptyStrings(titles), nil
}

// withBooksOfTitles is titles, with the books and editions that belong together with one
// of them. The document of a book has text of all its editions, theirs has what an admin
// locked on the book, and how many there are decides which documents exist.
func (i *CatalogSearchIndexer) withBooksOfTitles(ctx context.Context, titles []string) ([]string, error) {
	rows, err := i.pool.Query(ctx, `
		SELECT DISTINCT unnest(ARRAY[be.work_content_id, be.edition_content_id])
		FROM book_editions be
		WHERE be.work_content_id = ANY(ARRAY(
			SELECT unnest($1::text[])
			UNION
			SELECT link.work_content_id FROM book_editions link WHERE link.edition_content_id = ANY($1::text[])))`, titles)
	if err != nil {
		return nil, fmt.Errorf("reading the books and editions of titles: %w", err)
	}
	related, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("reading the books and editions of titles: %w", err)
	}
	return compactNonEmptyStrings(slices.Concat(titles, related)), nil
}

// reconcileTitles loads titles from PostgreSQL, compares them with what the
// active index holds, writes the titles that differ (a title with no document
// is deleted, the rest are upserted), and returns the index's document count. It
// adds what it sent to stats.
//
// A title the index already holds unchanged is not sent, and a changed title
// whose vector the index holds is sent without its vector. A title with a write
// Silo has not seen finish is always sent in full (planSearchWrites).
func (i *CatalogSearchIndexer) reconcileTitles(ctx context.Context, session searchIndexSession, progress SearchIndexProgressReporter, settings CatalogSearchSettings, client *meilisearchClient, state SearchIndexState, titles []string, stats *CatalogSearchIndexSyncStats) (int, error) {
	reportSearchIndexProgress(progress, 20, "Building changed catalog search documents")
	titles, err := i.withBooksOfTitles(ctx, titles)
	if err != nil {
		return 0, err
	}
	docs, err := i.LoadDocumentsByIDs(ctx, titles, settings.IndexTypes, settings.Embedder, settings.SemanticEnabled, settings.BinaryQuantized)
	if err != nil {
		return 0, err
	}
	plan, err := i.planSearchWrites(ctx, client, state.ActiveIndexUID, titles, docs)
	if err != nil {
		return 0, err
	}
	stats.Unchanged += plan.unchanged
	stats.VectorsOmitted += plan.vectorsOmitted
	if err := i.sendSearchWrites(ctx, session, progress, client, state.ActiveIndexUID, plan, stats); err != nil {
		return 0, err
	}
	return client.Stats(ctx, state.ActiveIndexUID)
}

// planSearchWrites decides what one round writes. It first clears the rows of
// tasks that have finished, then fetches the digests of the titles that have no
// row, in one request.
//
// A fetch that fails for a reason other than a missing index, or answers with
// fewer documents than its total, makes the plan write every title as today: a
// key without the documents.get action, a proxy that blocks the route, or a
// server error costs the saving, not the sync. A missing index fails the run
// (a post would create it with no settings; the next run's Stats call starts a
// rebuild), and so does a canceled context.
func (i *CatalogSearchIndexer) planSearchWrites(ctx context.Context, client *meilisearchClient, indexUID string, titles []string, docs []catalogSearchDocument) (searchWritePlan, error) {
	if err := i.resolveUnconfirmedTasks(ctx, client, indexUID); err != nil {
		return searchWritePlan{}, err
	}
	pinned, err := i.events.PinnedTitles(ctx, SearchProviderMeilisearch, indexUID, titles)
	if err != nil {
		return searchWritePlan{}, err
	}
	unpinned := make([]string, 0, len(titles))
	for _, title := range titles {
		if _, isPinned := pinned[title]; !isPinned {
			unpinned = append(unpinned, title)
		}
	}
	indexed, known, err := i.fetchIndexedDigests(ctx, client, indexUID, unpinned)
	if err != nil {
		return searchWritePlan{}, err
	}
	return planCatalogSearchWrites(titles, docs, pinned, indexed, known), nil
}

// fetchIndexedDigests reads the digests of ids from the index. known is false
// when the fetch failed in a way that only costs the saving; the first such
// failure after a success logs once, and the first success after it logs once.
func (i *CatalogSearchIndexer) fetchIndexedDigests(ctx context.Context, client *meilisearchClient, indexUID string, ids []string) (indexed map[string]meilisearchDocumentDigests, known bool, err error) {
	if len(ids) == 0 {
		return nil, true, nil
	}
	indexed, err = client.FetchDocumentDigests(ctx, indexUID, ids)
	if err != nil {
		if ctx.Err() != nil || isMeilisearchErrorCode(err, "index_not_found") {
			return nil, false, fmt.Errorf("fetching catalog search document digests: %w", err)
		}
		if client.fetchFailing.CompareAndSwap(false, true) {
			slog.WarnContext(ctx, "catalog search: document fetch failed; sending changed titles in full until it works",
				"component", "catalog", "index", indexUID, "err", err)
		}
		return nil, false, nil
	}
	if client.fetchFailing.CompareAndSwap(true, false) {
		slog.InfoContext(ctx, "catalog search: document fetch works again", "component", "catalog", "index", indexUID)
	}
	return indexed, true, nil
}

// sendSearchWrites sends plan to the index and records each title's write in
// catalog_search_unconfirmed_writes around the calls: one statement replaces
// every row with one that has no task UID before the first HTTP call, and one
// statement settles the rows after the last, whether the round succeeded or
// failed. It is the only place a sync run calls AddDocuments or
// DeleteDocuments.
//
// The rows are what keep a later round from skipping a title a write of this
// round can still apply to. A settle that fails is returned beside the send's own
// error: the rows stay without a task UID and cost only a full write later. Both
// statements run on session, which holds the maintenance lock, so a run that
// lost the lock cannot settle rows another server's run has marked since.
func (i *CatalogSearchIndexer) sendSearchWrites(ctx context.Context, session searchIndexSession, progress SearchIndexProgressReporter, client *meilisearchClient, indexUID string, plan searchWritePlan, stats *CatalogSearchIndexSyncStats) error {
	titles := plan.titles()
	if len(titles) == 0 {
		return nil
	}
	prior, err := i.events.MarkUnconfirmedWrites(ctx, session, SearchProviderMeilisearch, indexUID, titles)
	if err != nil {
		return err
	}
	tracker := newSearchWriteTracker(prior)
	sendErr := sendPlannedSearchWrites(ctx, progress, client, indexUID, plan, stats, tracker)

	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), searchSettleTimeout)
	defer cancel()
	if settleErr := i.events.SettleUnconfirmedWrites(settleCtx, session, SearchProviderMeilisearch, indexUID, tracker.settle(titles)); settleErr != nil {
		return errors.Join(sendErr, settleErr)
	}
	return sendErr
}

// sendPlannedSearchWrites sends the deletes, then the upserts, and stops at the
// first failure; the titles of a request it never reached keep the finished
// outcome the tracker starts them with.
func sendPlannedSearchWrites(ctx context.Context, progress SearchIndexProgressReporter, client *meilisearchClient, indexUID string, plan searchWritePlan, stats *CatalogSearchIndexSyncStats, tracker *searchWriteTracker) error {
	if len(plan.deletes) > 0 {
		reportSearchIndexProgress(progress, 45, "Deleting stale catalog search documents")
		err := tracker.send(ctx, client, plan.deletes, func() (meilisearchTaskRef, error) {
			return client.DeleteDocuments(ctx, indexUID, plan.deletes)
		})
		if err != nil {
			return err
		}
		stats.Deleted += len(plan.deletes)
	}
	if len(plan.upserts) == 0 {
		return nil
	}
	reportSearchIndexProgress(progress, 70, "Upserting catalog search documents")
	return forEachCatalogSearchDocumentPayload(plan.upserts, meilisearchMaxDocumentPayloadBytes, func(payload catalogSearchDocumentPayload) error {
		ids := make([]string, 0, len(payload.docs))
		for _, doc := range payload.docs {
			ids = append(ids, doc.ContentID)
		}
		err := tracker.send(ctx, client, ids, func() (meilisearchTaskRef, error) {
			return client.AddDocuments(ctx, indexUID, payload.body)
		})
		if err != nil {
			return err
		}
		stats.Upserted += len(payload.docs)
		return nil
	})
}

// catalogSearchIndexMaintenance is what the sync task must do to the active
// index before it syncs pending events.
type catalogSearchIndexMaintenance uint8

const (
	// catalogSearchIndexCurrentSettings: nothing; the index is current.
	catalogSearchIndexCurrentSettings catalogSearchIndexMaintenance = iota
	// catalogSearchIndexApplySettings: the index has the current schema but
	// was last brought to other index settings; apply them in place.
	catalogSearchIndexApplySettings
	// catalogSearchIndexRebuild: the index is missing or has another schema
	// identity; build a new one from PostgreSQL. A rebuild applies the
	// current settings, so it never also needs an in-place update.
	catalogSearchIndexRebuild
)

func planCatalogSearchIndexMaintenance(
	ctx context.Context,
	client *meilisearchClient,
	state SearchIndexState,
	settings CatalogSearchSettings,
) (catalogSearchIndexMaintenance, error) {
	rebuildRequired, err := catalogSearchIndexRequiresRebuildOnTarget(
		ctx,
		client,
		state,
		catalogSearchMeilisearchSchemaVersion(settings.Embedder, settings.IndexTypes, settings.SemanticEnabled, settings.BinaryQuantized),
		settings.MeilisearchIndex,
	)
	switch {
	case err != nil:
		return 0, err
	case rebuildRequired:
		return catalogSearchIndexRebuild, nil
	case state.SettingsFingerprint != catalogSearchMeilisearchSettingsFingerprint:
		return catalogSearchIndexApplySettings, nil
	default:
		return catalogSearchIndexCurrentSettings, nil
	}
}

// applyIndexSettingsLocked applies catalogSearchMeilisearchIndexSettings to
// the active index, waits for Meilisearch to finish, and records the
// fingerprint. The embedder is left alone: it is part of the schema identity.
// The caller must hold searchIndexMaintenanceLockID.
//
// Meilisearch reindexes every document in place for some settings (searchable
// attributes, typo tolerance), which on a large index takes as long as
// indexing does, so the wait is bounded like a rebuild's task waits, not by
// the request timeout. Searches keep using the index meanwhile; see
// MeilisearchSearchProvider.searchSettingsCurrent.
func (i *CatalogSearchIndexer) applyIndexSettingsLocked(ctx context.Context, client *meilisearchClient, indexUID string) error {
	task, err := client.UpdateSettings(ctx, indexUID, catalogSearchMeilisearchIndexSettings())
	if err != nil {
		return err
	}
	if err := client.WaitTask(ctx, task); err != nil {
		return err
	}
	return i.events.UpdateSettingsFingerprint(ctx, SearchProviderMeilisearch, indexUID, catalogSearchMeilisearchSettingsFingerprint)
}

func catalogSearchIndexRequiresRebuildOnTarget(
	ctx context.Context,
	client *meilisearchClient,
	state SearchIndexState,
	expectedSchemaVersion int,
	indexPrefix string,
) (bool, error) {
	if catalogSearchIndexStateRequiresRebuild(state, expectedSchemaVersion, indexPrefix) {
		return true, nil
	}
	if client == nil {
		return false, fmt.Errorf("checking active Meilisearch index %q: client is not configured", state.ActiveIndexUID)
	}
	if _, err := client.Stats(ctx, state.ActiveIndexUID); err != nil {
		if isMeilisearchIndexNotFound(err) {
			return true, nil
		}
		return false, fmt.Errorf("checking active Meilisearch index %q: %w", state.ActiveIndexUID, err)
	}
	return false, nil
}

func catalogSearchIndexStateRequiresRebuild(state SearchIndexState, expectedSchemaVersion int, indexPrefix string) bool {
	return state.ActiveIndexUID == "" ||
		state.SchemaVersion != expectedSchemaVersion ||
		!catalogSearchIndexUIDBelongsToPrefix(state.ActiveIndexUID, indexPrefix)
}

func catalogSearchIndexUIDBelongsToPrefix(uid, indexPrefix string) bool {
	uid = strings.TrimSpace(uid)
	indexPrefix = strings.TrimSpace(indexPrefix)
	if uid == "" || indexPrefix == "" {
		return false
	}
	if uid == indexPrefix {
		return true
	}
	suffix, ok := strings.CutPrefix(uid, indexPrefix+"_rebuild_")
	if !ok || suffix == "" {
		return false
	}
	timestamp, err := strconv.ParseInt(suffix, 10, 64)
	return err == nil && timestamp > 0
}

func catalogSearchIndexHasNewerSchema(state SearchIndexState) bool {
	return state.ActiveIndexUID != "" && state.SchemaVersion/1_000_000 > SearchMeilisearchSchemaVersion
}

func (i *CatalogSearchIndexer) Rebuild(ctx context.Context, progress SearchIndexProgressReporter) (CatalogSearchIndexRebuildStats, error) {
	stats := CatalogSearchIndexRebuildStats{}
	settings, client, ok, err := i.loadClient(ctx)
	if err != nil {
		return stats, err
	}
	if !ok {
		stats.Skipped = true
		stats.Reason = "meilisearch is not configured"
		setSearchIndexTaskResult(progress, stats)
		reportSearchIndexProgress(progress, 100, "Meilisearch is not configured")
		return stats, nil
	}
	stats.Configured = true
	// A sync run working through a backlog holds the lock for most of a minute,
	// so wait for it instead of dropping the request.
	reportSearchIndexProgress(progress, 0, "Waiting for other catalog search index maintenance to finish")
	lock, locked, err := i.waitForMaintenanceLock(ctx)
	if err != nil {
		return stats, err
	}
	if !locked {
		stats.Skipped = true
		stats.Reason = "another search index maintenance task is running"
		setSearchIndexTaskResult(progress, stats)
		reportSearchIndexProgress(progress, 100, "Another catalog search index maintenance task is already running")
		return stats, nil
	}
	defer func() {
		if err := lock.Release(ctx); err != nil {
			slog.WarnContext(ctx, "releasing catalog search index maintenance lock",
				"component", "catalog", "error", err)
		}
	}()
	// Checked after the wait, during which an admin may have saved other settings.
	matches, err := i.runtimeMatchesDesiredSettings(ctx, settings)
	if err != nil {
		return stats, err
	}
	if !matches {
		stats.Skipped = true
		stats.Reason = "saved search settings are waiting for a server restart"
		setSearchIndexTaskResult(progress, stats)
		reportSearchIndexProgress(progress, 100, "Restart Silo before rebuilding the catalog search index")
		return stats, nil
	}
	state, err := i.events.GetState(ctx, SearchProviderMeilisearch)
	if err != nil {
		return stats, err
	}
	if catalogSearchIndexHasNewerSchema(state) {
		stats.Skipped = true
		stats.Reason = "active search index was built by a newer server version"
		setSearchIndexTaskResult(progress, stats)
		reportSearchIndexProgress(progress, 100, "A newer server version owns the active search index")
		return stats, nil
	}

	return i.rebuildLocked(ctx, progress, settings, client)
}

// waitForMaintenanceLock tries the maintenance lock until it gets it or
// searchIndexRebuildLockWait has passed, which also ends a try that is waiting
// for a pooled connection. It holds no connection between tries: the sync run it
// waits for needs the pool to finish.
func (i *CatalogSearchIndexer) waitForMaintenanceLock(ctx context.Context) (*pglock.Lock, bool, error) {
	waitCtx, cancel := context.WithTimeout(ctx, searchIndexRebuildLockWait)
	defer cancel()
	for {
		lock, locked, err := pglock.TryAcquire(waitCtx, i.pool, searchIndexMaintenanceLockID)
		if locked {
			return lock, true, nil
		}
		if err == nil {
			select {
			case <-time.After(searchIndexRebuildLockRetry):
				continue
			case <-waitCtx.Done():
				err = waitCtx.Err()
			}
		}
		if waitCtx.Err() != nil && ctx.Err() == nil {
			return nil, false, nil
		}
		return nil, false, err
	}
}

// rebuildLocked builds and atomically publishes a replacement index. The
// caller must hold searchIndexMaintenanceLockID so the scheduled sync path and
// manual forced rebuilds cannot race across server nodes.
//
// A build index that fails before it is published is deleted again, and a
// rebuild first deletes `<prefix>_rebuild_*` leftovers of earlier runs (a
// process that died mid-rebuild never reached its own cleanup). The sync task
// retries a required rebuild every minute, so without both each failed attempt
// would leave another partial copy of the catalog on the Meilisearch instance.
func (i *CatalogSearchIndexer) rebuildLocked(
	ctx context.Context,
	progress SearchIndexProgressReporter,
	settings CatalogSearchSettings,
	client *meilisearchClient,
) (stats CatalogSearchIndexRebuildStats, err error) {
	stats = CatalogSearchIndexRebuildStats{Configured: true}

	rebuildEventHighWater, err := i.events.MaxEventID(ctx, SearchProviderMeilisearch)
	if err != nil {
		return stats, err
	}
	coveredEventIDs, rebuildEventHighWater, err := i.rebuildCoverage(ctx, rebuildEventHighWater)
	if err != nil {
		return stats, err
	}
	priorState, err := i.events.GetState(ctx, SearchProviderMeilisearch)
	if err != nil {
		return stats, err
	}
	totalDocs, err := countCatalogSearchEligibleDocuments(ctx, i.pool, settings.IndexTypes)
	if err != nil {
		return stats, err
	}

	reportSearchIndexProgress(progress, 0, "Removing unfinished catalog search indexes")
	removed, err := cleanupSupersededMeilisearchIndexes(ctx, client, settings.MeilisearchIndex, priorState.ActiveIndexUID, "")
	stats.RemovedIndexes = removed
	if err != nil {
		// Like the cleanup after a rebuild: disk on the Meilisearch instance,
		// not correctness. The next attempt retries it.
		slog.WarnContext(ctx, "catalog search: failed to remove unfinished meilisearch rebuild indexes", "component", "catalog", "err", err, "removed", removed)
	}

	buildIndexUID := fmt.Sprintf("%s_rebuild_%d", settings.MeilisearchIndex, time.Now().Unix())
	stats.ActiveIndexUID = buildIndexUID
	reportSearchIndexProgress(progress, 0, "Creating catalog search index")
	taskID, err := client.CreateIndex(ctx, buildIndexUID)
	if err != nil {
		return stats, err
	}
	published := false
	defer func() {
		// CreateIndex accepts an existing index, so a build uid that collides
		// with the active index (two rebuilds in one second) must never be
		// deleted here.
		if err != nil && !published && buildIndexUID != priorState.ActiveIndexUID {
			discardMeilisearchBuildIndex(ctx, client, buildIndexUID)
		}
	}()
	if err := client.WaitTask(ctx, taskID); err != nil {
		return stats, err
	}
	taskID, err = client.UpdateSettings(ctx, buildIndexUID, catalogSearchMeilisearchSettings(settings.Embedder, settings.SemanticEnabled, settings.BinaryQuantized))
	if err != nil {
		return stats, err
	}
	if err := client.WaitTask(ctx, taskID); err != nil {
		return stats, err
	}

	queuedTasks := make([]queuedMeilisearchTask, 0, settings.RebuildQueueDepth)
	submit := func(payload catalogSearchDocumentPayload) error {
		taskID, err := client.AddDocuments(ctx, buildIndexUID, payload.body)
		if err != nil {
			return err
		}
		queuedTasks = append(queuedTasks, queuedMeilisearchTask{
			task:     taskID,
			docCount: len(payload.docs),
			vecCount: catalogSearchVectorDocumentCount(payload.docs),
		})
		submitted := stats.DocumentCount + queuedDocumentCount(queuedTasks)
		reportSearchIndexProgress(progress, rebuildIndexingPercent(submitted, totalDocs), fmt.Sprintf("Submitted %d of %d catalog items", submitted, totalDocs))
		if len(queuedTasks) >= settings.RebuildQueueDepth {
			return waitNextMeilisearchTask(ctx, client, &queuedTasks, &stats, progress, totalDocs)
		}
		return nil
	}
	for _, loadAfter := range []catalogSearchDocumentLoader{i.LoadDocumentsAfter, i.loadEditionDocumentsAfter} {
		for lastID := ""; ; {
			docs, err := loadAfter(ctx, lastID, settings.RebuildBatchSize, settings.IndexTypes, settings.Embedder, settings.SemanticEnabled, settings.BinaryQuantized)
			if err != nil {
				return stats, err
			}
			if len(docs) == 0 {
				break
			}
			if err := forEachCatalogSearchDocumentPayload(docs, meilisearchMaxDocumentPayloadBytes, submit); err != nil {
				return stats, err
			}
			lastID = docs[len(docs)-1].ContentID
		}
	}
	for len(queuedTasks) > 0 {
		if err := waitNextMeilisearchTask(ctx, client, &queuedTasks, &stats, progress, totalDocs); err != nil {
			return stats, err
		}
	}
	docCount, err := client.Stats(ctx, buildIndexUID)
	if err != nil {
		return stats, err
	}
	stats.DocumentCount = docCount
	if vectorCount, err := i.countIndexedVectors(ctx, settings.IndexTypes); err == nil {
		stats.VectorDocCount = vectorCount
	}
	// Swap the state pointer BEFORE marking events processed. If the process
	// dies between the two, still-pending events simply replay into the new
	// active index as idempotent upserts on the next sync. The reverse order
	// would mark events processed while the old index is still active, losing
	// those changes from the served index until the next rebuild.
	//
	// The build index stops being discardable before the state write, not
	// after it: a write that committed but reported an error would otherwise
	// delete the index searches now use. If the write did fail, the next
	// rebuild's leftover cleanup removes the index.
	published = true
	if err := i.events.UpdateStateAfterRebuild(ctx, SearchProviderMeilisearch, buildIndexUID, catalogSearchMeilisearchSchemaVersion(settings.Embedder, settings.IndexTypes, settings.SemanticEnabled, settings.BinaryQuantized), catalogSearchMeilisearchSettingsFingerprint, docCount, rebuildEventHighWater); err != nil {
		return stats, err
	}
	for chunk := range slices.Chunk(coveredEventIDs, rebuildMarkChunkSize) {
		if err := i.events.MarkProcessed(ctx, chunk); err != nil {
			return stats, err
		}
	}
	reportSearchIndexProgress(progress, 95, "Removing superseded catalog search indexes")
	removed, err = cleanupSupersededMeilisearchIndexes(ctx, client, settings.MeilisearchIndex, buildIndexUID, priorState.ActiveIndexUID)
	stats.RemovedIndexes += removed
	if err != nil {
		// The new index is already active; a failed cleanup costs disk on the
		// Meilisearch instance, not correctness, and the next rebuild retries.
		slog.WarnContext(ctx, "catalog search: failed to remove superseded meilisearch indexes", "component", "catalog", "err", err, "removed", removed)
	}
	setSearchIndexTaskResult(progress, stats)
	reportSearchIndexProgress(progress, 100, fmt.Sprintf("Rebuilt catalog search index with %d documents", docCount))
	return stats, nil
}

// rebuildCoverage returns the events a rebuild covers, those pending before it
// scans, and highWater raised to the last of them. Event IDs come from a
// sequence, so a transaction can hold an ID below the high-water mark and commit
// after the scan read its title. Marking every event up to the mark would mark
// that one processed without indexing it; marking only the IDs read here leaves
// it, and any event committed later, pending for the next sync. An event that
// commits between the caller's high-water read and this one is covered too, and
// PruneProcessed never prunes above the published mark, so the mark follows it.
func (i *CatalogSearchIndexer) rebuildCoverage(ctx context.Context, highWater int64) ([]int64, int64, error) {
	ids, err := i.events.PendingEventIDs(ctx, SearchProviderMeilisearch)
	if err != nil {
		return nil, 0, err
	}
	if len(ids) > 0 {
		highWater = max(highWater, ids[len(ids)-1])
	}
	return ids, highWater, nil
}

// rebuildMarkChunkSize is how many events one statement marks processed after a
// rebuild publishes, so a long backlog is not one huge parameter array.
const rebuildMarkChunkSize = 10_000

// rebuildIndexingPercent maps rebuild document progress onto the 5-90% band of
// the task's progress bar (index creation sits below, finalization above).
func rebuildIndexingPercent(done, total int) float64 {
	if total <= 0 {
		return 50
	}
	if done > total {
		done = total
	}
	return 5 + 85*float64(done)/float64(total)
}

// cleanupSupersededMeilisearchIndexes deletes indexes this rebuild has made
// unreachable: the previously active index and any `<prefix>_rebuild_*`
// leftovers from failed or superseded runs. Without it, every rebuild leaks a
// full copy of the catalog on the Meilisearch instance. With previousActiveUID
// empty it removes only the `<prefix>_rebuild_*` leftovers other than
// activeUID, which is how a rebuild clears them before it starts.
func cleanupSupersededMeilisearchIndexes(ctx context.Context, client *meilisearchClient, indexPrefix, activeUID, previousActiveUID string) (int, error) {
	uids, err := client.ListIndexUIDs(ctx)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, uid := range staleCatalogSearchIndexUIDs(uids, indexPrefix, activeUID, previousActiveUID) {
		task, err := client.DeleteIndex(ctx, uid)
		if err != nil {
			return removed, err
		}
		if err := client.WaitTask(ctx, task); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

// discardMeilisearchBuildIndex deletes the index of a failed rebuild, best
// effort. It runs on a context detached from ctx's cancellation, because a
// canceled rebuild is one of the failures it cleans up after, and bounded by
// meilisearchIndexingTimeout. A failure is logged; the next rebuild's leftover
// cleanup removes the index then.
func discardMeilisearchBuildIndex(ctx context.Context, client *meilisearchClient, uid string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), meilisearchIndexingTimeout)
	defer cancel()
	task, err := client.DeleteIndex(cleanupCtx, uid)
	if err == nil {
		err = client.WaitTask(cleanupCtx, task)
	}
	if err != nil {
		slog.WarnContext(ctx, "catalog search: failed to delete the index of a failed rebuild", "component", "catalog", "index", uid, "err", err)
	}
}

// staleCatalogSearchIndexUIDs selects which index uids a finished rebuild
// should delete: every `<prefix>_rebuild_` index except the newly active one,
// plus the previously active index (which may predate the rebuild naming
// scheme). Indexes outside the prefix are never touched, so a shared
// Meilisearch instance stays safe.
func staleCatalogSearchIndexUIDs(uids []string, indexPrefix, activeUID, previousActiveUID string) []string {
	rebuildPrefix := indexPrefix + "_rebuild_"
	var stale []string
	for _, uid := range uids {
		if uid == "" || uid == activeUID {
			continue
		}
		if strings.HasPrefix(uid, rebuildPrefix) || uid == previousActiveUID {
			stale = append(stale, uid)
		}
	}
	return stale
}

func waitNextMeilisearchTask(
	ctx context.Context,
	client *meilisearchClient,
	queue *[]queuedMeilisearchTask,
	stats *CatalogSearchIndexRebuildStats,
	progress SearchIndexProgressReporter,
	totalDocs int,
) error {
	if len(*queue) == 0 {
		return nil
	}
	next := (*queue)[0]
	*queue = (*queue)[1:]
	if err := client.WaitTask(ctx, next.task); err != nil {
		return err
	}
	stats.DocumentCount += next.docCount
	stats.VectorDocCount += next.vecCount
	reportSearchIndexProgress(progress, rebuildIndexingPercent(stats.DocumentCount, totalDocs), fmt.Sprintf("Indexed %d of %d catalog items", stats.DocumentCount, totalDocs))
	return nil
}

func queuedDocumentCount(queue []queuedMeilisearchTask) int {
	total := 0
	for _, task := range queue {
		total += task.docCount
	}
	return total
}

// catalogSearchDocumentPayload is one documents request: docs encoded as the
// JSON array body.
type catalogSearchDocumentPayload struct {
	body json.RawMessage
	docs []catalogSearchDocument
}

// forEachCatalogSearchDocumentPayload encodes docs once, in order, and hands
// send consecutive payloads whose bodies are each at most maxBytes long
// (maxBytes <= 0 means one payload). A document too large for maxBytes on its
// own goes alone. The size is the encoded size, so a payload of vector
// documents fills the cap whatever the model's real dimensions: a vector
// zero-padded to the canonical dimensions encodes far smaller than a full one.
// Only the payload being built is held, and send gets it before the next one
// starts.
func forEachCatalogSearchDocumentPayload(docs []catalogSearchDocument, maxBytes int, send func(catalogSearchDocumentPayload) error) error {
	var (
		body    []byte
		start   int
		scratch bytes.Buffer
	)
	enc := json.NewEncoder(&scratch)
	for idx := range docs {
		scratch.Reset()
		if err := enc.Encode(&docs[idx]); err != nil {
			return fmt.Errorf("encode catalog search document %q: %w", docs[idx].ContentID, err)
		}
		encoded := bytes.TrimSuffix(scratch.Bytes(), []byte("\n"))
		// The separator before the document and the closing bracket after it.
		if idx > start && maxBytes > 0 && len(body)+1+len(encoded)+1 > maxBytes {
			if err := send(catalogSearchDocumentPayload{body: append(body, ']'), docs: docs[start:idx]}); err != nil {
				return err
			}
			body, start = nil, idx
		}
		if idx == start {
			body = append(body, '[')
		} else {
			body = append(body, ',')
		}
		body = append(body, encoded...)
	}
	if start < len(docs) {
		return send(catalogSearchDocumentPayload{body: append(body, ']'), docs: docs[start:]})
	}
	return nil
}

func (i *CatalogSearchIndexer) loadClient(ctx context.Context) (CatalogSearchSettings, *meilisearchClient, bool, error) {
	settings, ok, err := i.loadMeilisearchRuntime(ctx)
	if err != nil || !ok {
		return settings, nil, ok, err
	}
	i.clientMu.Lock()
	defer i.clientMu.Unlock()
	if i.client == nil || i.clientURL != settings.MeilisearchURL || i.clientKey != settings.MeilisearchAPIKey {
		client, err := newMeilisearchClient(settings.MeilisearchURL, settings.MeilisearchAPIKey, meilisearchIndexingTimeout)
		if err != nil {
			return settings, nil, false, err
		}
		i.client, i.clientURL, i.clientKey = client, settings.MeilisearchURL, settings.MeilisearchAPIKey
	}
	return settings, i.client, true, nil
}

func (i *CatalogSearchIndexer) loadMeilisearchRuntime(ctx context.Context) (CatalogSearchSettings, bool, error) {
	if i != nil && i.runtime != nil {
		settings := *i.runtime
		if i.settingsStore != nil {
			var err error
			settings, err = LoadCatalogSearchSettings(ctx, i.settingsStore)
			if err != nil {
				return settings, false, err
			}
		}
		applyCatalogSearchStartupSettings(&settings, *i.runtime)
		if settings.Provider != SearchProviderMeilisearch || strings.TrimSpace(settings.MeilisearchURL) == "" {
			return settings, false, nil
		}
		return settings, true, nil
	}
	settings, err := LoadCatalogSearchSettings(ctx, i.settingsStore)
	if err != nil {
		return settings, false, err
	}
	if settings.Provider != SearchProviderMeilisearch || strings.TrimSpace(settings.MeilisearchURL) == "" {
		return settings, false, nil
	}
	return settings, true, nil
}

func (i *CatalogSearchIndexer) runtimeMatchesDesiredSettings(ctx context.Context, runtime CatalogSearchSettings) (bool, error) {
	if i == nil || i.runtime == nil || i.settingsStore == nil {
		return true, nil
	}
	desired, err := LoadCatalogSearchSettings(ctx, i.settingsStore)
	if err != nil {
		return false, err
	}
	return catalogSearchMaintenanceTargetEqual(runtime, desired), nil
}

func applyCatalogSearchStartupSettings(settings *CatalogSearchSettings, startup CatalogSearchSettings) {
	settings.Provider = startup.Provider
	settings.MeilisearchURL = startup.MeilisearchURL
	settings.MeilisearchAPIKey = startup.MeilisearchAPIKey
	settings.MeilisearchIndex = startup.MeilisearchIndex
	settings.IndexTypes = slices.Clone(startup.IndexTypes)
	settings.SemanticEnabled = startup.SemanticEnabled
	settings.Embedder = startup.Embedder
	settings.BinaryQuantized = startup.BinaryQuantized
}

func catalogSearchMaintenanceTargetEqual(left, right CatalogSearchSettings) bool {
	return left.Provider == right.Provider &&
		left.MeilisearchURL == right.MeilisearchURL &&
		left.MeilisearchAPIKey == right.MeilisearchAPIKey &&
		left.MeilisearchIndex == right.MeilisearchIndex &&
		slices.Equal(left.IndexTypes, right.IndexTypes) &&
		left.SemanticEnabled == right.SemanticEnabled &&
		left.Embedder == right.Embedder &&
		left.BinaryQuantized == right.BinaryQuantized
}

func (i *CatalogSearchIndexer) CheckConnection(ctx context.Context, settings CatalogSearchSettings) error {
	if settings.Provider != SearchProviderMeilisearch {
		return nil
	}
	client, err := newMeilisearchClient(settings.MeilisearchURL, settings.MeilisearchAPIKey, settings.Timeout)
	if err != nil {
		return err
	}
	return client.checkConnection(ctx, settings.MeilisearchIndex)
}

// meilisearchPeopleAttribute is the indexed document's cast and crew names.
const meilisearchPeopleAttribute = "people"

// catalogSearchMeilisearchSettings is every index setting Silo applies: the
// index settings plus, with semantic search on, the embedder.
func catalogSearchMeilisearchSettings(embedder string, semanticEnabled, binaryQuantized bool) map[string]any {
	settings := catalogSearchMeilisearchIndexSettings()
	if semanticEnabled {
		embedder, err := NormalizeCatalogSearchEmbedderName(embedder)
		if err != nil {
			embedder = DefaultMeilisearchEmbedder
		}
		settings["embedders"] = catalogSearchMeilisearchEmbedderSettings(embedder, binaryQuantized)
	}
	return settings
}

// catalogSearchMeilisearchSettingsFingerprint identifies
// catalogSearchMeilisearchIndexSettings. catalog_search_index_state records the
// fingerprint the active index was last brought to; the sync task applies the
// settings in place when the two differ. json.Marshal writes map keys sorted,
// so equal settings give equal fingerprints.
var catalogSearchMeilisearchSettingsFingerprint = func() string {
	data, err := json.Marshal(catalogSearchMeilisearchIndexSettings())
	if err != nil {
		panic(fmt.Sprintf("encode catalog search index settings: %v", err))
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}()

// catalogSearchMeilisearchIndexSettings is the part of the index settings that
// Meilisearch can change on an existing index: everything but the embedder,
// which is part of the schema identity (catalogSearchMeilisearchSchemaVersion)
// because changing it needs new vectors. A change here needs no rebuild and no
// schema version bump; the sync task applies it in place.
func catalogSearchMeilisearchIndexSettings() map[string]any {
	return map[string]any{
		"displayedAttributes":  []string{"content_id", "type", "edition_id"},
		"filterableAttributes": []string{"type", "library_ids", "editions", "edition_formats", "edition_rating_age", "edition_advisory_age"},
		// The overview and tagline are not indexed. A word that appears
		// once in a synopsis made unrelated titles outrank the one searched
		// for, and descriptive searches drew enough synopsis hits to bury
		// the matches by meaning. The item's embedding covers the synopsis
		// by sense; genres and keywords keep themes searchable by word.
		"searchableAttributes": []string{
			"title",
			"original_title",
			"sort_title",
			"title_variants",
			meilisearchPeopleAttribute,
			"studios",
			"networks",
			"genres",
			"keywords",
			// Last, so a title that is a number ("1917") still ranks its
			// title match above items released that year, while "dune
			// 2021" can match the year of Dune (2021).
			"year", //nolint:goconst // A Meilisearch document attribute, not a sort field.
		},
		// Meilisearch's default rules with type_rank after sort, then
		// popularity as the final tiebreak between hits that tie on
		// everything else (same title, no year in the search). The default
		// order is deliberate: typo ahead of
		// attributeRank keeps an exact cast match ("tom hanks") above titles
		// that are one letter off ("Idle Hands"). A custom rule needs no
		// sortableAttributes entry. Searches cut a keyword ranking at its
		// first hit that matches fewer words, with more typos, or with its
		// words further apart than the best hit (meilisearchKeywordMatchCount),
		// which is right only while words, typo and proximity lead this list.
		// type_rank comes right after attributeRank and sort: among hits that
		// match as well in the same attribute, a movie or series ranks ahead
		// of an episode, whatever their word position or exactness, while a
		// title match still ranks ahead of a genre or keyword match. Changing
		// where it sits is a settings change; dropping the field is a schema
		// change.
		"rankingRules": []string{
			"words",
			"typo",
			"proximity",
			"attributeRank",
			"sort",
			"type_rank:asc",
			"wordPosition",
			"exactness",
			"popularity:desc",
		},
		// A typo combined with prefix matching turns a short word into
		// unrelated names ("scrubs" matched "Srubshchik" and "Shrubsole"),
		// so people match only as typed. Titles keep typo tolerance.
		"typoTolerance": map[string]any{
			"disableOnAttributes": []string{meilisearchPeopleAttribute},
		},
		"pagination": map[string]any{
			"maxTotalHits": meilisearchCandidateScanCap,
		},
	}
}

func reportSearchIndexProgress(progress SearchIndexProgressReporter, percent float64, message string) {
	if progress != nil {
		progress.Report(percent, message)
	}
}

func setSearchIndexTaskResult(progress SearchIndexProgressReporter, result any) {
	if progress == nil {
		return
	}
	data, err := json.Marshal(result)
	if err == nil {
		progress.SetResultData(data)
	}
}

type catalogSearchDocument struct {
	ContentID     string   `json:"content_id"`
	Type          string   `json:"type"`
	Title         string   `json:"title"`
	SortTitle     string   `json:"sort_title,omitempty"`
	OriginalTitle string   `json:"original_title,omitempty"`
	Aliases       []string `json:"-"`
	TitleVariants []string `json:"title_variants,omitempty"`
	Year          int      `json:"year,omitempty"`
	Genres        []string `json:"genres,omitempty"`
	Studios       []string `json:"studios,omitempty"`
	Networks      []string `json:"networks,omitempty"`
	Countries     []string `json:"countries,omitempty"`
	Keywords      []string `json:"keywords,omitempty"`
	People        []string `json:"people,omitempty"`
	LibraryIDs    []int32  `json:"library_ids,omitempty"`
	// Only a book has these. A viewer with limits must not find a book by the text of an
	// edition that they may not see, so they search documents that have the text of one
	// edition each, and the database says whether they may see it. Editions tells the
	// documents of books apart. A book with several editions has one under its own ID with
	// the text of all of them, for everyone else (documentOfAllEditions), and one for each
	// edition under that one's ID (documentOfOneEdition). A book with a single edition has
	// one document, which serves both (documentOfOnlyEdition).
	//
	// EditionID is the edition that a document has the text of, unless it has that of all,
	// and the ages are the minimum ages of that edition, noEditionAge for none. The
	// formats, as the libraries, are those of the whole book: a search in one of them
	// finds a book there by any edition that the viewer may see.
	Editions           string               `json:"editions,omitempty"`
	EditionID          string               `json:"edition_id,omitempty"`
	EditionFormats     []string             `json:"edition_formats,omitempty"`
	EditionRatingAge   *int32               `json:"edition_rating_age,omitempty"`
	EditionAdvisoryAge *int32               `json:"edition_advisory_age,omitempty"`
	SchemaVersion      int                  `json:"schema_version"`
	Vectors            map[string][]float32 `json:"_vectors,omitempty"`
	// VectorOf is the item whose embedding the document has, "" for none.
	VectorOf string `json:"-"`
	// Popularity orders hits that tie on every other ranking rule. Always
	// sent: Meilisearch leaves a custom ranking rule undefined for documents
	// that lack its attribute.
	Popularity int64 `json:"popularity"`
	// TypeRank puts every other type ahead of episodes among hits that match
	// equally well in the same attribute (catalogSearchTypeRank). Always sent,
	// as Popularity is.
	TypeRank int `json:"type_rank"`
	// DocDigest and VectorDigest fingerprint the document and its vector so a
	// sync can skip what the index already holds (see
	// setCatalogSearchDocumentDigests). Neither is a searchable, filterable or
	// displayed attribute, so Meilisearch stores them and never reads them.
	DocDigest    string `json:"doc_digest,omitempty"`
	VectorDigest string `json:"vector_digest,omitempty"`
}

const (
	documentOfAllEditions = "all"
	documentOfOneEdition  = "one"
	documentOfOnlyEdition = "only"
	// noEditionAge stands in the document of a book for an edition without an age.
	noEditionAge = -1
)

// catalogSearchTypeRank is a document's type_rank: 1 for an episode, 0 for
// every other type. An episode often has the same title as a film or series
// ("Pressure", "Apocalypse Now"), and the index's other rules tie the two, so
// without it the episodes, which far outnumber the film, fill the first page.
func catalogSearchTypeRank(itemType string) int {
	if itemType == "episode" { //nolint:goconst // The indexed document type.
		return 1
	}
	return 0
}

// catalogSearchDocumentLoader returns up to limit documents, in the order of their IDs, that
// come after one. It returns none at the end.
type catalogSearchDocumentLoader func(ctx context.Context, afterContentID string, limit int, itemTypes []string, embedder string, semanticEnabled, binaryQuantized bool) ([]catalogSearchDocument, error)

func (i *CatalogSearchIndexer) LoadDocumentsAfter(ctx context.Context, afterContentID string, limit int, itemTypes []string, embedder string, semanticEnabled, binaryQuantized bool) ([]catalogSearchDocument, error) {
	if i == nil || i.pool == nil || limit <= 0 {
		return nil, nil
	}
	typeFilter := normalizeCatalogSearchItemTypes(itemTypes)
	args := []any{afterContentID, limit}
	typeArg := 0
	if len(typeFilter) > 0 {
		typeArg = 3
		args = append(args, typeFilter)
	}
	rows, err := i.pool.Query(ctx, mixedCatalogSearchDocumentSQL(
		`mi.content_id > $1`, `e.content_id > $1`, typeArg, "LIMIT $2"), args...)
	if err != nil {
		return nil, err
	}
	docs, err := scanCatalogSearchDocuments(rows)
	if err != nil {
		return nil, err
	}
	return docs, i.finishDocuments(ctx, docs, itemTypes, embedder, semanticEnabled, binaryQuantized)
}

// loadEditionDocumentsAfter is LoadDocumentsAfter for the documents of single editions.
func (i *CatalogSearchIndexer) loadEditionDocumentsAfter(ctx context.Context, afterContentID string, limit int, itemTypes []string, embedder string, semanticEnabled, binaryQuantized bool) ([]catalogSearchDocument, error) {
	docs, err := i.loadEditionDocuments(ctx, itemTypes, "be.edition_content_id > $1", "LIMIT $2", afterContentID, limit)
	if err != nil {
		return nil, err
	}
	return docs, i.finishDocuments(ctx, docs, itemTypes, embedder, semanticEnabled, binaryQuantized)
}

func (i *CatalogSearchIndexer) loadEditionDocuments(ctx context.Context, itemTypes []string, where, limit string, args ...any) ([]catalogSearchDocument, error) {
	if types := normalizeCatalogSearchItemTypes(itemTypes); len(types) > 0 && !slices.Contains(types, bookItemType) {
		return nil, nil
	}
	rows, err := i.pool.Query(ctx, editionSearchDocumentSQL(where, limit), args...)
	if err != nil {
		return nil, err
	}
	return scanCatalogSearchDocuments(rows)
}

func (i *CatalogSearchIndexer) finishDocuments(ctx context.Context, docs []catalogSearchDocument, itemTypes []string, embedder string, semanticEnabled, binaryQuantized bool) error {
	setCatalogSearchDocumentSchemaVersion(docs, catalogSearchMeilisearchSchemaVersion(embedder, itemTypes, semanticEnabled, binaryQuantized))
	if err := i.attachDocumentVectors(ctx, docs, embedder, semanticEnabled); err != nil {
		return err
	}
	return setCatalogSearchDocumentDigests(docs)
}

// LoadDocumentsByIDs returns the documents that the index holds under contentIDs. A linked
// edition can have one too; the documents of a book are those of withBooksOfTitles.
func (i *CatalogSearchIndexer) LoadDocumentsByIDs(ctx context.Context, contentIDs []string, itemTypes []string, embedder string, semanticEnabled, binaryQuantized bool) ([]catalogSearchDocument, error) {
	contentIDs = compactNonEmptyStrings(contentIDs)
	if i == nil || i.pool == nil || len(contentIDs) == 0 {
		return nil, nil
	}
	typeFilter := normalizeCatalogSearchItemTypes(itemTypes)
	args := []any{contentIDs}
	typeArg := 0
	if len(typeFilter) > 0 {
		typeArg = 2
		args = append(args, typeFilter)
	}
	rows, err := i.pool.Query(ctx, mixedCatalogSearchDocumentSQL(
		`mi.content_id = ANY($1)`, `e.content_id = ANY($1)`, typeArg, ""), args...)
	if err != nil {
		return nil, err
	}
	docs, err := scanCatalogSearchDocuments(rows)
	if err != nil {
		return nil, err
	}
	ofEditions, err := i.loadEditionDocuments(ctx, itemTypes, "be.edition_content_id = ANY($1)", "", contentIDs)
	if err != nil {
		return nil, err
	}
	docs = append(docs, ofEditions...)
	return docs, i.finishDocuments(ctx, docs, itemTypes, embedder, semanticEnabled, binaryQuantized)
}

// mixedCatalogSearchDocumentSQL first pages narrow IDs across both physical
// sources, then aggregates people and library memberships only for that batch.
// This keeps rebuild work proportional to RebuildBatchSize rather than the
// total number of catalog rows.
func mixedCatalogSearchDocumentSQL(mediaPredicate, episodePredicate string, typeArg int, limitClause string) string {
	mediaTypePredicate := ""
	episodeTypePredicate := ""
	if typeArg > 0 {
		mediaTypePredicate = fmt.Sprintf(" AND mi.type = ANY($%d)", typeArg)
		episodeTypePredicate = fmt.Sprintf(" AND 'episode' = ANY($%d)", typeArg)
	}
	return fmt.Sprintf(`
		WITH candidates AS (
			SELECT mi.content_id, mi.type
			FROM media_items mi
			WHERE %s
			  AND %s%s
			UNION ALL
			SELECT e.content_id, 'episode'::text AS type
			FROM episodes e
			JOIN media_items si ON si.content_id = e.series_id AND si.type = 'series'
			WHERE %s%s
			  AND EXISTS (SELECT 1 FROM episode_libraries el WHERE el.episode_id = e.content_id)
			ORDER BY content_id ASC
			%s
		)
		SELECT * FROM (
			SELECT
				mi.content_id,
				mi.type,
				COALESCE(mi.title, ''),
				COALESCE(mi.sort_title, ''),
				COALESCE(mi.original_title, ''),
				COALESCE(aliases.titles, ARRAY[]::text[]),
				COALESCE(mi.year, 0),
				COALESCE(mi.genres, ARRAY[]::text[]),
				COALESCE(mi.studios, ARRAY[]::text[]),
				COALESCE(mi.networks, ARRAY[]::text[]),
				COALESCE(mi.countries, ARRAY[]::text[]),
				COALESCE(mi.keywords, ARRAY[]::text[]),
				COALESCE(people.names, ARRAY[]::text[]),
				COALESCE(libraries.ids, ARRAY[]::integer[]),
				-- Popularity is the largest vote count any rating source
				-- holds for the item; an item no source counts votes for
				-- ranks as 0. It reads the sources, not
				-- media_items.tmdb_vote_count, because IMDb's count covers
				-- more of a library than TMDB's. A vote-count change writes
				-- no search event (it would flood the outbox on every
				-- metadata refresh), so the indexed value refreshes when the
				-- document is reindexed for another reason or rebuilt.
				COALESCE(popularity.votes, 0),
				CASE WHEN mi.type <> 'book' THEN '' WHEN editions.only_one IS NULL THEN '%[8]s' ELSE '%[11]s' END,
				COALESCE(editions.only_one, ''),
				editions.formats,
				CASE WHEN editions.only_one IS NOT NULL THEN editions.rating_age END,
				CASE WHEN editions.only_one IS NOT NULL THEN editions.advisory_age END,
				mi.content_id AS vector_of
			FROM candidates c
			JOIN media_items mi ON c.type <> 'episode' AND mi.content_id = c.content_id
			-- A book is found by the titles and aliases of its editions too. A change
			-- of an edition reindexes its book (withBooksOfTitles).
			LEFT JOIN LATERAL (
				SELECT array_agg(DISTINCT named.title ORDER BY named.title) FILTER (WHERE btrim(named.title) <> '') AS titles
				FROM (
					SELECT mia.title FROM media_item_aliases mia
					WHERE mia.content_id = mi.content_id
					UNION ALL
					SELECT unnest(ARRAY[edition.title, edition.original_title]) FROM book_editions be
					JOIN media_items edition ON edition.content_id = be.edition_content_id
					WHERE be.work_content_id = mi.content_id AND mi.type = 'book'
					UNION ALL
					SELECT mia.title FROM book_editions be
					JOIN media_item_aliases mia ON mia.content_id = be.edition_content_id
					WHERE be.work_content_id = mi.content_id AND mi.type = 'book'
				) named
			) aliases ON true
			-- People are listed in billing order: each person's best credit
			-- position, with the lead actor, director and writer of an item
			-- sharing the front. Meilisearch ranks a match nearer the start
			-- of an attribute higher, so a search for a name puts the titles
			-- that person leads ahead of ones they have a small part in. An
			-- alphabetical list would instead favor items with short casts.
			-- A book has the people of all its editions, as it has their titles. Its
			-- own are copied from those, unless an admin locked them.
			LEFT JOIN LATERAL (
				SELECT array_agg(credited.name ORDER BY credited.billing, credited.kind, credited.name) AS names
				FROM (
					SELECT p.name,
					       min(COALESCE(ip.sort_order, 2147483647)) AS billing,
					       min(ip.kind) AS kind
					FROM item_people ip
					JOIN people p ON p.id = ip.person_id
					WHERE ip.content_id = ANY(ARRAY(
						SELECT mi.content_id WHERE mi.type <> 'book' OR mi.locked_fields && ARRAY[%[9]d, %[10]d]
						UNION ALL
						SELECT be.edition_content_id FROM book_editions be WHERE be.work_content_id = mi.content_id
					  ))
					  AND p.name IS NOT NULL AND p.name <> ''
					GROUP BY p.name
				) credited
			) people ON true
			LEFT JOIN LATERAL (
				SELECT array_agg(DISTINCT mil.media_folder_id ORDER BY mil.media_folder_id) AS ids
				FROM media_item_libraries mil
				WHERE mil.content_id = mi.content_id
			) libraries ON true
			LEFT JOIN LATERAL (
				SELECT max(rs.votes) AS votes
				FROM media_item_rating_sources rs
				WHERE rs.content_id = mi.content_id
			) popularity ON true
			LEFT JOIN LATERAL (
				SELECT array_agg(DISTINCT edition.type) AS formats,
				       CASE WHEN COUNT(*) = 1 AND bool_and(be.shown_order = 1) THEN MIN(be.edition_content_id) END AS only_one,
				       MIN(COALESCE(edition.content_rating_age, %[7]d)) AS rating_age,
				       MIN(COALESCE(edition.advisory_age, %[7]d)) AS advisory_age
				FROM book_editions be
				JOIN media_items edition ON edition.content_id = be.edition_content_id
				WHERE be.work_content_id = mi.content_id AND mi.type = 'book'
			) editions ON true
			UNION ALL
			-- An episode's document reads these episode columns: content_id,
			-- series_id (the join to its series), title, episode_number and
			-- air_date, plus its episode_libraries rows. The episodes update
			-- trigger (catalog_search_capture_episode_update) ignores every other
			-- column, so a column read here must come off its ignore list.
			SELECT
				e.content_id,
				'episode'::text,
				COALESCE(NULLIF(BTRIM(e.title), ''), 'Episode ' || e.episode_number::text),
				COALESCE(NULLIF(BTRIM(e.title), ''), 'Episode ' || e.episode_number::text),
				''::text,
				ARRAY[]::text[],
				COALESCE(EXTRACT(YEAR FROM e.air_date)::integer, 0),
				ARRAY[]::text[], ARRAY[]::text[], ARRAY[]::text[], ARRAY[]::text[], ARRAY[]::text[], ARRAY[]::text[],
				COALESCE(libraries.ids, ARRAY[]::integer[]),
				0::bigint,
				'', '', NULL::text[], NULL::integer, NULL::integer, ''
			FROM candidates c
			JOIN episodes e ON c.type = 'episode' AND e.content_id = c.content_id
			LEFT JOIN LATERAL (
				SELECT array_agg(DISTINCT el.media_folder_id ORDER BY el.media_folder_id) AS ids
				FROM episode_libraries el
				WHERE el.episode_id = e.content_id
			) libraries ON true
		) documents
		ORDER BY content_id ASC`,
		mediaPredicate, catalogSearchListedSQL, mediaTypePredicate,
		episodePredicate, episodeTypePredicate, limitClause, noEditionAge, documentOfAllEditions,
		fieldCastLocked, fieldCrewLocked, documentOfOnlyEdition)
}

// editionDocumentWhere holds for a link be whose edition has a document of its own: all
// but the only edition of a book that is described by it, which mixedCatalogSearchDocumentSQL
// finds as only_one.
const editionDocumentWhere = `(be.shown_order <> 1 OR EXISTS (
			SELECT 1 FROM book_editions other
			WHERE other.work_content_id = be.work_content_id AND other.edition_content_id <> be.edition_content_id))`

// editionSearchDocumentSQL is mixedCatalogSearchDocumentSQL for the documents of single
// editions, those of the links be that where holds for. Each is the document that the book w
// would have if e were its only edition. The book would then have the text of e, except what
// an admin locked on it. The titles by which others know the book are translations of that
// of its source edition, and go to that one, as its embedding does.
func editionSearchDocumentSQL(where, limit string) string {
	shown := func(column string) string {
		return fmt.Sprintf("CASE WHEN %d = ANY(w.locked_fields) THEN w.%[2]s ELSE e.%[2]s END", bookTextLocks[column], column)
	}
	return fmt.Sprintf(`
		WITH candidates AS (
			SELECT be.edition_content_id, be.work_content_id, be.shown_order = 1 AS is_source
			FROM book_editions be
			WHERE %[1]s AND %[2]s
			ORDER BY be.edition_content_id
			%[3]s
		)
		SELECT e.content_id, w.type,
			COALESCE(%[4]s, ''), COALESCE(%[5]s, ''), COALESCE(%[6]s, ''),
			ARRAY(
				SELECT DISTINCT named.title FROM (
					SELECT unnest(ARRAY[e.title, e.original_title]) AS title
					UNION ALL
					SELECT mia.title FROM media_item_aliases mia
					WHERE mia.content_id = e.content_id OR c.is_source AND mia.content_id = w.content_id
				) named
				WHERE btrim(named.title) <> '' ORDER BY named.title
			),
			COALESCE(%[7]s, 0), COALESCE(%[8]s, '{}'::text[]),
			COALESCE(w.studios, '{}'::text[]), COALESCE(w.networks, '{}'::text[]), COALESCE(w.countries, '{}'::text[]), COALESCE(w.keywords, '{}'::text[]),
			ARRAY(
				SELECT p.name FROM item_people ip JOIN people p ON p.id = ip.person_id
				WHERE ip.content_id = ANY(ARRAY(SELECT e.content_id UNION ALL SELECT w.content_id WHERE w.locked_fields && ARRAY[%[9]d, %[10]d]))
				  AND p.name <> ''
				GROUP BY p.name
				ORDER BY min(COALESCE(ip.sort_order, 2147483647)), min(ip.kind), p.name
			),
			ARRAY(SELECT mil.media_folder_id FROM media_item_libraries mil WHERE mil.content_id = w.content_id ORDER BY 1),
			COALESCE((SELECT max(rs.votes) FROM media_item_rating_sources rs WHERE rs.content_id = w.content_id), 0),
			'%[11]s', e.content_id,
			ARRAY(SELECT DISTINCT sibling.type FROM book_editions be JOIN media_items sibling ON sibling.content_id = be.edition_content_id
				WHERE be.work_content_id = w.content_id ORDER BY 1),
			COALESCE(e.content_rating_age, %[12]d), COALESCE(e.advisory_age, %[12]d),
			CASE WHEN c.is_source THEN w.content_id ELSE '' END
		FROM candidates c
		JOIN media_items e ON e.content_id = c.edition_content_id
		JOIN media_items w ON w.content_id = c.work_content_id
		ORDER BY e.content_id`,
		where, editionDocumentWhere, limit,
		shown("title"), shown("sort_title"), shown("original_title"), shown("year"), shown("genres"),
		fieldCastLocked, fieldCrewLocked, documentOfOneEdition, noEditionAge)
}

func scanCatalogSearchDocuments(rows pgx.Rows) ([]catalogSearchDocument, error) {
	defer rows.Close()
	var docs []catalogSearchDocument
	for rows.Next() {
		var doc catalogSearchDocument
		if err := rows.Scan(
			&doc.ContentID,
			&doc.Type,
			&doc.Title,
			&doc.SortTitle,
			&doc.OriginalTitle,
			&doc.Aliases,
			&doc.Year,
			&doc.Genres,
			&doc.Studios,
			&doc.Networks,
			&doc.Countries,
			&doc.Keywords,
			&doc.People,
			&doc.LibraryIDs,
			&doc.Popularity,
			&doc.Editions,
			&doc.EditionID,
			&doc.EditionFormats,
			&doc.EditionRatingAge,
			&doc.EditionAdvisoryAge,
			&doc.VectorOf,
		); err != nil {
			return nil, err
		}
		doc.SchemaVersion = SearchMeilisearchSchemaVersion
		doc.TitleVariants = catalogSearchTitleVariants(doc)
		doc.TypeRank = catalogSearchTypeRank(doc.Type)
		docs = append(docs, doc)
	}
	return docs, rows.Err()
}

func (i *CatalogSearchIndexer) attachDocumentVectors(ctx context.Context, docs []catalogSearchDocument, embedder string, semanticEnabled bool) error {
	if !semanticEnabled || i == nil || i.pool == nil || len(docs) == 0 {
		return nil
	}
	embedder, err := NormalizeCatalogSearchEmbedderName(embedder)
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(docs))
	for _, doc := range docs {
		if doc.VectorOf != "" {
			ids = append(ids, doc.VectorOf)
		}
	}
	var vectors map[string][]float32
	if len(ids) > 0 {
		model, err := i.activeModel(ctx)
		if err != nil {
			return err
		}
		if vectors, err = loadCatalogSearchVectors(ctx, i.pool, ids, model); err != nil {
			return err
		}
	}
	// Always run the per-document pass: even an episode-only batch needs the
	// explicit `_vectors.<embedder>: null` opt-out on every document.
	setCatalogSearchDocumentVectors(docs, vectors, embedder)
	return nil
}

// activeModel returns the embedding model whose vectors documents carry, or
// "" for every model.
func (i *CatalogSearchIndexer) activeModel(ctx context.Context) (string, error) {
	if i.models == nil {
		return "", nil
	}
	model, err := i.models.ActiveEmbeddingModel(ctx)
	if err != nil {
		return "", fmt.Errorf("resolve active embedding model: %w", err)
	}
	return model, nil
}

// countIndexedVectors counts the items of itemTypes whose documents carry a vector,
// the way attachDocumentVectors chooses them. A book is one, whatever documents its
// editions have.
func (i *CatalogSearchIndexer) countIndexedVectors(ctx context.Context, itemTypes []string) (int, error) {
	model, err := i.activeModel(ctx)
	if err != nil {
		return 0, err
	}
	return countCatalogSearchVectorDocuments(ctx, i.pool, itemTypes, model)
}

const loadCatalogSearchVectorsSQL = `SELECT media_item_id, embedding::halfvec FROM media_item_embeddings WHERE media_item_id = ANY($1) AND ($2 = '' OR model = $2)`

// loadCatalogSearchVectors returns the stored vectors of contentIDs made by
// model ("" => any model). An item whose vector came from another model is
// absent, so its document opts out of semantic search until it is re-embedded.
func loadCatalogSearchVectors(ctx context.Context, pool *pgxpool.Pool, contentIDs []string, model string) (map[string][]float32, error) {
	contentIDs = compactNonEmptyStrings(contentIDs)
	if pool == nil || len(contentIDs) == 0 {
		return nil, nil
	}
	rows, err := pool.Query(ctx, loadCatalogSearchVectorsSQL, contentIDs, model)
	if err != nil {
		return nil, fmt.Errorf("load catalog search vectors: %w", err)
	}
	defer rows.Close()

	vectors := make(map[string][]float32, len(contentIDs))
	for rows.Next() {
		var contentID string
		var vector pgvector.HalfVector
		if err := rows.Scan(&contentID, &vector); err != nil {
			return nil, fmt.Errorf("scan catalog search vector: %w", err)
		}
		canonical, err := embeddingvectors.EnsureCanonicalDimensions(vector.Slice())
		if err != nil {
			return nil, fmt.Errorf("canonicalize catalog search vector for %s: %w", contentID, err)
		}
		vectors[contentID] = canonical
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate catalog search vectors: %w", err)
	}
	return vectors, nil
}

func setCatalogSearchDocumentVectors(docs []catalogSearchDocument, vectors map[string][]float32, embedder string) int {
	if len(docs) == 0 || strings.TrimSpace(embedder) == "" {
		return 0
	}
	count := 0
	for idx := range docs {
		// Episodes are keyword-only, but a userProvided embedder requires
		// every document to either supply vectors or opt out explicitly
		// with `_vectors.<embedder>: null`; omitting _vectors entirely
		// fails the whole indexing task.
		docs[idx].Vectors = map[string][]float32{embedder: nil}
		if vector := vectors[docs[idx].VectorOf]; len(vector) > 0 {
			docs[idx].Vectors[embedder] = vector
			count++
		}
	}
	return count
}

func setCatalogSearchDocumentSchemaVersion(docs []catalogSearchDocument, schemaVersion int) {
	for idx := range docs {
		docs[idx].SchemaVersion = schemaVersion
	}
}

func catalogSearchVectorDocumentCount(docs []catalogSearchDocument) int {
	count := 0
	for _, doc := range docs {
		if catalogSearchDocumentHasVector(doc) {
			count++
		}
	}
	return count
}

// catalogSearchDocumentHasVector reports whether doc carries a non-empty vector,
// not only the explicit `_vectors.<embedder>: null` opt-out.
func catalogSearchDocumentHasVector(doc catalogSearchDocument) bool {
	for _, vector := range doc.Vectors {
		if len(vector) > 0 {
			return true
		}
	}
	return false
}

// countCatalogSearchVectorDocuments returns the total number of embed-eligible
// items carrying a current-model embedding across the requested item types
// (nil/empty => all types). model="" counts every model. This is the numerator
// of catalogSemanticCoverageByType summed across types; it applies the same
// embed-eligibility predicate so it never counts vectors on ineligible
// (unmatched, non-book) items.
func countCatalogSearchVectorDocuments(ctx context.Context, q coverageQuerier, itemTypes []string, model string) (int, error) {
	if q == nil {
		return 0, nil
	}
	// Shares the eligibility + model + type predicate with
	// semanticCoverageByTypeSQL (the per-type numerator); this is the
	// same count summed across types. $1 is always referenced (the explicit
	// ::text[] cast lets Postgres infer the type when it is NULL), so a nil type
	// filter does not trip an "undetermined parameter" error.
	var typeArg any
	if typeFilter := normalizeCatalogSearchItemTypes(itemTypes); len(typeFilter) > 0 {
		typeArg = typeFilter
	}
	var count int
	if err := q.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM media_item_embeddings e
		JOIN media_items mi ON mi.content_id = e.media_item_id
		WHERE `+catalogSearchListedSQL+`
		  AND ($1::text[] IS NULL OR mi.type = ANY($1))
		  AND `+embeddingEligibleSQL+`
		  AND ($2 = '' OR e.model = $2)
	`, typeArg, model).Scan(&count); err != nil {
		return 0, fmt.Errorf("count catalog search vector documents: %w", err)
	}
	return count, nil
}

// countCatalogSearchEligibleDocuments counts the items a rebuild will index
// (nil/empty itemTypes => all types). It applies the same predicate as the
// document loaders — NOT the vector-eligibility predicate — so the total is an
// exact denominator for rebuild progress reporting. It takes the pool itself,
// not an interface, so the nil check sees a nil pool.
func countCatalogSearchEligibleDocuments(ctx context.Context, q *pgxpool.Pool, itemTypes []string) (int, error) {
	if q == nil {
		return 0, nil
	}
	var typeArg any
	if typeFilter := normalizeCatalogSearchItemTypes(itemTypes); len(typeFilter) > 0 {
		typeArg = typeFilter
	}
	var count int
	if err := q.QueryRow(ctx, `
		SELECT
			(SELECT COUNT(*)
			 FROM media_items mi
			 WHERE `+catalogSearchListedSQL+`
			   AND ($1::text[] IS NULL OR mi.type = ANY($1)))
			+
			(SELECT COUNT(*)
			 FROM episodes e
			 JOIN media_items si ON si.content_id = e.series_id AND si.type = 'series'
			 WHERE ($1::text[] IS NULL OR 'episode' = ANY($1))
			   AND EXISTS (SELECT 1 FROM episode_libraries el WHERE el.episode_id = e.content_id))
			+
			(SELECT COUNT(*)
			 FROM book_editions be
			 WHERE `+editionDocumentWhere+`
			   AND ($1::text[] IS NULL OR 'book' = ANY($1)))
	`, typeArg).Scan(&count); err != nil {
		return 0, fmt.Errorf("count catalog search eligible documents: %w", err)
	}
	return count, nil
}

// catalogSearchTitleVariants returns the spellings of a title a search may use,
// for the title_variants attribute. Meilisearch splits words at apostrophes and
// spaces and counts a query word that spans a split as a typo, and a search
// drops every hit with more typos than its best one
// (meilisearchKeywordMatchCount). So "queens gambit" and "bladerunner" need
// variants spelled that way to find "The Queen's Gambit" and "Blade Runner".
func catalogSearchTitleVariants(doc catalogSearchDocument) []string {
	var variants []string
	for _, title := range slices.Concat([]string{doc.Title, doc.SortTitle, doc.OriginalTitle}, doc.Aliases) {
		// normalizeTitleForComparison turns number words into digits, and the
		// query is sent as typed, so each spelling is indexed both ways.
		unquoted := titleApostrophes.Replace(title)
		variants = append(variants, title, normalizeTitleForComparison(title), unquoted, normalizeTitleForComparison(unquoted))
		// Episodes outnumber every other type, and each joined word is a new
		// word in the index, so they get none.
		if doc.Type != browseTypeEpisode {
			variants = append(variants, joinedTitleWordVariants(unquoted)...)
		}
	}
	return compactNonEmptyStrings(variants)
}

// titleApostrophes removes apostrophes and the marks typed for them, so
// "Queen's" reads "Queens".
var titleApostrophes = strings.NewReplacer("'", "", "`", "", "\u00b4", "", "\u2018", "", "\u2019", "", "\u02bc", "", "\u2032", "", "\uff07", "")

// joinedTitleWordMinRunes is the shortest word joined to its neighbor. A search
// matches its last word as a prefix, so joining short words or stopwords would
// make everyday words match unrelated titles: "these" would match "The Sea" as
// "thesea".
const joinedTitleWordMinRunes = 3

// joinedTitleWordVariants returns one variant for each pair of adjacent title
// words, with the pair written as one word between its neighbors, so both
// "bladerunner" and "bladerunner 2099" match "Blade Runner 2099" in order.
func joinedTitleWordVariants(title string) []string {
	words := strings.FieldsFunc(strings.ToLower(foldSearchDiacritics(title)), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	joinable := func(word string) bool {
		return utf8.RuneCountInString(word) >= joinedTitleWordMinRunes && word != "and" && !fuzzyStopwords[word] && !hasOnlyDigits(word)
	}
	var variants []string
	for i := 0; i+1 < len(words); i++ {
		if !joinable(words[i]) || !joinable(words[i+1]) {
			continue
		}
		near := []string{words[i] + words[i+1]}
		if i > 0 {
			near = slices.Insert(near, 0, words[i-1])
		}
		if i+2 < len(words) {
			near = append(near, words[i+2])
		}
		variants = append(variants, strings.Join(near, " "))
	}
	return variants
}

package bookworks

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

const (
	// progressInterval spaces the counts of what is left.
	progressInterval = 5 * time.Second
	// refreshInterval spaces the refreshes of caches and clients. Each makes
	// every open app read its lists again, and the server its audiobook groups.
	refreshInterval = 5 * time.Minute
	// searchInterval spaces the updates of the search index, and searchBatch is how
	// many items one write to it may hold. Each write takes seconds, so one for each
	// batch of books took most of the time of a run.
	searchInterval = 20 * time.Second
	searchBatch    = 5000
	// searchPause is how long Upgrade leaves the search index alone after it
	// failed. The events wait, and the server's own sync works them off as well.
	searchPause = 5 * time.Minute
)

// Upgrade gives the audiobooks and ebooks of a server their books: after the
// update that introduced books, after an older backup was restored, and for
// whatever scans left over.
//
// It keeps no state of its own. What is left to do is what has no book yet, so
// it can stop at any point, on any server, and the next run goes on from there.
// Each edition is one EnsureWork call, a short transaction of its own that is
// safe beside scans and other servers. Lists hide an edition from the moment
// that shows its book, so each book appears once throughout.
type Upgrade struct {
	Books *Service
	// Library limits it to one library. 0 means every library.
	Library int
	// Search, when set, brings the search index up to date as the books are
	// made, rather than leave it an event for each of them at the end.
	Search SearchIndex
	// Refresh, when set, tells caches and clients that a library's books changed.
	Refresh func(ctx context.Context, libraryID int)
}

// SearchIndex works off the events of catalog changes, one batch for each call.
// *catalog.CatalogSearchIndexer implements it.
type SearchIndex interface {
	SyncOutboxBatch(ctx context.Context, progress catalog.SearchIndexProgressReporter, size int) (catalog.CatalogSearchIndexSyncStats, error)
}

// UpgradeResult says what a run did. Waiting counts the editions without a book that a
// later run or the next full scan of their library tries again: those whose link failed,
// in this run or before, and those that a run left behind.
type UpgradeResult struct {
	Linked  int `json:"linked"`
	Failed  int `json:"failed"`
	Waiting int `json:"waiting"`
}

// Needed reports whether Run has anything to do.
func (u *Upgrade) Needed(ctx context.Context) (bool, error) {
	if unlinked, err := u.Books.EditionsWithoutWork(ctx, u.Library, "", 1); err != nil || len(unlinked) > 0 {
		return err == nil, err
	}
	if due, err := u.Books.dueRetries(ctx, u.Library, "", 1); err != nil || len(due) > 0 {
		return err == nil, err
	}
	if waiting, _, err := u.Books.pendingWorks(ctx, ""); err != nil || len(waiting) > 0 {
		return err == nil, err
	}
	var expired bool
	if err := u.Books.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM book_edition_changes WHERE created_at <= now() - `+undoWindow+`)`).Scan(&expired); err != nil || expired {
		return err == nil, err
	}
	missed := false
	if err := u.Books.missedEmbeddings(ctx, func([]embeddingCopy) (bool, error) {
		missed = true
		return false, nil
	}); err != nil || missed {
		return err == nil, err
	}
	if outdated, err := u.Books.outdatedSources(ctx, 1); err != nil || len(outdated) > 0 {
		return err == nil, err
	}
	for after := ""; ; {
		loose, last, err := u.Books.looseFolderLinks(ctx, after)
		if err != nil || last == "" || len(loose) > 0 {
			return len(loose) > 0, err
		}
		after = last
	}
}

// Run links every edition that has no book. With everything set, it goes through
// the linked ones as well, which changes nothing unless EnsureWork has learned
// something since they were linked.
//
// report is called now and then with the number of editions done and to do.
func (u *Upgrade) Run(ctx context.Context, everything bool, report func(done, total int)) (UpgradeResult, error) {
	r := &upgradeRun{Upgrade: u, set: unlinkedEditions, report: report, refreshed: time.Now(), changed: make(map[int]bool)}
	if everything {
		r.set = allEditions
	}
	err := r.run(ctx)
	// What was linked is committed, however the run ends.
	r.refresh(context.WithoutCancel(ctx))
	return r.result, err
}

type upgradeRun struct {
	*Upgrade
	set    editionSet
	report func(done, total int)
	total  int
	result UpgradeResult
	// changed holds the libraries whose books changed since they were refreshed.
	changed     map[int]bool
	refreshed   time.Time
	counted     time.Time
	searchAfter time.Time
}

func (r *upgradeRun) run(ctx context.Context) error {
	// First what a stopped server left half done, the books that another edition
	// should describe by now, and those that a folder does not tie any more. A book
	// that fails is logged and waits for the next call.
	if _, err := r.Books.pool.Exec(ctx, `DELETE FROM book_edition_changes WHERE created_at <= now() - `+undoWindow); err != nil {
		return fmt.Errorf("dropping changes of books that can no longer be undone: %w", err)
	}
	var refreshed error
	mark := func(works []string) { refreshed = errors.Join(refreshed, r.markChanged(ctx, works)) }
	for _, refresh := range []func(context.Context, func([]string)) error{r.Books.refreshPending, r.Books.refreshOutdated, r.Books.refreshFolderLinks} {
		if err := refresh(ctx, mark); err != nil {
			if ctx.Err() != nil {
				return err
			}
			slog.WarnContext(ctx, "bookworks: refreshing books failed, leaving them to the next run", "component", "bookworks", "error", err)
		}
	}
	if refreshed != nil {
		return refreshed
	}
	if err := r.Books.copyMissedEmbeddings(ctx); err != nil {
		return err
	}
	for after := ""; ; {
		if err := r.progress(ctx, after); err != nil {
			return err
		}
		editions, err := r.Books.editions(ctx, r.set, r.Library, after, r.Books.batch)
		if err != nil {
			return err
		}
		if len(editions) == 0 {
			break
		}
		if err := r.link(ctx, editions); err != nil {
			return err
		}
		if after == "" && len(editions) == r.Books.batch {
			r.Books.analyze(ctx)
		}
		after = editions[len(editions)-1]
	}
	// In ID order, so that each is tried once, whatever fails again.
	for after := ""; ; {
		due, err := r.Books.dueRetries(ctx, r.Library, after, r.Books.batch)
		if err != nil {
			return err
		}
		if len(due) == 0 {
			break
		}
		if err := r.link(ctx, due); err != nil {
			return err
		}
		after = due[len(due)-1]
	}
	var err error
	if r.result.Waiting, err = r.Books.waitingRetries(ctx, r.Library); err != nil {
		return err
	}
	// A link that failed is a retry, unless writing that down failed too.
	left, err := r.Books.countEditions(ctx, unlinkedEditions, r.Library, "")
	if err != nil {
		return err
	}
	r.result.Waiting += left
	return r.finishSearch(ctx)
}

// analyze tells PostgreSQL that the tables of books are no longer empty. After the
// update that brings them, each connection has planned its statements for empty
// tables, and reads whole ones for each book until the statistics change. That
// takes the autovacuum some minutes.
func (s *Service) analyze(ctx context.Context) {
	if _, err := s.pool.Exec(ctx, `ANALYZE book_editions, book_works, book_series`); err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "bookworks: analyzing the tables of books failed", "component", "bookworks", "error", err)
	}
}

// progress counts what is left rather than what was done: linking one edition
// links the others of its book too.
func (r *upgradeRun) progress(ctx context.Context, after string) error {
	if time.Since(r.counted) < progressInterval {
		return nil
	}
	left, err := r.Books.countEditions(ctx, r.set, r.Library, after)
	if err != nil {
		return err
	}
	r.counted, r.total = time.Now(), max(r.total, left)
	r.report(r.total-left, r.total)
	return nil
}

// link gives a batch of editions their books, and then does for the whole batch
// what does not belong in the transactions that hold books.
func (r *upgradeRun) link(ctx context.Context, editions []string) error {
	works, failures, _ := r.Books.ensureAll(ctx, editions)
	r.result.Linked += len(works)
	r.result.Failed += failures
	if ctx.Err() != nil || len(works) == 0 {
		return ctx.Err()
	}
	slices.Sort(works)
	ids := slices.Compact(works)
	if err := r.markChanged(ctx, ids); err != nil {
		return err
	}
	if err := r.Books.copyEmbeddings(ctx, ids); err != nil {
		return err
	}
	r.syncSearch(ctx, slices.Concat(ids, editions))
	if time.Since(r.refreshed) >= refreshInterval {
		r.refresh(ctx)
	}
	return ctx.Err()
}

// syncSearch merges the events of the batch, for the items in ids, and from time to
// time works off all that wait. A server without a search index has none.
func (r *upgradeRun) syncSearch(ctx context.Context, ids []string) {
	if r.Search == nil {
		return
	}
	if err := r.Books.mergeSearchEvents(ctx, ids); err != nil {
		slog.WarnContext(ctx, "bookworks: merging search events failed", "component", "bookworks", "error", err)
	}
	if time.Now().Before(r.searchAfter) {
		return
	}
	wait := searchInterval
	// Other changes come in meanwhile, and a rebuild of the index leaves the
	// events of the batches before.
	for range 5 {
		stats, err := r.Search.SyncOutboxBatch(ctx, nil, searchBatch)
		if err != nil {
			if ctx.Err() == nil {
				slog.WarnContext(ctx, "bookworks: updating the search index failed, leaving it to the next sync", "component", "bookworks", "error", err)
			}
			wait = searchPause
			break
		}
		if stats.Skipped || stats.Events < searchBatch {
			break
		}
	}
	r.searchAfter = time.Now().Add(wait)
}

// markChanged notes the libraries of works that changed for the next refresh.
func (r *upgradeRun) markChanged(ctx context.Context, works []string) error {
	if len(works) == 0 {
		return nil
	}
	libraries, err := librariesOf(ctx, r.Books.pool, works)
	if err != nil {
		return err
	}
	for _, id := range libraries {
		r.changed[id] = true
	}
	return nil
}

func (r *upgradeRun) refresh(ctx context.Context) {
	if r.Refresh != nil {
		for _, id := range slices.Sorted(maps.Keys(r.changed)) {
			r.Refresh(ctx, id)
		}
	}
	clear(r.changed)
	r.refreshed = time.Now()
}

// finishSearch works off the events that are left: a rebuild of the index keeps
// syncSearch out for as long as it runs. It gives up when that goes on, and
// leaves the rest to the server's own sync.
func (r *upgradeRun) finishSearch(ctx context.Context) error {
	if r.Search == nil || r.result.Linked == 0 {
		return nil
	}
	for skipped := 0; skipped < 12; {
		stats, err := r.Search.SyncOutboxBatch(ctx, nil, searchBatch)
		switch {
		case err != nil || !stats.Configured || !stats.Skipped && stats.Events == 0:
			return ctx.Err()
		case !stats.Skipped:
			skipped = 0
			continue
		}
		// The server's own sync holds the index for one batch.
		skipped++
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	return nil
}

// mergeSearchEvents leaves one waiting event for each item. A new book makes one
// for each library, one for its text and one for its embedding, and a sync takes
// a fixed number of events, each time with a write to the index. The newest
// stays: a sync that has read an older one may have read the item before the
// last change.
func (s *Service) mergeSearchEvents(ctx context.Context, ids []string) error {
	if _, err := s.pool.Exec(ctx, `
		DELETE FROM catalog_search_index_events e
		WHERE e.content_id = ANY($1::text[]) AND e.processed_at IS NULL AND e.action = 'upsert'
		  AND EXISTS (SELECT 1 FROM catalog_search_index_events newer
		              WHERE newer.content_id = e.content_id AND newer.provider = e.provider
		                AND newer.processed_at IS NULL AND newer.action = 'upsert' AND newer.id > e.id)`, ids); err != nil {
		return fmt.Errorf("merging search events: %w", err)
	}
	return nil
}

func librariesOf(ctx context.Context, q querier, ids []string) ([]int, error) {
	rows, err := q.Query(ctx, `SELECT DISTINCT media_folder_id FROM media_item_libraries WHERE content_id = ANY($1::text[]) ORDER BY 1`, ids)
	if err != nil {
		return nil, fmt.Errorf("reading the libraries of books: %w", err)
	}
	libraries, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return nil, fmt.Errorf("reading the libraries of books: %w", err)
	}
	return libraries, nil
}

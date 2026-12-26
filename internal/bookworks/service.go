// Package bookworks keeps one catalog item per book. The item, a work, is a
// media_items row of type "book"; the audiobooks and ebooks people have of it
// are its editions, linked in book_editions, and keep their own IDs, files and
// progress.
//
// EnsureWork is the only writer of works and links. Database triggers from the
// same migration as the tables keep what other writers change on editions in
// step: a work's library memberships are the union of its editions', its cover
// follows its source edition's, and it is deleted with its last edition.
//
// See docs/architecture/book-works.md.
package bookworks

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/database/readtx"
)

const (
	// ensureAttempts bounds how often EnsureWork starts over.
	ensureAttempts = 10
	ensureBackoff  = 25 * time.Millisecond
	lockWait       = 250 * time.Millisecond
	// noteWait bounds how long a failure may take to be noted.
	noteWait = 2 * time.Second
	// linkTogether is how many editions ensureAll links in one transaction. Nearly
	// every statement of one takes as long for a single edition. Other writers wait
	// for as long as the transaction holds their books, so there are not many more.
	linkTogether = 25
)

// errBooksChanged means another transaction changed the books between reading
// and locking them. EnsureWork starts over.
var errBooksChanged = errors.New("books changed while they were being linked")

// Service links editions to works and keeps the works current.
type Service struct {
	pool  *pgxpool.Pool
	items *catalog.ItemRepository
	// batch bounds each list that RefreshPending or LinkMissing reads.
	batch int
	// listsInFiles says that favorites and other lists are in a file for each
	// account (userdb.backend=sqlite), where a change of books cannot restore them.
	listsInFiles bool
}

// WithUserStoreOutsidePostgres sets that and returns the service.
func (s *Service) WithUserStoreOutsidePostgres(outside bool) *Service {
	s.listsInFiles = outside
	return s
}

func NewService(pool *pgxpool.Pool) *Service {
	return &Service{pool: pool, items: catalog.NewItemRepository(pool), batch: 500}
}

// EnsureWork gives an audiobook or ebook the work it belongs to, and returns
// that work's content ID. It applies the link rules to the stored data of the
// edition and of every edition related to it, so call it after that data is
// committed. It may create, promote or merge works, move editions out of one
// they no longer match, and refresh the affected works' own fields. Calling it
// again, or for another of those editions, changes nothing.
//
// It is safe on several servers at once. Each call is one transaction that
// locks the works in ID order, then the editions, then their library
// memberships, reads everything again, and starts over if it found a book it
// has not locked. An edition's data is committed before its call, so of two
// servers adding the same book at once, the later one sees the earlier one's
// edition and waits for its link.
//
// Every other writer goes from an edition or a membership to its work, through
// the triggers, so waiting for one could deadlock. EnsureWork never waits
// longer than lockWait, well before PostgreSQL looks for deadlocks, and then
// gives way and starts over.
//
// When it gives up, it notes the edition for LinkMissing to try again.
//
// An edition in no library, such as one the file removal grace holds, keeps
// the link it has and gets no new one. EnsureWork returns "" for it when it
// has none, and for an ID that is not an audiobook or ebook, including a manga
// chapter.
func (s *Service) EnsureWork(ctx context.Context, editionContentID string) (string, error) {
	editionContentID = strings.TrimSpace(editionContentID)
	if s == nil || s.pool == nil || editionContentID == "" {
		return "", nil
	}
	workID, err := s.ensureRetrying(ctx, editionContentID)
	if err != nil {
		err = fmt.Errorf("linking edition %s to its book: %w", editionContentID, err)
		return "", errors.Join(err, s.retryLater(ctx, editionContentID))
	}
	return workID, nil
}

func (s *Service) ensureRetrying(ctx context.Context, editionID string) (workID string, err error) {
	err = retrying(ctx, func() error {
		works, err := s.ensureOnce(ctx, editionID)
		if err == nil {
			workID = works[0]
		}
		return err
	})
	return workID, err
}

// retrying runs fn, and starts over while another writer changes the same books.
func retrying(ctx context.Context, fn func() error) error {
	for attempt := 1; ; attempt++ {
		err := fn()
		if err == nil || attempt == ensureAttempts || !retryable(err) {
			return err
		}
		// The jitter keeps two servers from meeting again.
		pause := time.Duration(attempt) * ensureBackoff
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pause/2 + rand.N(pause)): //nolint:gosec // G404: retry jitter needs no secrecy
		}
	}
}

// retryLater notes an edition that could not be linked. It waits a minute, and
// twice as long after each further failure, up to a day. A canceled scan notes
// it too, since the next one skips the book as unchanged.
func (s *Service) retryLater(ctx context.Context, editionID string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), noteWait)
	defer cancel()
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO book_link_retries (edition_content_id, next_attempt_at)
		SELECT content_id, now() + interval '1 minute' FROM media_items
		WHERE content_id = $1 AND type IN ('audiobook', 'ebook')
		ON CONFLICT (edition_content_id) DO UPDATE
		SET failures = book_link_retries.failures + 1,
		    next_attempt_at = now() + LEAST(interval '1 day', interval '1 minute' * 2 ^ LEAST(book_link_retries.failures, 11))`, editionID); err != nil {
		return fmt.Errorf("noting edition %s for another attempt: %w", editionID, err)
	}
	return nil
}

// retryable reports a conflict with another writer: a lock it holds, a
// deadlock, a serialization failure, or a row that appeared or went away
// meanwhile.
func retryable(err error) bool {
	if errors.Is(err, errBooksChanged) {
		return true
	}
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && slices.Contains([]string{"55P03", "40P01", "40001", "23503", "23505"}, pgErr.Code)
}

// ensureOnce does the work of EnsureWork for several editions in one transaction,
// and returns the work of each.
func (s *Service) ensureOnce(ctx context.Context, editionIDs ...string) (works []string, err error) {
	// The second read must see what other transactions committed while this
	// one waited for its locks.
	err = pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if works, err = s.ensureTx(ctx, tx, editionIDs...); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM book_link_retries WHERE edition_content_id = ANY($1::text[])`, editionIDs); err != nil {
			return fmt.Errorf("clearing the retries of editions %q: %w", editionIDs, err)
		}
		return nil
	})
	return works, err
}

// prepare sets up a transaction that changes works.
func prepare(ctx context.Context, tx pgx.Tx) error {
	// Every statement here probes indexes by ID, so one cached plan fits all
	// values. Left to choose, PostgreSQL plans each of them again on every
	// call, which takes three times as long as running them.
	if _, err := tx.Exec(ctx, readtx.GenericPlan); err != nil {
		return fmt.Errorf("choosing cached plans: %w", err)
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL lock_timeout = %d", lockWait.Milliseconds())); err != nil {
		return fmt.Errorf("limiting lock waits: %w", err)
	}
	return nil
}

func (s *Service) ensureTx(ctx context.Context, tx pgx.Tx, editionIDs ...string) (works []string, err error) {
	if err := prepare(ctx, tx); err != nil {
		return nil, err
	}
	before, err := load(ctx, dbReader{tx}, editionIDs...)
	if err != nil {
		return nil, err
	}
	workOf := make(map[string]string)
	var here []string
	for _, id := range editionIDs {
		if e := before.editions[id]; e != nil && e.inLibrary {
			here = append(here, id)
		} else if e != nil {
			workOf[id] = e.workID
		}
	}
	if len(here) > 0 {
		if err := before.lock(ctx, tx); err != nil {
			return nil, err
		}
		st, err := load(ctx, dbReader{tx}, here...)
		if err != nil {
			return nil, err
		}
		if !before.locked(st) || slices.ContainsFunc(here, func(id string) bool { return st.editions[id] == nil || !st.editions[id].inLibrary }) {
			return nil, errBooksChanged
		}
		linked, err := s.apply(ctx, tx, st, st.decide(), here)
		if err != nil {
			return nil, err
		}
		maps.Copy(workOf, linked)
	}
	works = make([]string, len(editionIDs))
	for i, id := range editionIDs {
		works[i] = workOf[id]
	}
	return works, nil
}

// lock takes the works, the editions and their library memberships, in that
// order and each in ID order.
//
// A new membership needs the edition's row (its foreign key), and a removed
// one its own. So with these locks, a writer that changes a membership either
// committed before the second read, or waits and then finds the link in the
// trigger that keeps the work in step.
func (st *state) lock(ctx context.Context, tx pgx.Tx) error {
	works, editions := slices.Collect(maps.Keys(st.works)), slices.Collect(maps.Keys(st.editions))
	for _, step := range []struct {
		what, sql string
		ids       []string
	}{
		{"works", `SELECT 1 FROM media_items WHERE content_id = ANY($1::text[]) ORDER BY content_id FOR UPDATE`, works},
		{"editions", `SELECT 1 FROM media_items WHERE content_id = ANY($1::text[]) ORDER BY content_id FOR UPDATE`, editions},
		{"library memberships", `SELECT 1 FROM media_item_libraries WHERE content_id = ANY($1::text[])
			ORDER BY content_id, media_folder_id FOR KEY SHARE`, slices.Concat(works, editions)},
	} {
		if len(step.ids) == 0 {
			continue
		}
		if _, err := tx.Exec(ctx, step.sql, step.ids); err != nil {
			return fmt.Errorf("locking %s: %w", step.what, err)
		}
	}
	return nil
}

// locked reports whether the locks taken from st cover everything after reads.
func (st *state) locked(after *state) bool {
	for id := range after.works {
		if st.works[id] == nil {
			return false
		}
	}
	for id := range after.editions {
		if st.editions[id] == nil {
			return false
		}
	}
	return true
}

// RefreshPending lets every waiting work choose the source of its text and
// cover again: one of its editions was deleted, left every library, or returned
// to one. Scans call it after they removed missing books, and so does whatever
// else takes editions out of libraries or brings them back. A failed work stays
// pending for the next call.
func (s *Service) RefreshPending(ctx context.Context) error {
	if s == nil || s.pool == nil {
		return nil
	}
	return s.refreshPending(ctx, func([]string) {})
}

// refreshPending calls refreshed with the works of each batch.
func (s *Service) refreshPending(ctx context.Context, refreshed func(works []string)) error {
	var failed error
	// The walk goes through the works in ID order, so it ends and tries none
	// twice, whatever stays pending behind it.
	for after := ""; ; {
		editions, last, err := s.pendingWorks(ctx, after)
		if err != nil {
			return err
		}
		works, _, err := s.ensureAll(ctx, editions)
		refreshed(works)
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			failed = cmp.Or(failed, err)
		}
		if len(editions) < s.batch {
			return failed
		}
		after = last
	}
}

// pendingWorks returns an edition of each of the next works that wait for a
// refresh, in the order of the works' IDs from the one after afterID, and the ID
// of the last of those works.
func (s *Service) pendingWorks(ctx context.Context, afterID string) (editions []string, last string, err error) {
	//nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	rows, err := s.pool.Query(ctx, `
		SELECT bw.work_content_id, remaining.id
		FROM book_works bw
		CROSS JOIN LATERAL (
			SELECT be.edition_content_id AS id FROM book_editions be
			WHERE be.work_content_id = bw.work_content_id
			  AND `+catalog.InBooksLibraryWhere("be.edition_content_id")+`
			  AND NOT EXISTS (SELECT 1 FROM book_link_retries r WHERE r.edition_content_id = be.edition_content_id)
			ORDER BY be.edition_content_id
			LIMIT 1
		) remaining
		WHERE bw.source_edition_id IS NULL AND bw.work_content_id > $1
		ORDER BY bw.work_content_id
		LIMIT $2`, afterID, s.batch)
	if err != nil {
		return nil, "", fmt.Errorf("listing books waiting for a refresh: %w", err)
	}
	var edition string
	if _, err := pgx.ForEachRow(rows, []any{&last, &edition}, func() error {
		editions = append(editions, edition)
		return nil
	}); err != nil {
		return nil, "", fmt.Errorf("listing books waiting for a refresh: %w", err)
	}
	return editions, last, nil
}

// refreshOutdated lets each book order its editions again whose stored order is not
// the one it should have: one was matched or got a cover since. Whatever does
// that to an edition mostly calls EnsureWork itself; an uploaded cover does not.
// refreshed is called with the works of each batch.
func (s *Service) refreshOutdated(ctx context.Context, refreshed func(works []string)) error {
	editions, err := s.outdatedSources(ctx, 0)
	if err != nil {
		return err
	}
	var failed error
	for batch := range slices.Chunk(editions, s.batch) {
		works, _, err := s.ensureAll(ctx, batch)
		refreshed(works)
		if ctx.Err() != nil {
			return err
		}
		failed = cmp.Or(failed, err)
	}
	return failed
}

// outdatedSources returns an edition of up to limit books whose editions should be in
// another order, or of all of them when limit is 0. The first of that order describes
// the book, and the others come next for viewers who may not see it. It sorts all
// editions at once, which takes a second or two for 100,000 books; asking book by book
// takes several times as long.
func (s *Service) outdatedSources(ctx context.Context, limit int) ([]string, error) {
	editions, err := s.list(ctx, `
		SELECT best.edition
		FROM (
			SELECT MIN(ordered.edition) FILTER (WHERE ordered.place = 1) AS edition
			FROM (
				SELECT be.work_content_id AS work, be.edition_content_id AS edition, be.shown_order AS stored, `+placeInOrder+` AS place
				FROM book_editions be
				JOIN book_works bw ON bw.work_content_id = be.work_content_id
				JOIN media_items edition ON edition.content_id = be.edition_content_id
				WHERE bw.source_edition_id IS NOT NULL
			) ordered
			GROUP BY ordered.work
			HAVING bool_or(ordered.place <> ordered.stored)
		) best
		WHERE `+catalog.InBooksLibraryWhere("best.edition")+`
		  AND NOT EXISTS (SELECT 1 FROM book_link_retries r WHERE r.edition_content_id = best.edition)
		LIMIT NULLIF($1::int, 0)`, limit)
	if err != nil {
		return nil, fmt.Errorf("listing books that another edition should describe: %w", err)
	}
	return editions, nil
}

// refreshFolderLinks lets each book choose its editions again that a folder ties
// although it holds other books by now. Whatever adds a book to the folder calls
// EnsureWork, which does that too. A file that comes back unchanged does not.
// refreshed is called with the works of each batch.
func (s *Service) refreshFolderLinks(ctx context.Context, refreshed func(works []string)) error {
	var failed error
	for after := ""; ; {
		loose, last, err := s.looseFolderLinks(ctx, after)
		if err != nil {
			return err
		}
		if last == "" {
			return failed
		}
		works, _, err := s.ensureAll(ctx, loose)
		refreshed(works)
		if ctx.Err() != nil {
			return err
		}
		failed, after = cmp.Or(failed, err), last
	}
}

// looseFolderLinks looks at the next works that a folder ties, in ID order from the
// one after afterID. It returns an edition of each whose folder does not any more,
// and the ID of the last work, or "" when there was none.
func (s *Service) looseFolderLinks(ctx context.Context, afterID string) (loose []string, last string, err error) {
	works, err := s.list(ctx, `
		SELECT DISTINCT work_content_id FROM book_editions
		WHERE link_source = 'folder' AND work_content_id > $1 ORDER BY 1 LIMIT $2`, afterID, s.batch)
	if err != nil || len(works) == 0 {
		return nil, "", err
	}
	ids, err := s.list(ctx, `
		SELECT edition_content_id FROM book_editions be WHERE work_content_id = ANY($1::text[])
		  AND NOT EXISTS (SELECT 1 FROM book_link_retries r WHERE r.edition_content_id = be.edition_content_id)`, works)
	if err != nil {
		return nil, "", fmt.Errorf("listing editions that a folder ties: %w", err)
	}
	r := dbReader{s.pool}
	editions, err := r.editions(ctx, ids)
	if err != nil {
		return nil, "", err
	}
	st := &state{folders: make(map[pair]string)}
	if _, err := st.followFolders(ctx, r, editions); err != nil {
		return nil, "", err
	}
	found := make(map[string]bool) // by work
	for _, e := range editions {
		if e.linkSource == linkFolder && e.inLibrary && !found[e.workID] && !slices.ContainsFunc(editions, func(o *edition) bool {
			return o.workID == e.workID && st.sharesTitleFolder(e, o)
		}) {
			loose, found[e.workID] = append(loose, e.id), true
		}
	}
	return loose, works[len(works)-1], nil
}

// LinkMissing tries the editions of a library again whose link failed and that
// are due, and links those that have no work, a bounded number of each. Later
// scans skip these books as unchanged, so a full scan ends with this. One that
// fails again waits longer, and does not keep the next call from the others.
func (s *Service) LinkMissing(ctx context.Context, folderID int) error {
	if s == nil || s.pool == nil {
		return nil
	}
	due, err := s.dueRetries(ctx, folderID, "", s.batch)
	if err != nil {
		return err
	}
	missing, err := s.EditionsWithoutWork(ctx, folderID, "", s.batch)
	if err != nil {
		return err
	}
	_, _, err = s.ensureAll(ctx, append(due, missing...))
	return err
}

// dueRetries returns up to limit editions in a library that are due for an attempt:
// their link failed, or a server stopped before it came to that. They come in ID
// order from the one after afterID ("" for the first). folderID 0 means every
// library.
func (s *Service) dueRetries(ctx context.Context, folderID int, afterID string, limit int) ([]string, error) {
	due, err := s.list(ctx, `
		SELECT r.edition_content_id
		FROM book_link_retries r
		WHERE r.next_attempt_at <= now() AND r.edition_content_id > $2
		  AND EXISTS (SELECT 1 FROM media_item_libraries mil
		              WHERE mil.content_id = r.edition_content_id AND ($1 = 0 OR mil.media_folder_id = $1))
		ORDER BY r.edition_content_id
		LIMIT $3`, folderID, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("listing editions to link again: %w", err)
	}
	return due, nil
}

// waitingRetries counts the editions in a library whose link failed and that wait
// for another attempt. folderID 0 means every library.
func (s *Service) waitingRetries(ctx context.Context, folderID int) (count int, err error) {
	if err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM book_link_retries r
		WHERE r.failures > 0
		  AND EXISTS (SELECT 1 FROM media_item_libraries mil
		              WHERE mil.content_id = r.edition_content_id AND ($1 = 0 OR mil.media_folder_id = $1))`, folderID).Scan(&count); err != nil {
		return 0, fmt.Errorf("counting editions that wait to be linked again: %w", err)
	}
	return count, nil
}

// EditionsWithoutWork returns up to limit audiobooks and ebooks in a library
// that have no work, in ID order from the one after afterID ("" for the first).
// folderID 0 means every library. Those whose link failed are left out: they
// wait for LinkMissing. A caller that walks a whole server passes the last ID
// it got.
func (s *Service) EditionsWithoutWork(ctx context.Context, folderID int, afterID string, limit int) ([]string, error) {
	return s.editions(ctx, unlinkedEditions, folderID, afterID, limit)
}

// editionSet is the SQL condition for a set of editions mi.
type editionSet string

const (
	allEditions      editionSet = `true`
	unlinkedEditions editionSet = `NOT EXISTS (SELECT 1 FROM book_editions be WHERE be.edition_content_id = mi.content_id)
		  AND NOT EXISTS (SELECT 1 FROM book_link_retries r WHERE r.edition_content_id = mi.content_id AND r.failures > 0)`
)

// from selects the set's audiobooks and ebooks in library $1, or in any when
// that is 0, whose ID comes after $2.
func (set editionSet) from() string {
	return `
		FROM media_items mi
		WHERE mi.type IN ('audiobook', 'ebook')
		  AND mi.content_id > $2
		  AND ` + string(set) + `
		  AND EXISTS (SELECT 1 FROM media_item_libraries mil JOIN media_folders f ON f.id = mil.media_folder_id
		              WHERE mil.content_id = mi.content_id AND lower(btrim(f.type)) <> 'manga'
		                AND ($1 = 0 OR mil.media_folder_id = $1))
		  AND ` + catalog.MangaChapterExclusionWhere("mi")
}

func (s *Service) editions(ctx context.Context, set editionSet, folderID int, afterID string, limit int) ([]string, error) {
	editions, err := s.list(ctx, `SELECT mi.content_id`+set.from()+` ORDER BY mi.content_id LIMIT $3`, folderID, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("listing editions: %w", err)
	}
	return editions, nil
}

func (s *Service) countEditions(ctx context.Context, set editionSet, folderID int, afterID string) (count int, err error) {
	if err := s.pool.QueryRow(ctx, `SELECT count(*)`+set.from(), folderID, afterID).Scan(&count); err != nil {
		return 0, fmt.Errorf("counting editions: %w", err)
	}
	return count, nil
}

func (s *Service) list(ctx context.Context, sql string, args ...any) ([]string, error) {
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// ensureAll does what EnsureWork does for each edition. It returns the work of each
// that has one, and how many failed. A failure is logged and does not stop the
// others; the first one is returned.
func (s *Service) ensureAll(ctx context.Context, editions []string) (works []string, failures int, failed error) {
	for some := range slices.Chunk(editions, linkTogether) {
		linked, err := s.ensureOnce(ctx, some...)
		if ctx.Err() != nil && err != nil {
			return works, failures, ctx.Err()
		}
		if err != nil {
			// Another writer has one of the books, or one of them fails. Alone, each
			// waits for its own book only.
			linked = nil
			for _, id := range some {
				work, err := s.EnsureWork(ctx, id)
				switch {
				case err == nil:
					linked = append(linked, work)
				case ctx.Err() != nil:
					return append(works, linked...), failures, ctx.Err()
				default:
					slog.WarnContext(ctx, "bookworks: linking an edition to its book failed", "component", "bookworks", "content_id", id, "error", err)
					failures, failed = failures+1, cmp.Or(failed, err)
				}
			}
		}
		for _, work := range linked {
			if work != "" {
				works = append(works, work)
			}
		}
	}
	return works, failures, failed
}

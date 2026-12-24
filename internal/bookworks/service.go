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
	// ensureAttempts bounds how often EnsureWork starts over because another
	// writer changed the same books.
	ensureAttempts = 8
	ensureBackoff  = 25 * time.Millisecond

	// pendingRefreshBatch bounds one RefreshPending pass.
	pendingRefreshBatch = 500
)

// errBooksChanged means another transaction changed the books between reading
// and locking them. EnsureWork starts over.
var errBooksChanged = errors.New("books changed while they were being linked")

// Service links editions to works and keeps the works current.
type Service struct {
	pool  *pgxpool.Pool
	items *catalog.ItemRepository
}

func NewService(pool *pgxpool.Pool) *Service {
	return &Service{pool: pool, items: catalog.NewItemRepository(pool)}
}

// EnsureWork gives an audiobook or ebook the work it belongs to, and returns
// that work's content ID. It applies the link rules to the edition's stored
// data, so call it after that data is committed. It may create, promote or
// merge works, move the edition out of one it no longer matches, and refresh
// the affected works' own fields. Calling it again changes nothing.
//
// It is safe on several servers at once. Each call is one transaction that
// locks works in ID order, then the unlinked editions it may link, then reads
// everything again and starts over if it found a book it has not locked. An
// edition's data is committed before its call, so of two servers adding the
// same book at once, the later one sees the earlier one's edition and waits
// for its link.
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
	for attempt := 1; ; attempt++ {
		workID, err := s.ensureOnce(ctx, editionContentID)
		if err == nil {
			return workID, nil
		}
		if attempt == ensureAttempts || !retryable(err) {
			return "", fmt.Errorf("linking edition %s to its book: %w", editionContentID, err)
		}
		// The jitter keeps two servers from meeting again.
		pause := time.Duration(attempt) * ensureBackoff
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(pause/2 + rand.N(pause)): //nolint:gosec // G404: retry jitter needs no secrecy
		}
	}
}

// retryable reports a conflict with another writer: a deadlock, a
// serialization failure, or a row that appeared or went away meanwhile.
func retryable(err error) bool {
	if errors.Is(err, errBooksChanged) {
		return true
	}
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && slices.Contains([]string{"40P01", "40001", "23503", "23505"}, pgErr.Code)
}

func (s *Service) ensureOnce(ctx context.Context, editionID string) (workID string, err error) {
	// The second read must see what other transactions committed while this
	// one waited for its locks.
	err = pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		// Every statement here probes indexes by ID, so one cached plan fits all
		// values. Left to choose, PostgreSQL plans each of them again on every
		// call, which takes three times as long as running them.
		if _, err := tx.Exec(ctx, readtx.GenericPlan); err != nil {
			return fmt.Errorf("choosing cached plans: %w", err)
		}
		before, err := load(ctx, tx, editionID)
		if err != nil || before == nil {
			return err
		}
		if !before.edition.inLibrary {
			workID = before.edition.workID
			return nil
		}
		if err := before.lock(ctx, tx); err != nil {
			return err
		}
		st, err := load(ctx, tx, editionID)
		if err != nil {
			return err
		}
		if st == nil || !st.edition.inLibrary || !before.locked(st) {
			return errBooksChanged
		}
		workID, err = s.apply(ctx, tx, st, st.decide())
		return err
	})
	return workID, err
}

// editionIDs returns the editions that have a work, or those without one, in ID
// order.
func (st *state) editionIDs(linked bool) []string {
	var ids []string
	for id, e := range st.editions {
		if (e.workID != "") == linked {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// lock takes the works, then the editions.
//
// The lock on an unlinked edition decides which of two servers creates its
// work. The link of any other edition cannot change without the lock on its
// work, so for those a key-share lock is enough: it keeps the edition from
// being deleted under a reference to it. A writer that deletes or edits an
// edition holds it and may wait for its work, in the trigger that keeps the
// work in step, so waiting for that writer here would deadlock. EnsureWork
// gives way and starts over instead.
func (st *state) lock(ctx context.Context, tx pgx.Tx) error {
	works := make([]string, 0, len(st.works))
	for id := range st.works {
		works = append(works, id)
	}
	if len(works) > 0 {
		if _, err := tx.Exec(ctx, `
			SELECT 1 FROM media_items WHERE content_id = ANY($1::text[]) AND type = 'book'
			ORDER BY content_id FOR UPDATE`, works); err != nil {
			return fmt.Errorf("locking works: %w", err)
		}
	}
	if editions := st.editionIDs(true); len(editions) > 0 {
		tag, err := tx.Exec(ctx, `
			SELECT 1 FROM media_items WHERE content_id = ANY($1::text[])
			ORDER BY content_id FOR KEY SHARE SKIP LOCKED`, editions)
		if err != nil {
			return fmt.Errorf("locking linked editions: %w", err)
		}
		if tag.RowsAffected() < int64(len(editions)) {
			return errBooksChanged
		}
	}
	if editions := st.editionIDs(false); len(editions) > 0 {
		if _, err := tx.Exec(ctx, `
			SELECT 1 FROM media_items WHERE content_id = ANY($1::text[])
			ORDER BY content_id FOR NO KEY UPDATE`, editions); err != nil {
			return fmt.Errorf("locking unlinked editions: %w", err)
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
	for _, id := range after.editionIDs(false) {
		if e := st.editions[id]; e == nil || e.workID != "" {
			return false
		}
	}
	return true
}

// RefreshPending gives works a new source for their text and cover when the
// edition they came from was deleted or left every library. Scans call it
// after they removed missing books. A failed work stays pending for the next
// call.
func (s *Service) RefreshPending(ctx context.Context) error {
	if s == nil || s.pool == nil {
		return nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT remaining.id
		FROM book_works bw
		CROSS JOIN LATERAL (
			SELECT be.edition_content_id AS id FROM book_editions be
			WHERE be.work_content_id = bw.work_content_id
			  AND `+inBookLibrarySQL("be.edition_content_id")+`
			ORDER BY be.edition_content_id
			LIMIT 1
		) remaining
		WHERE bw.source_edition_id IS NULL
		ORDER BY bw.work_content_id
		LIMIT $1`, pendingRefreshBatch)
	if err != nil {
		return fmt.Errorf("listing books waiting for a refresh: %w", err)
	}
	editions, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("listing books waiting for a refresh: %w", err)
	}
	var failed error
	for _, id := range editions {
		if _, err := s.EnsureWork(ctx, id); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			slog.WarnContext(ctx, "bookworks: refreshing a book from another edition failed", "component", "bookworks", "content_id", id, "error", err)
			failed = cmp.Or(failed, err)
		}
	}
	return failed
}

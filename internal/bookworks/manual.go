package bookworks

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/catalog/reattribute"
)

// Why a change by hand is refused.
var (
	ErrNotABook     = errors.New("the item is not an audiobook, an ebook or a book")
	ErrMangaChapter = errors.New("the item is a manga chapter")
	ErrSameBook     = errors.New("a book cannot be linked to itself")
	ErrNoLibrary    = errors.New("the edition is in no library")
	ErrOnlyEdition  = errors.New("the book has no other edition")
	ErrStale        = errors.New("the editions of the book changed")
	// ErrChangedSince means that a change can no longer be undone exactly.
	ErrChangedSince = errors.New("an edition changed since")
	// ErrListsInFiles means that two books were joined, and that the server keeps
	// what people said about each in files, where an undo cannot part it again.
	ErrListsInFiles = errors.New("the lists of the two books cannot be parted")
	// ErrBusy means that other writers held one of the books for several seconds.
	ErrBusy = errors.New("the books are being changed")
)

// SeparatedError refuses to join two books because an admin said that an
// edition of one and an edition of the other are different books. They are
// joined only when the admin names one of the two itself.
type SeparatedError struct{ Edition, EditionTitle, Other, OtherTitle string }

func (e *SeparatedError) Error() string {
	return fmt.Sprintf("an admin said that %s and %s are different books", e.Edition, e.Other)
}

// The actions an admin takes on the editions of a book.
const (
	ActionLink    = "link"
	ActionMoveOut = "move_out"
	ActionChoose  = "choose"
)

// BookEditions is a book as an admin edits its editions.
type BookEditions struct {
	BookID   string        `json:"book_id"`
	Title    string        `json:"title"`
	ChosenID string        `json:"chosen_id"`
	ShownID  string        `json:"shown_id"`
	Editions []BookEdition `json:"editions"`
	Undo     *BookChange   `json:"undo"`
	// Change, after a change, is what that change recorded. It is nil when there
	// was nothing to change, and when the change cannot be undone. Undo can then
	// still be an earlier one.
	Change *BookChange `json:"-"`
	// Libraries, after a change, are those of every edition that it touched, the
	// one that left the book included.
	Libraries []int `json:"-"`
}

// BookEdition is one edition with how it came to the book.
type BookEdition struct {
	ContentID  string    `json:"content_id"`
	Type       string    `json:"type"`
	Title      string    `json:"title"`
	Year       int       `json:"year"`
	Narrators  []string  `json:"narrators"`
	LibraryIDs []int     `json:"library_ids"`
	LinkSource string    `json:"link_source"`
	LinkedAt   time.Time `json:"linked_at"`
}

// BookChange is the last change by hand, when it can be undone: for an hour, and
// by an admin who may edit every library that holds one of its editions.
type BookChange struct {
	ID        int64     `json:"id"`
	Action    string    `json:"action"`
	EditionID string    `json:"edition_id"`
	At        time.Time `json:"at"`
}

// Revision identifies this state of the book's editions.
func (b *BookEditions) Revision() int64 {
	data, _ := json.Marshal(b) //nolint:errchkjson // times from the database always encode
	sum := sha256.Sum256(data)
	return int64(binary.BigEndian.Uint64(sum[:8]) >> 1)
}

// Change is a change an admin makes to the editions of a book.
type Change struct {
	BookID string
	// ContentID is the edition, or for a link also another book. A choice may
	// leave it empty, so that Silo chooses again.
	ContentID string
	UserID    int
	// Revision, when set, is the state the admin saw. Another is ErrStale.
	Revision *int64
}

// Editions returns the editions of a book, or catalog.ErrItemNotFound. Like the
// changes, it is for an admin who may edit every library that holds one.
func (s *Service) Editions(ctx context.Context, bookID string) (*BookEditions, error) {
	book, err := s.readEditions(ctx, s.pool, bookID)
	if err != nil {
		return nil, err
	}
	for _, e := range book.Editions {
		if err := access.AuthorizeMetadataCurationLibraries(ctx, e.LibraryIDs); err != nil {
			return nil, err
		}
	}
	return book, nil
}

// undoWindow is how long the last change of a book can be undone.
const undoWindow = `interval '1 hour'`

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func (s *Service) readEditions(ctx context.Context, q querier, bookID string) (*BookEditions, error) {
	book := &BookEditions{BookID: bookID}
	err := q.QueryRow(ctx, `
		SELECT w.title, COALESCE(bw.chosen_edition_id, ''), COALESCE(bw.source_edition_id, '')
		FROM media_items w LEFT JOIN book_works bw ON bw.work_content_id = w.content_id
		WHERE w.content_id = $1 AND w.type = 'book'`, bookID).Scan(&book.Title, &book.ChosenID, &book.ShownID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, catalog.ErrItemNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("reading book %s: %w", bookID, err)
	}
	if book.Undo, err = s.readUndo(ctx, q, bookID); err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `
		SELECT e.content_id, e.type, e.title, COALESCE(e.year, 0),
		       ARRAY(SELECT p.name FROM item_people ip JOIN people p ON p.id = ip.person_id
		             WHERE ip.content_id = e.content_id AND ip.kind = 8 ORDER BY ip.sort_order, ip.id),
		       ARRAY(SELECT held.media_folder_id FROM `+catalog.LibraryMembershipsWithHidden+` held
		             WHERE held.content_id = e.content_id ORDER BY 1),
		       be.link_source, be.created_at
		FROM book_editions be JOIN media_items e ON e.content_id = be.edition_content_id
		WHERE be.work_content_id = $1
		ORDER BY e.type, e.created_at, e.content_id`, bookID)
	if err != nil {
		return nil, fmt.Errorf("reading the editions of book %s: %w", bookID, err)
	}
	if book.Editions, err = pgx.CollectRows(rows, pgx.RowToStructByPos[BookEdition]); err != nil {
		return nil, fmt.Errorf("reading the editions of book %s: %w", bookID, err)
	}
	return book, nil
}

func (b *BookEditions) ids() []string {
	ids := make([]string, len(b.Editions))
	for i, e := range b.Editions {
		ids[i] = e.ContentID
	}
	return ids
}

func (b *BookEditions) edition(id string) *BookEdition {
	if i := slices.IndexFunc(b.Editions, func(e BookEdition) bool { return e.ContentID == id }); i >= 0 {
		return &b.Editions[i]
	}
	return nil
}

// LinkEdition makes an edition, or every edition of another book, an edition of
// this one, and confirms that they are the same book. Naming an edition takes
// back what an admin said before about it and this book's.
func (s *Service) LinkEdition(ctx context.Context, c Change) (*BookEditions, error) {
	return s.change(ctx, c, func(e *edit) error {
		if c.ContentID == c.BookID {
			return ErrSameBook
		}
		own := e.book.edition(c.ContentID)
		anchor := e.anchor(c.ContentID)
		if own != nil && (anchor == "" || own.LinkSource == linkManual) {
			return nil
		}
		named := []string{c.ContentID}
		var other *BookEditions
		var err error
		if own == nil {
			if other, err = e.linkTarget(ctx, c.ContentID); err != nil {
				return err
			}
			if other.BookID == c.ContentID {
				named = other.ids()
				if err := e.refuseSeparated(ctx, other); err != nil {
					return err
				}
			}
		}
		whole := other != nil && len(named) == len(other.Editions)
		if whole {
			err = e.remember(ctx, other)
		} else {
			err = e.remember(ctx, nil)
		}
		if err != nil {
			return err
		}
		if err := e.decide(ctx, named, e.book.ids(), ""); err != nil {
			return err
		}
		if err := e.decide(ctx, named, []string{anchor}, "confirmed"); err != nil {
			return err
		}
		if whole {
			// The other book goes, and what people said about it moves here. The
			// choice of an edition stays this book's own.
			if err := mergeWork(ctx, e.tx, other.BookID, c.BookID); err != nil {
				return err
			}
			if err := e.choose(ctx, c.BookID, e.book.ChosenID); err != nil {
				return err
			}
			delete(e.touched, other.BookID)
		} else if other != nil {
			e.touched[other.BookID] = true
		}
		// The rules count both editions of a confirmed match as linked by hand.
		if err := e.link(ctx, append(slices.Clone(named), anchor), c.BookID, linkManual); err != nil {
			return err
		}
		e.action, e.about = ActionLink, named[0]
		return nil
	})
}

// MoveEditionOut gives an edition a book of its own and records that it is not
// the same book as any of the others. What people said about the book stays
// with the others.
func (s *Service) MoveEditionOut(ctx context.Context, c Change) (*BookEditions, error) {
	return s.change(ctx, c, func(e *edit) error {
		if e.book.edition(c.ContentID) == nil {
			return catalog.ErrItemNotFound
		}
		others := slices.DeleteFunc(e.book.ids(), func(id string) bool { return id == c.ContentID })
		if len(others) == 0 {
			return ErrOnlyEdition
		}
		if err := e.remember(ctx, nil); err != nil {
			return err
		}
		if err := e.decide(ctx, []string{c.ContentID}, others, "ignored"); err != nil {
			return err
		}
		// The rules alone could leave the work, with what people said about it,
		// with the edition that leaves.
		if _, err := e.ownBook(ctx, c.ContentID); err != nil {
			return err
		}
		e.action, e.about = ActionMoveOut, c.ContentID
		return nil
	})
}

// ChooseEdition sets the edition that the book takes its text, cover, authors
// and series from. With an empty ID, Silo chooses again.
func (s *Service) ChooseEdition(ctx context.Context, c Change) (*BookEditions, error) {
	return s.change(ctx, c, func(e *edit) error {
		if c.ContentID != "" && e.book.edition(c.ContentID) == nil {
			return catalog.ErrItemNotFound
		}
		if c.ContentID == e.book.ChosenID {
			return nil
		}
		if err := e.remember(ctx, nil); err != nil {
			return err
		}
		if err := e.choose(ctx, c.BookID, c.ContentID); err != nil {
			return err
		}
		e.action, e.about = ActionChoose, cmp.Or(c.ContentID, e.book.ChosenID)
		return nil
	})
}

// UndoChange puts back exactly what the last change of the book did, or returns
// ErrChangedSince. What a person said about one of the books since then stays as
// they left it. See undo.go.
func (s *Service) UndoChange(ctx context.Context, c Change, changeID int64) (*BookEditions, error) {
	return s.change(ctx, c, func(e *edit) error { return e.undo(ctx, changeID) })
}

// change runs one change in a transaction. It locks the book and its editions,
// checks that the admin may edit them and saw their current state, lets apply
// change what was asked for, and refreshes the books it touched.
//
// It does not run the link rules: those could bring in an edition from a library
// that the admin may not edit. They are the server's own work, so the editions
// are queued for the next EnsureWork. Like that one, a change starts over when
// another writer holds one of the books.
func (s *Service) change(ctx context.Context, c Change, apply func(*edit) error) (book *BookEditions, err error) {
	err = retrying(ctx, func() error {
		return pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
			if err := prepare(ctx, tx); err != nil {
				return err
			}
			e := &edit{s: s, tx: tx, by: c.UserID, touched: map[string]bool{c.BookID: true}}
			if e.book, err = e.lock(ctx, c.BookID); err != nil {
				return err
			}
			if c.Revision != nil && *c.Revision != e.book.Revision() {
				return ErrStale
			}
			if err := apply(e); err != nil {
				return err
			}
			if err := e.refresh(ctx); err != nil {
				return err
			}
			if e.action != "" {
				if err := e.record(ctx); err != nil {
					return err
				}
			}
			if book, err = s.readEditions(ctx, tx, c.BookID); err != nil {
				return err
			}
			if e.action != "" {
				book.Change = book.Undo // the book is still locked
			}
			book.Libraries, err = librariesOf(ctx, tx, e.editions)
			return err
		})
	})
	if err != nil && retryable(err) {
		return nil, errors.Join(ErrBusy, err)
	}
	return book, err
}

// edit is one change in progress.
type edit struct {
	s    *Service
	tx   pgx.Tx
	by   int
	book *BookEditions
	// touched holds the works to refresh at the end, and editions those that
	// were in them.
	touched  map[string]bool
	editions []string
	// action, when set, is recorded with the edition it was about and what it
	// replaced.
	action, about string
	before        changeRecord
}

// lock locks a book and then its editions, and checks that the admin may edit
// every library that holds one of them, hidden formats included.
func (e *edit) lock(ctx context.Context, bookID string) (*BookEditions, error) {
	if _, err := e.tx.Exec(ctx, `SELECT 1 FROM media_items WHERE content_id = $1 AND type = 'book' FOR UPDATE`, bookID); err != nil {
		return nil, fmt.Errorf("locking book %s: %w", bookID, err)
	}
	book, err := e.s.readEditions(ctx, e.tx, bookID)
	if err != nil {
		return nil, err
	}
	if len(book.Editions) == 0 {
		return nil, catalog.ErrItemNotFound
	}
	if _, err := catalog.LockMetadataCurationItems(ctx, e.tx, book.ids()...); err != nil {
		return nil, err
	}
	e.editions = append(e.editions, book.ids()...)
	return book, nil
}

// linkTarget returns the other book: the one with that ID, or the one that the
// edition is in. An edition that has no book yet gets one of its own.
func (e *edit) linkTarget(ctx context.Context, id string) (*BookEditions, error) {
	var kind, work string
	var chapter, inLibrary bool
	err := e.tx.QueryRow(ctx, `
		SELECT mi.type, COALESCE((SELECT be.work_content_id FROM book_editions be WHERE be.edition_content_id = mi.content_id), ''),
		       EXISTS (SELECT 1 FROM manga_chapters mc WHERE mc.chapter_content_id = mi.content_id)
		       OR EXISTS (SELECT 1 FROM media_item_libraries mil JOIN media_folders f ON f.id = mil.media_folder_id
		                  WHERE mil.content_id = mi.content_id AND lower(btrim(f.type)) = 'manga'),
		       `+catalog.InBooksLibraryWhere("mi.content_id")+`
		FROM media_items mi WHERE mi.content_id = $1`, id).Scan(&kind, &work, &chapter, &inLibrary)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, catalog.ErrItemNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("reading what %s is: %w", id, err)
	}
	if kind == "book" {
		return e.lock(ctx, id)
	}
	if work != "" {
		book, err := e.lock(ctx, work)
		if err == nil && book.edition(id) == nil {
			return nil, errBooksChanged // it left while this waited for the lock
		}
		return book, err
	}
	// What the item is may be told only to an admin who may edit it.
	if _, err := catalog.LockMetadataCurationItems(ctx, e.tx, id); err != nil {
		return nil, err
	}
	var linked bool
	if err := e.tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM book_editions WHERE edition_content_id = $1)`, id).Scan(&linked); err != nil {
		return nil, fmt.Errorf("reading whether %s has a book: %w", id, err)
	}
	if linked {
		return nil, errBooksChanged // it got one while this waited for the lock
	}
	switch {
	case chapter:
		return nil, ErrMangaChapter
	case kind != kindAudiobook && kind != kindEbook:
		return nil, ErrNotABook
	case !inLibrary:
		return nil, ErrNoLibrary
	}
	if work, err = e.ownBook(ctx, id); err != nil {
		return nil, err
	}
	return e.lock(ctx, work)
}

// anchor returns the edition that stands for the book in a confirmed match, one
// other than id: one linked by hand, else the one it shows, else the first.
func (e *edit) anchor(id string) string {
	var anchor string
	for _, edition := range e.book.Editions {
		switch {
		case edition.ContentID == id:
		case edition.LinkSource == linkManual:
			return edition.ContentID
		case anchor == "" || edition.ContentID == e.book.ShownID:
			anchor = edition.ContentID
		}
	}
	return anchor
}

func (e *edit) refuseSeparated(ctx context.Context, other *BookEditions) error {
	_, ignored, err := dbReader{e.tx}.decisions(ctx, other.ids())
	if err != nil {
		return err
	}
	for _, p := range ignored {
		for _, pair := range [][2]string{{p[0], p[1]}, {p[1], p[0]}} {
			if other.edition(pair[0]) != nil && e.book.edition(pair[1]) != nil {
				return &SeparatedError{Edition: pair[0], EditionTitle: other.edition(pair[0]).Title, Other: pair[1], OtherTitle: e.book.edition(pair[1]).Title}
			}
		}
	}
	return nil
}

// decide replaces what an admin said about each of editions and each of others.
// An empty decision only takes back what was said.
func (e *edit) decide(ctx context.Context, editions, others []string, decision string) error {
	if _, err := e.tx.Exec(ctx, `
		DELETE FROM literary_work_match_decisions
		WHERE (source_content_id = ANY($1::text[]) AND target_content_id = ANY($2::text[]))
		   OR (source_content_id = ANY($2::text[]) AND target_content_id = ANY($1::text[]))`, editions, others); err != nil {
		return fmt.Errorf("replacing match decisions: %w", err)
	}
	if decision == "" {
		return nil
	}
	if _, err := e.tx.Exec(ctx, `
		INSERT INTO literary_work_match_decisions (source_content_id, target_content_id, decision, created_by)
		SELECT other, edition, $3, NULLIF($4, 0) FROM unnest($1::text[]) AS edition, unnest($2::text[]) AS other
		WHERE edition <> other`, editions, others, decision, e.by); err != nil {
		return fmt.Errorf("storing match decisions: %w", err)
	}
	return nil
}

func (e *edit) choose(ctx context.Context, bookID, edition string) error {
	if _, err := e.tx.Exec(ctx, `
		UPDATE book_works SET chosen_edition_id = (SELECT content_id FROM media_items WHERE content_id = $2), updated_at = now()
		WHERE work_content_id = $1`, bookID, edition); err != nil {
		return fmt.Errorf("choosing the edition of book %s: %w", bookID, err)
	}
	return nil
}

// link puts editions in a book.
func (e *edit) link(ctx context.Context, editions []string, bookID, source string) error {
	if _, err := e.tx.Exec(ctx, `
		INSERT INTO book_editions (edition_content_id, work_content_id, link_source)
		SELECT id, $2, $3 FROM unnest($1::text[]) AS id
		ON CONFLICT (edition_content_id) DO UPDATE
		SET work_content_id = EXCLUDED.work_content_id, link_source = EXCLUDED.link_source, confidence = 1, updated_at = now(),
		    created_at = CASE WHEN book_editions.work_content_id = EXCLUDED.work_content_id THEN book_editions.created_at ELSE now() END`,
		editions, bookID, source); err != nil {
		return fmt.Errorf("linking editions to book %s: %w", bookID, err)
	}
	return editionsMoved(ctx, e.tx, editions, slices.Repeat([]string{bookID}, len(editions)))
}

// editionsMoved does what follows when editions were linked to books: what people
// said about each moves along, and one that left a book no longer describes it.
func editionsMoved(ctx context.Context, tx pgx.Tx, editions, books []string) error {
	if _, err := tx.Exec(ctx, `
		UPDATE book_works w SET chosen_edition_id = NULL, updated_at = now() WHERE w.chosen_edition_id = ANY($1::text[]) AND NOT EXISTS (
			SELECT 1 FROM book_editions be WHERE be.edition_content_id = w.chosen_edition_id AND be.work_content_id = w.work_content_id)`, editions); err != nil {
		return fmt.Errorf("forgetting chosen editions that left: %w", err)
	}
	return reattribute.MoveEditionsToBooks(ctx, tx, editions, books)
}

// ownBook moves an edition to a new work and returns that one's ID.
func (e *edit) ownBook(ctx context.Context, editionID string) (string, error) {
	st, err := load(ctx, dbReader{e.tx}, editionID)
	if err != nil {
		return "", err
	}
	own := st.editions[editionID]
	if own == nil {
		return "", errBooksChanged
	}
	ids, err := createWorks(ctx, e.tx, []string{editionID}, []string{st.free(append(catalogIDs([]*edition{own}), localIDs(own)...))})
	if err != nil {
		return "", err
	}
	id := ids[0]
	e.touched[id] = true
	return id, e.link(ctx, []string{editionID}, id, "single")
}

// refresh gives the works that were touched the libraries, the text and the
// cover of their editions, and queues those for the link rules.
func (e *edit) refresh(ctx context.Context) error {
	works := slices.Sorted(maps.Keys(e.touched))
	if _, err := e.tx.Exec(ctx, `SELECT sync_book_work_libraries($1)`, works); err != nil {
		return fmt.Errorf("updating the libraries of books %q: %w", works, err)
	}
	if err := e.s.refreshWorks(ctx, e.tx, works); err != nil {
		return err
	}
	if _, err := e.tx.Exec(ctx, `
		INSERT INTO book_link_retries (edition_content_id, failures, next_attempt_at)
		SELECT edition_content_id, 0, now() FROM book_editions WHERE work_content_id = ANY($1::text[])
		ON CONFLICT (edition_content_id) DO UPDATE SET next_attempt_at = now()`, works); err != nil {
		return fmt.Errorf("queueing the editions of books %q: %w", works, err)
	}
	return nil
}

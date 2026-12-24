package bookworks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/catalog/reattribute"
)

// changeRecord is what a change by hand replaced, stored as
// book_edition_changes.before. The first work is the one that was changed.
type changeRecord struct {
	Editions  []string        `json:"-"`
	Works     []recordedWork  `json:"works"`
	Links     []recordedLink  `json:"links"`
	Decisions json.RawMessage `json:"decisions"`
	// After is what people said about the book right after two were linked.
	After bookState `json:"after,omitempty"`
}

type recordedWork struct {
	ID       string `json:"id"`
	ChosenID string `json:"chosen_id"`
	// State is set for each of two books that were linked.
	State bookState `json:"state,omitempty"`
}

type recordedLink struct {
	Edition    string    `json:"edition"`
	Work       string    `json:"work"`
	Source     string    `json:"source"`
	Confidence float64   `json:"confidence"`
	CreatedAt  time.Time `json:"created_at"`
}

// bookState holds the rows people and admins have on a book, by table.
type bookState map[string]json.RawMessage

// stateTables are the tables of what is said about a book as a whole, each with
// a condition that what a stored row r belongs to still exists. The user store
// in files (userdb.backend=sqlite) is not among them: there, what people said
// about two linked books stays with the first of them after an undo.
var stateTables = []struct{ table, exists string }{
	{"user_favorites", userExists},
	{"user_watchlist", userExists},
	{"user_ratings", userExists},
	{"user_not_interested", userExists},
	{"user_personal_collection_items", `EXISTS (SELECT 1 FROM user_personal_collections c WHERE c.user_id = r.user_id AND c.id = r.collection_id)`},
	{"library_collection_items", `EXISTS (SELECT 1 FROM library_collections c WHERE c.id = r.collection_id)`},
}

const userExists = `EXISTS (SELECT 1 FROM users u WHERE u.id = r.user_id)`

func readBookState(ctx context.Context, tx pgx.Tx, workID string) (bookState, error) {
	state := make(bookState)
	for _, t := range stateTables {
		var rows []byte
		if err := tx.QueryRow(ctx, `SELECT jsonb_agg(to_jsonb(t) - 'media_item_id') FROM `+t.table+` t WHERE t.media_item_id = $1`, workID).Scan(&rows); err != nil {
			return nil, fmt.Errorf("reading %s of book %s: %w", t.table, workID, err)
		}
		if rows != nil {
			state[t.table] = rows
		}
	}
	return state, nil
}

// restore puts back the rows of a book as they were before, in place of those
// that are as they were after the change. What people said since stays.
func (before bookState) restore(ctx context.Context, tx pgx.Tx, workID string, after bookState) error {
	list := func(rows json.RawMessage) string {
		if rows == nil {
			return "[]"
		}
		return string(rows)
	}
	for _, t := range stateTables {
		if _, err := tx.Exec(ctx, `
			DELETE FROM `+t.table+` t WHERE t.media_item_id = $1
			  AND to_jsonb(t) - 'media_item_id' = ANY (ARRAY(SELECT jsonb_array_elements($3::jsonb)))
			  AND to_jsonb(t) - 'media_item_id' <> ALL (ARRAY(SELECT jsonb_array_elements($2::jsonb)))`,
			workID, list(before[t.table]), list(after[t.table])); err != nil {
			return fmt.Errorf("undoing %s of book %s: %w", t.table, workID, err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO `+t.table+`
			SELECT r.* FROM jsonb_array_elements($2::jsonb) AS row,
			     jsonb_populate_record(NULL::`+t.table+`, row || jsonb_build_object('media_item_id', $1::text)) AS r
			WHERE `+t.exists+`
			ON CONFLICT DO NOTHING`, workID, list(before[t.table])); err != nil {
			return fmt.Errorf("restoring %s of book %s: %w", t.table, workID, err)
		}
	}
	return nil
}

// remember reads what a change of the book, and of the other book that is
// linked to it, is about to replace.
func (e *edit) remember(ctx context.Context, other *BookEditions) error {
	books := []*BookEditions{e.book}
	if other != nil {
		books = append(books, other)
	}
	r := &e.before
	for _, book := range books {
		work := recordedWork{ID: book.BookID, ChosenID: book.ChosenID}
		if other != nil {
			var err error
			if work.State, err = readBookState(ctx, e.tx, book.BookID); err != nil {
				return err
			}
		}
		r.Works, r.Editions = append(r.Works, work), append(r.Editions, book.ids()...)
	}
	rows, err := e.tx.Query(ctx, `
		SELECT edition_content_id, work_content_id, link_source, confidence, created_at FROM book_editions
		WHERE edition_content_id = ANY($1::text[]) ORDER BY edition_content_id`, r.Editions)
	if err != nil {
		return fmt.Errorf("reading the links of editions: %w", err)
	}
	if r.Links, err = pgx.CollectRows(rows, pgx.RowToStructByPos[recordedLink]); err != nil {
		return fmt.Errorf("reading the links of editions: %w", err)
	}
	if err := e.tx.QueryRow(ctx, `
		SELECT COALESCE(jsonb_agg(to_jsonb(d)), '[]') FROM literary_work_match_decisions d
		WHERE d.source_content_id = ANY($1::text[]) AND d.target_content_id = ANY($1::text[])`, r.Editions).Scan(&r.Decisions); err != nil {
		return fmt.Errorf("reading match decisions: %w", err)
	}
	return nil
}

// record stores the change with what it replaced, on the book as it is now.
func (e *edit) record(ctx context.Context, bookID string) error {
	if len(e.before.Works) > 1 {
		var err error
		if e.before.After, err = readBookState(ctx, e.tx, bookID); err != nil {
			return err
		}
	}
	before, err := json.Marshal(e.before)
	if err != nil {
		return fmt.Errorf("encoding a change of book %s: %w", bookID, err)
	}
	if _, err := e.tx.Exec(ctx, `DELETE FROM book_edition_changes WHERE created_at < now() - interval '30 days'`); err != nil {
		return fmt.Errorf("dropping old changes of books: %w", err)
	}
	if _, err := e.tx.Exec(ctx, `
		INSERT INTO book_edition_changes (work_content_id, edition_content_id, action, editions, before, created_by)
		VALUES ($1, $2, $3, $4, $5, (SELECT id FROM users WHERE id = $6))`, bookID, e.about, e.action, e.before.Editions, before, e.by); err != nil {
		return fmt.Errorf("recording a change of book %s: %w", bookID, err)
	}
	return nil
}

func (e *edit) undo(ctx context.Context, changeID int64) error {
	var editions []string
	var stored []byte
	var later bool
	err := e.tx.QueryRow(ctx, `
		SELECT c.editions, c.before, EXISTS (SELECT 1 FROM book_edition_changes n WHERE n.id > c.id AND n.editions && c.editions)
		FROM book_edition_changes c WHERE c.id = $1 AND c.work_content_id = $2 FOR UPDATE OF c`, changeID, e.book.BookID).Scan(&editions, &stored, &later)
	if errors.Is(err, pgx.ErrNoRows) {
		return catalog.ErrItemNotFound
	}
	if err != nil {
		return fmt.Errorf("reading change %d of book %s: %w", changeID, e.book.BookID, err)
	}
	if later {
		return ErrChangedSince
	}
	var was changeRecord
	if err := json.Unmarshal(stored, &was); err != nil {
		return fmt.Errorf("decoding change %d of book %s: %w", changeID, e.book.BookID, err)
	}
	now, err := e.lockEditions(ctx, editions)
	if err != nil {
		return err
	}
	was.Links = slices.DeleteFunc(was.Links, func(l recordedLink) bool { return now[l.Edition] == "" })

	works, err := e.restoreWorks(ctx, was, now)
	if err != nil {
		return err
	}
	if _, err := e.tx.Exec(ctx, `
		DELETE FROM literary_work_match_decisions WHERE source_content_id = ANY($1::text[]) AND target_content_id = ANY($1::text[])`, editions); err != nil {
		return fmt.Errorf("undoing match decisions: %w", err)
	}
	if _, err := e.tx.Exec(ctx, `
		INSERT INTO literary_work_match_decisions
		SELECT d.source_content_id, d.target_content_id, d.decision, u.id, d.created_at, d.updated_at
		FROM jsonb_populate_recordset(NULL::literary_work_match_decisions, $1) d
		LEFT JOIN users u ON u.id = d.created_by
		WHERE EXISTS (SELECT 1 FROM media_items WHERE content_id = d.source_content_id)
		  AND EXISTS (SELECT 1 FROM media_items WHERE content_id = d.target_content_id)`, was.Decisions); err != nil {
		return fmt.Errorf("restoring match decisions: %w", err)
	}
	var linked, books []string
	for _, link := range was.Links {
		linked, books = append(linked, link.Edition), append(books, works[link.Work])
		if _, err := e.tx.Exec(ctx, `
			UPDATE book_editions SET work_content_id = $2, link_source = $3, confidence = $4, created_at = $5, updated_at = now()
			WHERE edition_content_id = $1`, link.Edition, works[link.Work], link.Source, link.Confidence, link.CreatedAt); err != nil {
			return fmt.Errorf("restoring the link of edition %s: %w", link.Edition, err)
		}
	}
	if err := reattribute.MoveEditionsToBooks(ctx, e.tx, linked, books); err != nil {
		return err
	}
	for i, work := range was.Works {
		id := works[work.ID]
		if id == "" {
			continue // all its editions are gone
		}
		e.touched[id] = true
		if err := e.choose(ctx, id, work.ChosenID); err != nil {
			return err
		}
		if work.State == nil {
			continue
		}
		var after bookState
		if i == 0 {
			after = was.After
		}
		if err := work.State.restore(ctx, e.tx, id, after); err != nil {
			return err
		}
	}
	if _, err := e.tx.Exec(ctx, `DELETE FROM book_edition_changes WHERE id = $1`, changeID); err != nil {
		return fmt.Errorf("removing change %d of book %s: %w", changeID, e.book.BookID, err)
	}
	if i := slices.IndexFunc(was.Links, func(l recordedLink) bool { return l.Work == was.Works[0].ID }); i >= 0 {
		e.anchorID = was.Links[i].Edition
	}
	return nil
}

// lockEditions locks the editions that still exist, checks that the admin may
// edit them, and returns the work of each.
func (e *edit) lockEditions(ctx context.Context, editions []string) (map[string]string, error) {
	if _, err := e.tx.Exec(ctx, `
		SELECT 1 FROM media_items WHERE type = 'book' AND content_id IN (
			SELECT work_content_id FROM book_editions WHERE edition_content_id = ANY($1::text[])) ORDER BY content_id FOR UPDATE`, editions); err != nil {
		return nil, fmt.Errorf("locking books: %w", err)
	}
	if _, err := catalog.LockMetadataCurationItems(ctx, e.tx, editions...); err != nil {
		return nil, err
	}
	e.editions = append(e.editions, editions...)
	return catalog.BooksOfEditions(ctx, e.tx, editions)
}

// restoreWorks makes sure that each recorded work that still has an edition
// exists, and returns its ID now. One that has none of the recorded editions
// but was made for one of them goes, with what people said about it.
func (e *edit) restoreWorks(ctx context.Context, was changeRecord, now map[string]string) (map[string]string, error) {
	current := e.book.BookID
	first := was.Works[0].ID
	if current != first {
		// The book took over the ID of the one linked to it, or a catalog ID.
		free, err := e.isFree(ctx, first)
		if err != nil {
			return nil, err
		}
		if free {
			if err := renameWork(ctx, e.tx, current, first); err != nil {
				return nil, err
			}
			delete(e.touched, current)
			for edition, work := range now {
				if work == current {
					now[edition] = first
				}
			}
			current = first
		}
	}
	works := map[string]string{first: current}
	for _, link := range was.Links {
		if works[link.Work] != "" {
			continue
		}
		// The other book still exists when it kept an edition.
		if slices.ContainsFunc(was.Links, func(l recordedLink) bool { return now[l.Edition] == link.Work }) {
			works[link.Work] = link.Work
			continue
		}
		id, err := e.ownBook(ctx, link.Edition, link.Work)
		if err != nil {
			return nil, err
		}
		works[link.Work], now[link.Edition] = id, id
	}
	inUse := make(map[string]bool)
	for _, id := range works {
		inUse[id] = true
	}
	for _, link := range was.Links {
		from, to := now[link.Edition], works[link.Work]
		if inUse[from] {
			continue
		}
		var others bool
		if err := e.tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM book_editions WHERE work_content_id = $1 AND edition_content_id <> $2)`,
			from, link.Edition).Scan(&others); err != nil {
			return nil, fmt.Errorf("reading the editions of book %s: %w", from, err)
		}
		if others {
			e.touched[from] = true
			continue
		}
		if err := mergeWork(ctx, e.tx, from, to); err != nil {
			return nil, err
		}
	}
	return works, nil
}

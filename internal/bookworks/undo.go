package bookworks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/catalog/reattribute"
)

// The last change by hand of a book can be undone for an hour. An undo puts back
// exactly what the change did, or refuses: when an edition involved was deleted,
// got another ID, or is in another book than the change left it in. The person
// can then make the opposite change instead.
//
// What people said about the books is compared row by row. A row that is as the
// change left it goes back to what was there before, on both books, which can be
// nothing. A row that a person changed, added or removed since stays as they
// left it.

// changeRecord is what a change replaced, and how it left things, stored as
// book_edition_changes.before.
type changeRecord struct {
	Links     []recordedLink  `json:"links"`
	After     []recordedLink  `json:"after"`
	Decisions json.RawMessage `json:"decisions"`
	// Chosen are the chosen editions of the books that editions were in, by book.
	Chosen map[string]string `json:"chosen"`
	// State and AfterState are what people said about the book. Both, and Other,
	// are set when another book was linked to it.
	State      bookRows     `json:"state,omitempty"`
	AfterState bookRows     `json:"after_state,omitempty"`
	Other      *removedBook `json:"other,omitempty"`
}

type recordedLink struct {
	Edition    string    `json:"edition"`
	Work       string    `json:"work"`
	Source     string    `json:"source"`
	Confidence float64   `json:"confidence"`
	CreatedAt  time.Time `json:"created_at"`
}

// removedBook is a book that was merged into another, with its own fields and
// their locks.
type removedBook struct {
	ID    string          `json:"id"`
	Item  json.RawMessage `json:"item"`
	Work  json.RawMessage `json:"work"`
	Own   bookRows        `json:"own"`
	State bookRows        `json:"state"`
}

// bookRows holds the rows a book has in some tables, by table and without the
// book's ID.
type bookRows map[string][]json.RawMessage

// bookTable is a table with rows about a book: its column for the book, the
// other columns that name a row, and a condition that what a stored row r
// belongs to still exists.
type bookTable struct {
	name, idColumn, exists string
	key                    []string
}

const userExists = `EXISTS (SELECT 1 FROM users u WHERE u.id = r.user_id)`

// stateTables hold what people and admins say about a book, and move with it
// when it is merged into another (reattribute.Run). The user store in files
// (userdb.backend=sqlite) is not among them, so a link that joined two books
// cannot be undone there (ErrListsInFiles).
var stateTables = []bookTable{
	{"user_favorites", "media_item_id", userExists, []string{"user_id", "profile_id"}},
	{"user_watchlist", "media_item_id", userExists, []string{"user_id", "profile_id"}},
	{"user_ratings", "media_item_id", userExists, []string{"user_id", "profile_id"}},
	{"user_not_interested", "media_item_id", userExists, []string{"user_id", "profile_id"}},
	{"profile_title_allowances", "content_id", userExists, []string{"user_id", "profile_id"}},
	{"user_personal_collection_items", "media_item_id",
		`EXISTS (SELECT 1 FROM user_personal_collections c WHERE c.user_id = r.user_id AND c.id = r.collection_id)`,
		[]string{"user_id", "collection_id", "sub_item_id"}},
	{"library_collection_items", "media_item_id",
		`EXISTS (SELECT 1 FROM library_collections c WHERE c.id = r.collection_id)`, []string{"collection_id"}},
	{"custom_overlay_items", "content_id",
		`EXISTS (SELECT 1 FROM custom_overlays o WHERE o.id = r.overlay_id)`, []string{"overlay_id"}},
}

// ownTables hold the parts of a book's own fields that are not in media_items.
// An admin can have edited and locked them.
var ownTables = []bookTable{
	{"book_series", "content_id", `true`, nil},
	{"item_people", "content_id", `EXISTS (SELECT 1 FROM people p WHERE p.id = r.person_id)`, []string{"id"}},
}

func readRows(ctx context.Context, tx pgx.Tx, tables []bookTable, bookID string) (bookRows, error) {
	stored := make(bookRows)
	for _, t := range tables {
		rows, err := tx.Query(ctx, `SELECT to_jsonb(t) - '`+t.idColumn+`' FROM `+t.name+` t WHERE t.`+t.idColumn+` = $1`, bookID)
		if err != nil {
			return nil, fmt.Errorf("reading %s of book %s: %w", t.name, bookID, err)
		}
		if stored[t.name], err = pgx.CollectRows(rows, pgx.RowTo[json.RawMessage]); err != nil {
			return nil, fmt.Errorf("reading %s of book %s: %w", t.name, bookID, err)
		}
	}
	return stored, nil
}

// insert adds rows of the table to a book.
func (t bookTable) insert(ctx context.Context, tx pgx.Tx, bookID string, rows []json.RawMessage) error {
	if len(rows) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO `+t.name+`
		SELECT r.* FROM unnest($2::jsonb[]) AS row,
		     jsonb_populate_record(NULL::`+t.name+`, row || jsonb_build_object('`+t.idColumn+`', $1::text)) AS r
		WHERE `+t.exists+`
		ON CONFLICT DO NOTHING`, bookID, rows); err != nil {
		return fmt.Errorf("restoring %s of book %s: %w", t.name, bookID, err)
	}
	return nil
}

// byKey returns the rows by the columns that name them.
func (t bookTable) byKey(rows []json.RawMessage) (map[string]json.RawMessage, error) {
	named := make(map[string]json.RawMessage, len(rows))
	for _, row := range rows {
		var columns map[string]json.RawMessage
		if err := json.Unmarshal(row, &columns); err != nil {
			return nil, fmt.Errorf("decoding a row of %s: %w", t.name, err)
		}
		var key strings.Builder
		for _, column := range t.key {
			key.Write(columns[column])
			key.WriteByte(0)
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, row); err != nil {
			return nil, fmt.Errorf("decoding a row of %s: %w", t.name, err)
		}
		named[key.String()] = compact.Bytes()
	}
	return named, nil
}

// undoRows puts back the rows that are as a link of two books left them, on
// book and on other, whose rows had moved to book.
func (t bookTable) undoRows(ctx context.Context, tx pgx.Tx, bookID, otherID string, book, other, after []json.RawMessage) error {
	current, err := readRows(ctx, tx, []bookTable{t}, bookID)
	if err != nil {
		return err
	}
	var rows [4]map[string]json.RawMessage
	for i, set := range [][]json.RawMessage{current[t.name], after, book, other} {
		if rows[i], err = t.byKey(set); err != nil {
			return err
		}
	}
	now, left, before, moved := rows[0], rows[1], rows[2], rows[3]
	var remove, restore, giveBack []json.RawMessage
	keys := make(map[string]bool)
	for _, set := range rows {
		for key := range set {
			keys[key] = true
		}
	}
	for key := range keys {
		if !bytes.Equal(now[key], left[key]) {
			continue // changed, added or removed since
		}
		if !bytes.Equal(now[key], before[key]) {
			if now[key] != nil {
				remove = append(remove, now[key])
			}
			if before[key] != nil {
				restore = append(restore, before[key])
			}
		}
		if moved[key] != nil {
			giveBack = append(giveBack, moved[key])
		}
	}
	if len(remove) > 0 {
		if _, err := tx.Exec(ctx, `DELETE FROM `+t.name+` t WHERE t.`+t.idColumn+` = $1 AND to_jsonb(t) - '`+t.idColumn+`' = ANY ($2::jsonb[])`,
			bookID, remove); err != nil {
			return fmt.Errorf("undoing %s of book %s: %w", t.name, bookID, err)
		}
	}
	if err := t.insert(ctx, tx, bookID, restore); err != nil {
		return err
	}
	return t.insert(ctx, tx, otherID, giveBack)
}

func readLinks(ctx context.Context, tx pgx.Tx, editions []string) ([]recordedLink, error) {
	rows, err := tx.Query(ctx, `
		SELECT edition_content_id, work_content_id, link_source, confidence, created_at FROM book_editions
		WHERE edition_content_id = ANY($1::text[]) ORDER BY edition_content_id`, editions)
	if err != nil {
		return nil, fmt.Errorf("reading the links of editions: %w", err)
	}
	links, err := pgx.CollectRows(rows, pgx.RowToStructByPos[recordedLink])
	if err != nil {
		return nil, fmt.Errorf("reading the links of editions: %w", err)
	}
	return links, nil
}

// remember reads what a change is about to replace: links and decisions, and
// for another book that is merged into this one, all of it.
func (e *edit) remember(ctx context.Context, other *BookEditions) (err error) {
	r := &e.before
	if r.Links, err = readLinks(ctx, e.tx, e.editions); err != nil {
		return err
	}
	if err := e.tx.QueryRow(ctx, `
		SELECT jsonb_object_agg(w.work_content_id, COALESCE(w.chosen_edition_id, '')) FROM book_works w
		WHERE w.work_content_id IN (SELECT be.work_content_id FROM book_editions be WHERE be.edition_content_id = ANY($1::text[]))`, e.editions).Scan(&r.Chosen); err != nil {
		return fmt.Errorf("reading chosen editions: %w", err)
	}
	if err := e.tx.QueryRow(ctx, `
		SELECT COALESCE(jsonb_agg(to_jsonb(d)), '[]') FROM literary_work_match_decisions d
		WHERE d.source_content_id = ANY($1::text[]) AND d.target_content_id = ANY($1::text[])`, e.editions).Scan(&r.Decisions); err != nil {
		return fmt.Errorf("reading match decisions: %w", err)
	}
	if other == nil {
		return nil
	}
	if r.State, err = readRows(ctx, e.tx, stateTables, e.book.BookID); err != nil {
		return err
	}
	r.Other = &removedBook{ID: other.BookID}
	if r.Other.State, err = readRows(ctx, e.tx, stateTables, other.BookID); err != nil {
		return err
	}
	if r.Other.Own, err = readRows(ctx, e.tx, ownTables, other.BookID); err != nil {
		return err
	}
	if err := e.tx.QueryRow(ctx, `
		SELECT to_jsonb(w), to_jsonb(bw) FROM media_items w JOIN book_works bw ON bw.work_content_id = w.content_id
		WHERE w.content_id = $1`, other.BookID).Scan(&r.Other.Item, &r.Other.Work); err != nil {
		return fmt.Errorf("reading book %s: %w", other.BookID, err)
	}
	return nil
}

// record stores the change with how it left things. It is the last of each of
// its editions, so it takes the place of any other of them.
func (e *edit) record(ctx context.Context) (err error) {
	r := &e.before
	if r.After, err = readLinks(ctx, e.tx, e.editions); err != nil {
		return err
	}
	if r.Other != nil {
		if r.AfterState, err = readRows(ctx, e.tx, stateTables, e.book.BookID); err != nil {
			return err
		}
	}
	before, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("encoding a change of book %s: %w", e.book.BookID, err)
	}
	if _, err := e.tx.Exec(ctx, `DELETE FROM book_edition_changes WHERE editions && $1::text[]`, e.editions); err != nil {
		return fmt.Errorf("dropping earlier changes of book %s: %w", e.book.BookID, err)
	}
	if _, err := e.tx.Exec(ctx, `
		INSERT INTO book_edition_changes (work_content_id, edition_content_id, action, editions, before, created_by)
		VALUES ($1, $2, $3, $4, $5, (SELECT id FROM users WHERE id = $6))`, e.book.BookID, e.about, e.action, e.editions, before, e.by); err != nil {
		return fmt.Errorf("recording a change of book %s: %w", e.book.BookID, err)
	}
	return nil
}

// editionsOfChangeSQL selects the editions $1 of a change and those that the
// books $2, where they are and were, have now. An undo writes to all of these
// books.
const editionsOfChangeSQL = `
	SELECT id FROM unnest($1::text[]) AS id
	UNION SELECT edition_content_id FROM book_editions WHERE work_content_id = ANY($2::text[])`

// readUndo returns the last change of the book, or nil when the admin cannot
// undo it: it is too old, it joined two books whose lists are in files, or a book
// that it would write to has an edition in a library that they may not edit.
func (s *Service) readUndo(ctx context.Context, q querier, bookID string) (*BookChange, error) {
	var change BookChange
	var editions, books []string
	var joined bool
	err := q.QueryRow(ctx, `
		SELECT id, action, edition_content_id, created_at, editions || edition_content_id::text, before ? 'other',
		       ARRAY(SELECT link->>'work' FROM jsonb_array_elements((before->'links') || (before->'after')) AS link)
		FROM book_edition_changes
		WHERE work_content_id = $1 AND created_at > now() - `+undoWindow+`
		ORDER BY id DESC LIMIT 1`, bookID).Scan(&change.ID, &change.Action, &change.EditionID, &change.At, &editions, &joined, &books)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the last change of book %s: %w", bookID, err)
	}
	if joined && s.listsInFiles {
		return nil, nil
	}
	if !access.HasMetadataCurationAuthorizer(ctx) {
		return &change, nil
	}
	rows, err := q.Query(ctx, `
		SELECT ARRAY(SELECT held.media_folder_id FROM `+catalog.LibraryMembershipsWithHidden+` held WHERE held.content_id = e.id)
		FROM (`+editionsOfChangeSQL+`) AS e(id)`, editions, books)
	if err != nil {
		return nil, fmt.Errorf("reading the libraries of the last change of book %s: %w", bookID, err)
	}
	libraries, err := pgx.CollectRows(rows, pgx.RowTo[[]int])
	if err != nil {
		return nil, fmt.Errorf("reading the libraries of the last change of book %s: %w", bookID, err)
	}
	for _, ids := range libraries {
		switch err := access.AuthorizeMetadataCurationLibraries(ctx, ids); {
		case errors.Is(err, access.ErrMetadataCurationScope):
			return nil, nil
		case err != nil:
			return nil, err
		}
	}
	return &change, nil
}

func (e *edit) undo(ctx context.Context, changeID int64) error {
	var stored []byte
	err := e.tx.QueryRow(ctx, `
		DELETE FROM book_edition_changes WHERE id = $1 AND work_content_id = $2 AND created_at > now() - `+undoWindow+`
		RETURNING editions, before`, changeID, e.book.BookID).Scan(&e.editions, &stored)
	if errors.Is(err, pgx.ErrNoRows) {
		return catalog.ErrItemNotFound
	}
	if err != nil {
		return fmt.Errorf("reading change %d of book %s: %w", changeID, e.book.BookID, err)
	}
	var was changeRecord
	if err := json.Unmarshal(stored, &was); err != nil {
		return fmt.Errorf("decoding change %d of book %s: %w", changeID, e.book.BookID, err)
	}
	if was.Other != nil && e.s.listsInFiles {
		return ErrListsInFiles
	}
	if err := e.lockAsLeft(ctx, was); err != nil {
		return err
	}
	if was.Other != nil {
		if err := e.recreate(ctx, was.Other); err != nil {
			return err
		}
	}
	// The book that an edition moved to goes. What people said about it since
	// moves along.
	editions, books := make([]string, len(was.Links)), make([]string, len(was.Links))
	kept := make(map[string]bool)
	for i, link := range was.Links {
		editions[i], books[i], kept[link.Work] = link.Edition, link.Work, true
	}
	for i, link := range was.After {
		if !kept[link.Work] {
			var more bool
			if err := e.tx.QueryRow(ctx, `
				SELECT EXISTS (SELECT 1 FROM book_editions WHERE work_content_id = $1 AND edition_content_id <> $2)`, link.Work, link.Edition).Scan(&more); err != nil {
				return fmt.Errorf("reading the editions of book %s: %w", link.Work, err)
			}
			if more {
				return ErrChangedSince
			}
			if err := mergeWork(ctx, e.tx, link.Work, books[i]); err != nil {
				return err
			}
		}
	}
	for _, link := range was.Links {
		e.touched[link.Work] = true
		if _, err := e.tx.Exec(ctx, `
			UPDATE book_editions SET work_content_id = $2, link_source = $3, confidence = $4, created_at = $5, updated_at = now()
			WHERE edition_content_id = $1`, link.Edition, link.Work, link.Source, link.Confidence, link.CreatedAt); err != nil {
			return fmt.Errorf("restoring the link of edition %s: %w", link.Edition, err)
		}
	}
	if err := editionsMoved(ctx, e.tx, editions, books); err != nil {
		return err
	}
	for book, chosen := range was.Chosen {
		if err := e.choose(ctx, book, chosen); err != nil {
			return err
		}
	}
	if _, err := e.tx.Exec(ctx, `
		DELETE FROM literary_work_match_decisions WHERE source_content_id = ANY($1::text[]) AND target_content_id = ANY($1::text[])`, editions); err != nil {
		return fmt.Errorf("undoing match decisions: %w", err)
	}
	if _, err := e.tx.Exec(ctx, `
		INSERT INTO literary_work_match_decisions
		SELECT d.source_content_id, d.target_content_id, d.decision, u.id, d.created_at, d.updated_at
		FROM jsonb_populate_recordset(NULL::literary_work_match_decisions, $1) d
		LEFT JOIN users u ON u.id = d.created_by`, was.Decisions); err != nil {
		return fmt.Errorf("restoring match decisions: %w", err)
	}
	if was.Other == nil {
		return nil
	}
	for _, t := range stateTables {
		if err := t.undoRows(ctx, e.tx, e.book.BookID, was.Other.ID, was.State[t.name], was.Other.State[t.name], was.AfterState[t.name]); err != nil {
			return err
		}
	}
	return nil
}

// lockAsLeft locks the editions of a change, the books they are in and were in,
// and every edition that those have now. It checks that the admin may edit them
// all, and that each edition of the change is still where the change left it.
func (e *edit) lockAsLeft(ctx context.Context, was changeRecord) error {
	var books []string
	for _, link := range slices.Concat(was.Links, was.After) {
		books = append(books, link.Work)
	}
	if _, err := e.tx.Exec(ctx, `
		SELECT 1 FROM media_items WHERE content_id = ANY($1::text[]) ORDER BY content_id FOR UPDATE`, books); err != nil {
		return fmt.Errorf("locking books: %w", err)
	}
	rows, err := e.tx.Query(ctx, editionsOfChangeSQL, e.editions, books)
	if err != nil {
		return fmt.Errorf("reading the editions of a change: %w", err)
	}
	involved, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("reading the editions of a change: %w", err)
	}
	if _, err := catalog.LockMetadataCurationItems(ctx, e.tx, involved...); err != nil {
		return err
	}
	now, err := readLinks(ctx, e.tx, e.editions)
	if err != nil {
		return err
	}
	if !slices.EqualFunc(now, was.After, func(a, b recordedLink) bool { return a.Edition == b.Edition && a.Work == b.Work }) {
		return ErrChangedSince
	}
	return nil
}

// recreate brings back a book that was merged into another, with its ID, its
// own fields and their locks.
func (e *edit) recreate(ctx context.Context, book *removedBook) error {
	var exists bool
	if err := e.tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM media_items WHERE content_id = $1)`, book.ID).Scan(&exists); err != nil {
		return fmt.Errorf("reading whether book %s exists: %w", book.ID, err)
	}
	if exists {
		return ErrChangedSince // another book has its ID now
	}
	// Columns that PostgreSQL computes cannot be written.
	var columns string
	if err := e.tx.QueryRow(ctx, `
		SELECT string_agg(quote_ident(attname), ', ' ORDER BY attnum) FROM pg_attribute
		WHERE attrelid = 'public.media_items'::regclass AND attnum > 0 AND NOT attisdropped AND attgenerated = ''`).Scan(&columns); err != nil {
		return fmt.Errorf("reading the columns of a book: %w", err)
	}
	for _, step := range []struct {
		sql string
		row json.RawMessage
	}{
		{`INSERT INTO media_items (` + columns + `) SELECT ` + columns + ` FROM jsonb_populate_record(NULL::media_items, $1)`, book.Item},
		{`INSERT INTO book_works SELECT * FROM jsonb_populate_record(NULL::book_works, $1)`, book.Work},
	} {
		if _, err := e.tx.Exec(ctx, step.sql, step.row); err != nil {
			return fmt.Errorf("bringing back book %s: %w", book.ID, err)
		}
	}
	for _, t := range ownTables {
		if err := t.insert(ctx, e.tx, book.ID, book.Own[t.name]); err != nil {
			return err
		}
	}
	return reattribute.NoteBookCreated(ctx, e.tx, book.ID)
}

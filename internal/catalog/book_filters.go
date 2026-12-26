package catalog

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/models"
)

// What a filter, a rule, a facet, a letter or a tab tests of a book is what the viewer
// is shown of it (see book_shown.go). The row of a book has the text, the authors and
// the series of its source edition, and the narrators of all editions. If a viewer who
// may not see one of those could filter by it, they would learn its genres, its
// narrators and, letter by letter, its title.
//
// So a viewer with limits tests a book by the edition that stands for it: the first in
// the stored order that they may see. Its text, authors and series count, and the
// narrators of every edition they may see. What an admin wrote on the book counts for
// everyone. Queries for viewers without limits do not change.

// The relations of what a limited viewer is shown of books, which
// QueryBuilder.leadingCTEs defines for the fragments that name them.
const (
	// seenEditions are the editions the viewer may see (seenEditionsSQL).
	seenEditions = "seen_editions"
	// shownEditions are those of them that stand for their books (shownEditionsSQL).
	shownEditions = "shown_editions"
)

// seenEditionsSQL selects the editions that the viewer may see, each with its book, its
// place in the order, its format, its text and more of its columns.
func seenEditionsSQL(viewer AccessFilter, more []string, args *[]any, argIdx *int) string {
	return "SELECT be.work_content_id, be.edition_content_id, be.shown_order, edition.type AS format, edition." + strings.Join(slices.Concat(bookTextColumns, more), ", edition.") +
		" FROM book_editions be JOIN media_items edition ON edition.content_id = be.edition_content_id" +
		" WHERE " + editionConditions(viewer, false, args, argIdx)
}

// shownEditionsSQL selects the edition that stands for each book, from seen, a relation
// as seenEditionsSQL gives. A condition on their text finds them by an index.
func shownEditionsSQL(seen string) string {
	return "SELECT first_seen.* FROM " + seen + " first_seen WHERE " + standsSQL(seen, "")
}

// standsSQL holds for the row first_seen of seen when it stands for its book. fence keeps
// a query that finds few editions from ordering those of every book, see
// ItemRead.Fenced.
func standsSQL(seen, fence string) string {
	return "NOT EXISTS (SELECT 1 FROM " + seen + ` sooner
		WHERE sooner.work_content_id = first_seen.work_content_id
		  AND (sooner.shown_order, sooner.edition_content_id) < (first_seen.shown_order, first_seen.edition_content_id)` + fence + ")"
}

// everyShownEditionSQL is the relation of shownEditionsSQL for a query that reads whole
// libraries: sorting the editions of all books once takes half the time.
func everyShownEditionSQL(seen string) string {
	return "(SELECT DISTINCT ON (work_content_id) * FROM " + seen + " every ORDER BY work_content_id, shown_order, edition_content_id)"
}

// shownBooks renders what a query tests of the items mi, among them books, as a viewer
// with limits is shown them. Its methods accept nil, for a query whose items are all
// tested by their own rows.
type shownBooks struct {
	viewer AccessFilter
	// seen is the relation seenEditions, by name in a query with leading CTEs. Any other
	// has it as a subquery, which relation renders once a fragment needs it: PostgreSQL
	// refuses arguments that a query does not use.
	seen   string
	args   *[]any
	argIdx *int
	// plain says that the query keeps to books without a locked field, which their
	// editions describe alone. An index then finds the editions that a condition admits.
	plain bool
	// byKey says that the query finds its items by a key, or finds few. It then looks up
	// the edition of each book.
	byKey bool
	// more are columns that the query reads beside bookTextColumns.
	more []string
	// used is set once a fragment reads the editions, and usesText once one reads their
	// text, for which the query needs the join.
	used, usesText bool
}

// limitedReader returns the viewer of filter when a query for items of types, empty for
// any, can return books and has to test them as that viewer is shown them. It is nil when
// every item is tested by its own row.
func limitedReader(filter AccessFilter, types []string) *AccessFilter {
	if rowsJudgedAmong(types, filter.withoutAbsentBooks(types)) == everyRow {
		return nil
	}
	viewer := filter.viewer()
	// A list of IDs says which items a query is about, not what the viewer may see.
	viewer.AllowedContentIDs = nil
	if !viewer.NarrowsCatalog() {
		return nil
	}
	return &viewer
}

// newShownBooks is shownBooks for a query without leading CTEs, whose arguments it
// binds.
func newShownBooks(filter AccessFilter, types []string, byKey bool, args *[]any, argIdx *int) *shownBooks {
	reader := limitedReader(filter, types)
	if reader == nil {
		return nil
	}
	return &shownBooks{viewer: *reader, byKey: byKey, args: args, argIdx: argIdx}
}

func (s *shownBooks) relation() string {
	s.used = true
	if s.seen == "" {
		s.seen = "(" + seenEditionsSQL(s.viewer, s.more, s.args, s.argIdx) + ")"
	}
	return s.seen
}

// standing is the relation of the editions that stand for their books, for the credits or
// series of those. few says that the query looks for a few, also when it reads many items.
func (s *shownBooks) standing(few bool) string {
	fence := ""
	if few || s.byKey {
		fence = " OFFSET 0"
	}
	return "(SELECT * FROM " + s.relation() + " first_seen WHERE " + standsSQL(s.relation(), fence) + ")"
}

// ofItem is relation, whose rows have a content_id, for a query that joins it to mi. One
// that finds its items by a key then reads the rows of those alone.
func (s *shownBooks) ofItem(relation string, few bool) string {
	if few || !s.byKey {
		return relation
	}
	return "LATERAL (SELECT * FROM " + relation + " of_item WHERE of_item.content_id = mi.content_id OFFSET 0)"
}

// searchedTitleColumns hold the titles of an item as a search compares them.
var searchedTitleColumns = []string{"title_normalized", "original_title_normalized", "sort_title_normalized", "search_title_vector"}

// forSearch is s for a query that compares searchedTitleColumns.
func (s *shownBooks) forSearch() *shownBooks {
	if s != nil {
		s.more = searchedTitleColumns
	}
	return s
}

// bookTextLocks are the columns of a book that filters and searches test and that hold
// text of its source edition, each with the lock that keeps it as an admin wrote it.
var bookTextLocks = map[string]int{
	"title": fieldNameLocked, "sort_title": fieldNameLocked, "original_title": fieldNameLocked,
	"title_normalized": fieldNameLocked, "original_title_normalized": fieldNameLocked, "sort_title_normalized": fieldNameLocked, "search_title_vector": fieldNameLocked,
	"overview": fieldOverviewLocked, "tagline": fieldOverviewLocked, "genres": fieldGenresLocked,
	"year": fieldReleaseDatesLocked, "release_date": fieldReleaseDatesLocked,
}

var bookTextPattern = regexp.MustCompile(`\bmi\.(` + strings.Join(slices.Sorted(maps.Keys(bookTextLocks)), "|") + `)\b`)

var itemColumnPattern = regexp.MustCompile(`\bmi\.\w+`)

// column is the column name of mi as the viewer is shown it.
func (s *shownBooks) column(name string) string {
	lock, isText := bookTextLocks[name]
	if s == nil || !isText {
		return "mi." + name
	}
	s.relation()
	s.usesText = true
	if s.plain {
		return "shown." + name
	}
	return fmt.Sprintf("(CASE WHEN mi.type <> '%[1]s' OR shown.shown_order = 1 OR %[2]d = ANY(mi.locked_fields) THEN mi.%[3]s ELSE shown.%[3]s END)",
		bookItemType, lock, name)
}

// text is an expression or a condition over mi, with the columns as the viewer is shown
// them. It finds them by name, so that a new rule cannot forget books.
func (s *shownBooks) text(sql string) string {
	if s == nil {
		return sql
	}
	return bookTextPattern.ReplaceAllStringFunc(sql, func(column string) string {
		return s.column(strings.TrimPrefix(column, "mi."))
	})
}

// owner is the ID of the item whose authors or series mi has for the viewer, locks being
// the fields that keep them as an admin wrote them. On items that are read, authorsID and
// seriesID are the same.
func (s *shownBooks) owner(locks ...int) string {
	if s == nil {
		return "mi.content_id"
	}
	s.relation()
	s.usesText = true
	return fmt.Sprintf("(CASE WHEN mi.type <> '%s' OR mi.locked_fields && ARRAY[%s] THEN mi.content_id ELSE shown.edition_content_id END)", bookItemType, sqlInts(locks))
}

// candidates selects the items that may be among those a query finds by their owner, from
// the owners, a query for their content_id: the books of the editions among these too.
func (s *shownBooks) candidates(owners string) string {
	if s == nil {
		return owners
	}
	return "SELECT COALESCE(link.work_content_id, owner.content_id) FROM (" + owners + ") owner LEFT JOIN book_editions link ON link.edition_content_id = owner.content_id"
}

// join is what a query appends to its FROM clause for what column, text and owner gave it,
// "" when it needs nothing.
func (s *shownBooks) join() string {
	if s == nil || !s.usesText {
		return ""
	}
	lookup := "LATERAL (SELECT * FROM " + s.seen + " seen WHERE seen.work_content_id = mi.content_id" +
		" ORDER BY seen.shown_order, seen.edition_content_id LIMIT 1) shown ON "
	switch {
	case s.plain && s.byKey:
		return " JOIN " + lookup + cursorTruePredicate
	case s.plain:
		return " JOIN " + shownEditions + " shown ON shown.work_content_id = mi.content_id"
	case s.byKey:
		return " LEFT JOIN " + lookup + "mi.type = '" + bookItemType + "'"
	default:
		return " LEFT JOIN " + everyShownEditionSQL(s.seen) + " shown ON shown.work_content_id = mi.content_id"
	}
}

// bookCreditKinds are the kinds of credits that a book has.
var bookCreditKinds = []models.PersonKind{models.PersonKindAuthor, models.PersonKindNarrator}

// credits is the relation of the credits of items, with the content_id, person_id and
// kind of item_people. A book has only those of kinds. few says that the query reads the
// credits of one person, or of a few.
func (s *shownBooks) credits(few bool, kinds ...models.PersonKind) string {
	if s == nil {
		return "item_people"
	}
	locked := func(bookID string) string { return lockedBookSQL(bookID, fieldCastLocked, fieldCrewLocked) }
	creditsOf := func(editions string, kind models.PersonKind) string {
		return fmt.Sprintf(`SELECT credited.work_content_id, ip.person_id, ip.kind FROM item_people ip JOIN %s credited ON credited.edition_content_id = ip.content_id
			WHERE ip.kind = %d AND NOT %s`, editions, kind, locked("credited.work_content_id"))
	}
	arms := []string{
		"SELECT ip.content_id, ip.person_id, ip.kind FROM item_people ip WHERE NOT EXISTS (SELECT 1 FROM media_items book WHERE book.content_id = ip.content_id AND book.type = '" + bookItemType + "')",
		"SELECT ip.content_id, ip.person_id, ip.kind FROM item_people ip WHERE " + locked("ip.content_id"),
	}
	if slices.Contains(kinds, models.PersonKindAuthor) {
		arms = append(arms, creditsOf(s.standing(few), models.PersonKindAuthor))
	}
	if slices.Contains(kinds, models.PersonKindNarrator) {
		// As on the row of the book, an edition that is in no library names no narrators.
		arms = append(arms, creditsOf(s.relation(), models.PersonKindNarrator)+" AND "+InBooksLibraryWhere("credited.edition_content_id"))
	}
	return s.ofItem("("+strings.Join(arms, "\n\t\t\tUNION ALL\n\t\t\t")+")", few)
}

// series is the relation of the series of items, as bookSeriesSQL gives it. few says that
// the query reads the books of one series, or of a few.
func (s *shownBooks) series(few bool) string {
	if s == nil {
		return bookSeriesSQL("", true)
	}
	const ofItems = "(SELECT content_id, series_name, series_index FROM audiobook_series UNION ALL SELECT content_id, series_name, series_index FROM ebook_series)"
	return s.ofItem(`(SELECT named.content_id, named.series_name, named.series_index FROM `+ofItems+` named
			WHERE NOT EXISTS (SELECT 1 FROM media_items book WHERE book.content_id = named.content_id AND book.type = '`+bookItemType+`')
			UNION ALL
			SELECT named.content_id, named.series_name, named.series_index FROM book_series named WHERE `+lockedBookSQL("named.content_id", fieldSeriesLocked)+`
			UNION ALL
			SELECT titled.work_content_id, named.series_name, named.series_index FROM `+ofItems+` named JOIN `+s.standing(few)+` titled ON titled.edition_content_id = named.content_id
			WHERE NOT `+lockedBookSQL("titled.work_content_id", fieldSeriesLocked)+")", few)
}

// lockedBookSQL holds for the book bookID when an admin locked one of fields on it, or
// any field when none is named. Few books have a lock, and idx_media_items_locked_books
// finds them.
func lockedBookSQL(bookID string, fields ...int) string {
	oneOf := ""
	if len(fields) > 0 {
		oneOf = " AND locked.locked_fields && ARRAY[" + sqlInts(fields) + "]"
	}
	return "EXISTS (SELECT 1 FROM media_items locked WHERE locked.content_id = " + bookID + " AND locked.type = '" + bookItemType +
		"' AND locked.locked_fields <> '{}'" + oneOf + ")"
}

// sqlInts writes constants as the elements of an SQL array.
func sqlInts(values []int) string {
	return strings.Trim(strings.ReplaceAll(fmt.Sprint(values), " ", ", "), "[]")
}

// countShownBooksSQL is countBooksSQL for the books of partPlainBooks. It reads only
// editions, and is "" when a rule reads another column of the book than its ID.
//
// Reading all editions once takes about as long as counting every book. Starting from the
// matches is faster when they are few, and three times as slow when most books match. The
// planner cannot tell, so the query counts what the rules match, up to a limit.
func (qb *QueryBuilder) countShownBooksSQL(def QueryDefinition) (books, where string, args []any, err error) {
	if where, args, err = qb.Build(def); err != nil {
		return "", "", nil, err
	}
	where = qb.shown.text(where)
	columns := itemColumnPattern.FindAllString(where, -1)
	if where == "" || qb.RequiresUserHistoryCTE() || slices.ContainsFunc(columns, func(column string) bool { return column != "mi.content_id" }) {
		return "", "", nil, nil
	}
	held := "SELECT DISTINCT content_id FROM media_item_libraries"
	if libraries := qb.books.listed.AllowedLibraryIDs; libraries != nil {
		args = append(args, libraries)
		held += fmt.Sprintf(" WHERE media_folder_id = ANY($%d)", len(args))
	}
	const from = " shown CROSS JOIN LATERAL (SELECT shown.work_content_id AS content_id) mi WHERE "
	unlocked := " AND NOT " + lockedBookSQL("mi.content_id")
	// The listing needs a visible edition in its libraries and format, not the shown one.
	onePass := "SELECT mi.content_id FROM (SELECT DISTINCT ON (every.work_content_id) every.*, bool_or(held.content_id IS NOT NULL" + qb.inScopeFormat("every.format") +
		") OVER (PARTITION BY every.work_content_id) AS listed FROM " + seenEditions + " every LEFT JOIN (" + held + ") held ON held.content_id = every.edition_content_id" +
		" ORDER BY every.work_content_id, every.shown_order, every.edition_content_id)" + from + where + " AND shown.listed" + unlocked
	if len(columns) > 0 {
		return "FROM (" + onePass + ") mi", cursorTruePredicate, args, nil
	}
	matching := fmt.Sprintf("(SELECT COUNT(*) FROM (SELECT 1 FROM media_items shown WHERE shown.type IN ('%s') AND %s LIMIT %d) matching)",
		strings.Join(editionItemTypes, "', '"), where, manyEditions)
	fromMatches := "SELECT mi.content_id FROM " + shownEditions + from + where + " AND EXISTS (SELECT 1 FROM " + qb.listedEditions() +
		" le WHERE le.work_content_id = mi.content_id" + qb.inScopeFormat("le.format") + ")" + unlocked
	return fmt.Sprintf("FROM (%s AND %s < %d UNION ALL %s AND %s = %d) mi", fromMatches, matching, manyEditions, onePass, matching, manyEditions),
		cursorTruePredicate, args, nil
}

// manyEditions is how many editions a rule may match for a count to start from them.
var manyEditions = 30_000

// testsBookText reports whether a rule of the definition tests text of a book's row.
func (q QueryDefinition) testsBookText() bool {
	return slices.ContainsFunc(q.Groups, func(group QueryGroup) bool {
		return slices.ContainsFunc(group.Rules, func(rule QueryRule) bool {
			switch rule.Field {
			case querySortTitle, "genre", "year", ruleFieldDecade, querySortReleaseDate:
				return true
			default:
				return false
			}
		})
	})
}

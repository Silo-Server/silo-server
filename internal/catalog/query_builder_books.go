package catalog

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/librarykind"
)

// A book has no files, length or progress of its own: its editions have them.
// The rules and sorts that read these therefore look through the book to the
// editions the viewer may see, and answer for the book. The fragments below do
// that for a QueryBuilder whose rows are all books (WithBooks). A query that
// returns other items too reads the two kinds in separate parts, see
// query_parts.go.

// The relations of a book's editions, which QueryBuilder.leadingCTEs defines
// for the fragments that name them. All have work_content_id, the book.
const (
	// allEditions are the editions the viewer may not see too. A book the profile
	// finished in one of those stays finished: that is its own history.
	allEditions = "book_editions"
	// visibleEditions are the editions the viewer may see, with the columns of
	// editionsSQL. A book is in progress in one of them.
	visibleEditions = "visible_editions"
	// listedEditions are the ones the query lists their books for: visible, and in
	// one of the query's libraries.
	listedEditions = "listed_editions"
	// listedFiles are the files of listedEditions that the viewer may have, with
	// the columns of filesOfEditionsSQL.
	listedFiles = "listed_files"
)

// bookEditions is how a QueryBuilder looks through books to their editions.
type bookEditions struct {
	// visible and listed are the filters behind the relations.
	visible, listed                    AccessFilter
	usesVisible, usesListed, usesFiles bool
	// format is the one that the query's media scope names, "" for either. The
	// rules and sorts on files and length then read the editions in it.
	format string
	// only are the books that the query is about, nil for all.
	only []string
	// counted says that the query reads every book, to count them.
	counted bool
	// takeRule has Build take out the first rule that editions decide, leaving TRUE
	// in its place. taken is that rule, as a query of its books. See countBooksSQL.
	takeRule bool
	taken    string
}

// WithBooks says that every row of the query is a book. visible is the viewer's
// access, listed the filter that the query lists books with, and scope its media
// scope.
func (qb *QueryBuilder) WithBooks(visible, listed AccessFilter, scope string) *QueryBuilder {
	qb.books = &bookEditions{visible: visible, listed: listed}
	if slices.Contains(editionItemTypes, scope) {
		qb.books.format = scope
	}
	return qb
}

// WithShownBooks says that rows of the query can be books, which its rules test as
// viewer is shown them.
func (qb *QueryBuilder) WithShownBooks(viewer AccessFilter, plain, byKey bool) *QueryBuilder {
	qb.shown = &shownBooks{viewer: viewer, seen: seenEditions, plain: plain, byKey: byKey}
	return qb
}

func (qb *QueryBuilder) visibleEditions() string {
	qb.books.usesVisible = true
	return visibleEditions
}

func (qb *QueryBuilder) listedEditions() string {
	qb.books.usesListed = true
	return listedEditions
}

func (qb *QueryBuilder) listedFiles() string {
	qb.books.usesFiles = true
	return listedFiles
}

// inScopeFormat is the condition, preceded by AND, that keeps to the format of the
// media scope. column holds the format of an edition. A page excludes the other
// format instead: for one format the planner expects few matches, and would find
// them all before the first.
func (qb *QueryBuilder) inScopeFormat(column string) string {
	for i, format := range editionItemTypes {
		if format != qb.books.format {
			continue
		}
		if qb.books.counted {
			return " AND " + column + " = '" + format + "'"
		}
		return " AND " + column + " <> '" + editionItemTypes[1-i] + "'"
	}
	return ""
}

// leadingCTEs returns the definitions that the clauses and joins built so far
// refer to, in the order they must appear. Their arguments are numbered from
// $1, so the rest of the statement moves up by len(args).
func (qb *QueryBuilder) leadingCTEs() (definitions []string, args []any) {
	args = qb.UserHistoryCTEArgs()
	argIdx := len(args) + 1
	if qb.books != nil {
		define := func(name string, filter AccessFilter) {
			// Inlined into each reference, so a page reads the editions of a few
			// books and not those of the whole catalog.
			editions := editionsSQL(filter, &args, &argIdx)
			if qb.books.only != nil {
				editions += fmt.Sprintf(" AND be.work_content_id = ANY($%d::text[])", argIdx)
				args = append(args, qb.books.only)
				argIdx++
			}
			definitions = append(definitions, name+" AS NOT MATERIALIZED (\n\t"+editions+"\n)")
		}
		if qb.books.usesVisible {
			define(visibleEditions, qb.books.visible)
		}
		if qb.books.usesListed || qb.books.usesFiles {
			define(listedEditions, qb.books.listed)
		}
		if qb.books.usesFiles {
			definitions = append(definitions, listedFiles+" AS NOT MATERIALIZED (\n\t"+
				filesOfEditionsSQL(listedEditions, qb.books.listed, &args, &argIdx)+"\n)")
		}
	}
	if qb.shown != nil && qb.shown.used {
		definitions = append(definitions,
			seenEditions+" AS NOT MATERIALIZED (\n\t"+seenEditionsSQL(qb.shown.viewer, nil, &args, &argIdx)+"\n)",
			shownEditions+" AS NOT MATERIALIZED (\n\t"+shownEditionsSQL(seenEditions)+"\n)")
	}
	switch {
	case !qb.requireUserHistoryCTE:
	case qb.books != nil:
		definitions = append(definitions, fmt.Sprintf(`user_last_watched AS (
	SELECT ve.work_content_id AS media_item_id, MAX(read.read_at) AS last_watched
	%s
	GROUP BY ve.work_content_id
)`, readBooksSQL(finishedEditionsSQL(1), allEditions)))
	default:
		definitions = append(definitions, UserHistoryCTESQL(1))
	}
	return definitions, args
}

// editionsSQL selects the editions of books that the filter lets the viewer
// see, each judged by its own row as ApplyItemAccess judges it: its content ID,
// its book's, its format and its length.
func editionsSQL(filter AccessFilter, args *[]any, argIdx *int) string {
	// A LEFT JOIN, so that the planner drops it where nothing reads the item.
	return "SELECT be.edition_content_id, be.work_content_id, edition.type AS format, edition.runtime" +
		" FROM book_editions be LEFT JOIN media_items edition ON edition.content_id = be.edition_content_id" +
		" WHERE " + editionConditions(filter, true, args, argIdx)
}

// filesOfEditionsSQL selects the present files of editions, a relation as
// editionsSQL gives, that the viewer may have: an edition can also have files in a
// library they may not use. The columns are those of media_files, and the book and
// the format of the edition.
func filesOfEditionsSQL(editions string, filter AccessFilter, args *[]any, argIdx *int) string {
	conditions := shownFileAccessConditions("mf", fileShownByFormatSQL("mf", "le.format"), filter, func(value any) int {
		*args = append(*args, value)
		*argIdx++
		return *argIdx - 1
	})
	return "SELECT le.work_content_id, le.format AS edition_format, mf.*" +
		" FROM " + editions + " le JOIN media_files mf ON mf.content_id = le.edition_content_id" +
		" WHERE mf.missing_since IS NULL AND " + strings.Join(conditions, " AND ")
}

// editionConditions is what the filter demands of the edition be of a book,
// whose own row is edition. listed is ItemRead.Listed.
func editionConditions(filter AccessFilter, listed bool, args *[]any, argIdx *int) string {
	return readEditionConditions(filter, ItemRead{Listed: listed}, args, argIdx)
}

// foundEditionConditions is editionConditions for a query that finds the editions
// by their titles.
func foundEditionConditions(filter AccessFilter, args *[]any, argIdx *int) string {
	return readEditionConditions(filter, ItemRead{Listed: true, Fenced: true}, args, argIdx)
}

func readEditionConditions(filter AccessFilter, read ItemRead, args *[]any, argIdx *int) string {
	const editionID = "be.edition_content_id"
	binds := accessBinds{filter: filter, args: args, argIdx: argIdx}
	conditions := binds.libraryConditions("edition", editionID, read, everyRow)
	if read.Fenced {
		conditions = fenced(conditions)
	}
	conditions = append(conditions, binds.limitConditions("edition", editionID, everyRow)...)
	return strings.Join(conditions, " AND ")
}

// ofListedEdition matches a book with a listed edition le for which condition
// holds.
func (qb *QueryBuilder) ofListedEdition(condition string) string {
	return qb.bookWith(qb.listedEditions(), "le", condition)
}

// bookWith matches a book for which the relation editions, aliased alias, has a
// row where condition holds.
func (qb *QueryBuilder) bookWith(editions, alias, condition string) string {
	if qb.books.takeRule {
		qb.books.takeRule = false
		qb.books.taken = fmt.Sprintf("SELECT %[2]s.work_content_id FROM %[1]s %[2]s WHERE %[3]s", editions, alias, condition)
		return cursorTruePredicate
	}
	return fmt.Sprintf(`EXISTS (
		SELECT 1
		FROM %[1]s %[2]s
		WHERE %[2]s.work_content_id = %[4]s.content_id
		  AND %[3]s
	)`, editions, alias, condition, qb.alias)
}

// countBooksSQL is the FROM clause and the condition of the books that match def, for
// counting them, and their arguments. Reading the editions alone spares looking up
// every book and each of its editions again. It is "" where another shape can start
// from fewer books, or where most books have two editions to read: for all books of
// either format, and for rules other than one that editions decide or one that most
// books pass.
func (qb *QueryBuilder) countBooksSQL(def QueryDefinition) (books, where string, args []any, err error) {
	qb.books.takeRule = true
	where, args, err = qb.Build(def)
	if err != nil {
		return "", "", nil, err
	}
	switch {
	case where == "":
		where = cursorTruePredicate
	case where == "("+cursorTruePredicate+")":
		// The rule that was taken is the only one, and not negated.
	case !def.asksForUnread():
		return "", "", nil, nil
	}
	from := qb.books.taken
	if from == "" {
		if qb.books.format == "" {
			return "", "", nil, nil
		}
		from = "SELECT le.work_content_id FROM " + qb.listedEditions() + " le WHERE TRUE" + qb.inScopeFormat("le.format")
	}
	return "FROM (SELECT DISTINCT counted.work_content_id AS content_id FROM (" + from + ") counted) mi", where, args, nil
}

// asksForUnread reports whether the one rule of the definition is that the profile
// has not finished, or not started, an item.
func (q QueryDefinition) asksForUnread() bool {
	if len(q.Groups) != 1 || len(q.Groups[0].Rules) != 1 {
		return false
	}
	rule := q.Groups[0].Rules[0]
	return (rule.Field == "watched" || rule.Field == "in_progress") && rule.Value == false
}

// bookTypeClause is the type rule for the values that name books. audiobook and
// ebook mean a book with an edition in that format, and an audiobook or ebook
// without a book; book means either format. The media scope does not narrow it, so
// that a book in the scope audiobook can also have an ebook. ok is false where the
// rule compares the stored type.
func (qb *QueryBuilder) bookTypeClause(rule QueryRule) (clause string, ok bool) {
	format, isFormat := bookTypeOf(rule.Value)
	switch {
	case isFormat && format == bookItemType:
		clause = fmt.Sprintf("%s.type IN ('%s', '%s', '%s')", qb.alias, bookItemType, librarykind.FormatAudiobook, librarykind.FormatEbook)
	case isFormat && qb.books != nil:
		clause = qb.ofListedEdition("le.format = '" + format + "'")
	default:
		return "", false
	}
	if rule.Op == "is_not" {
		clause = "NOT (" + clause + ")"
	}
	return clause, true
}

// bookRuntimeClause is the runtime rule for a book, which has the length of each
// of its listed editions. One without a known length, as every ebook is, matches
// no bound.
func (qb *QueryBuilder) bookRuntimeClause(rule QueryRule) (string, error) {
	shortest, longest, err := runtimeRange(rule)
	if err != nil {
		return "", err
	}
	// Whole minutes, compared with the bare column, let the planner judge from its
	// statistics how many editions match.
	qb.args = append(qb.args, shortest, longest)
	clause := fmt.Sprintf("le.runtime BETWEEN $%d::int AND $%d::int", qb.argIdx, qb.argIdx+1)
	qb.argIdx += 2
	return qb.ofListedEdition(clause + qb.inScopeFormat("le.format")), nil
}

// runtimeRange returns the whole minutes that a runtime rule matches, from the
// shortest to the longest. A runtime of 0 is not known, and matches no rule.
func runtimeRange(rule QueryRule) (shortest, longest int32, err error) {
	from, to := 1.0, float64(math.MaxInt32)
	if bound, ok := catalogFloat(rule.Value); ok {
		switch rule.Op {
		case "gt":
			from = math.Floor(bound) + 1
		case "gte":
			from = math.Ceil(bound)
		case "lt":
			to = math.Ceil(bound) - 1
		case "lte":
			to = math.Floor(bound)
		default:
			return 0, 0, fmt.Errorf("unsupported operator %q for %s", rule.Op, rule.Field)
		}
	} else if bounds, ok := catalogFloatRange(rule.Value); ok && rule.Op == "between" {
		from, to = math.Ceil(bounds[0]), math.Floor(bounds[1])
	} else {
		return 0, 0, fmt.Errorf("%s %s requires a number or a [min, max] pair of numbers", rule.Field, rule.Op)
	}
	whole := func(minutes, least float64) int32 {
		if minutes > least {
			return int32(min(minutes, math.MaxInt32))
		}
		return int32(least)
	}
	return whole(from, 1), whole(to, 0), nil
}

// longFilm is a runtime in minutes that next to no film or episode reaches.
const longFilm = 240

// longRuntime returns the shortest runtime that def asks of every item, when it is
// one that few films have, and else 0.
func (q QueryDefinition) longRuntime() int32 {
	all := func(match string, terms int) bool { return match != "any" || terms == 1 }
	if !all(q.Match, len(q.Groups)) {
		return 0
	}
	for _, group := range q.Groups {
		if !all(group.Match, len(group.Rules)) {
			continue
		}
		for _, rule := range group.Rules {
			if shortest, _, err := runtimeRange(rule); rule.Field == querySortRuntime && err == nil && shortest >= longFilm {
				return shortest
			}
		}
	}
	return 0
}

// fromLongRuntimes is the FROM clause from of a page of items that are no books, all
// of them with a longRuntime of at least shortest. The planner knows how many items
// of all kinds have such a runtime. Most are audiobooks, so it expects to meet
// matches soon and would walk every title in order. Here it finds the runtimes first.
func fromLongRuntimes(from string, shortest int32) string {
	rest, plain := strings.CutPrefix(from, "FROM "+mediaItemsBaseRelation)
	if shortest == 0 || !plain {
		return from
	}
	return fmt.Sprintf("FROM (SELECT * FROM media_items WHERE runtime >= %d OFFSET 0) mi%s", shortest, rest)
}

// bookRuntimeJoin gives each book the length of its longest listed edition, for
// the runtime sort.
func (qb *QueryBuilder) bookRuntimeJoin() string {
	return fmt.Sprintf(`LEFT JOIN (
			SELECT le.work_content_id AS content_id, MAX(le.runtime) AS runtime
			FROM %s le
			WHERE TRUE%s
			GROUP BY le.work_content_id
		) sort_book_runtime ON sort_book_runtime.content_id = %s.content_id`, qb.listedEditions(), qb.inScopeFormat("le.format"), qb.alias)
}

// bookLengthJoin gives each book the length in minutes of its longest listed
// audiobook, over the files that the viewer may have.
func (qb *QueryBuilder) bookLengthJoin() string {
	return fmt.Sprintf(`LEFT JOIN (
			SELECT recording.content_id, GREATEST(ROUND(MAX(recording.seconds) / 60.0), 1) AS minutes
			FROM (
				SELECT mf.work_content_id AS content_id, SUM(mf.duration) AS seconds
				FROM %s mf
				JOIN media_folders pf ON pf.id = mf.media_folder_id AND pf.enabled
				WHERE mf.duration > 0 AND mf.edition_format = 'audiobook'%s
				GROUP BY mf.work_content_id, mf.content_id
			) recording
			GROUP BY recording.content_id
		) book_length ON book_length.content_id = %s.content_id`, qb.listedFiles(), qb.inScopeFormat("mf.edition_format"), qb.alias)
}

// fileClause matches an item with a present file for which every one of
// conditions on the alias mf holds, and a book through its listed files.
func (qb *QueryBuilder) fileClause(conditions ...string) string {
	if qb.books != nil {
		return qb.bookWith(qb.listedFiles(), "mf", strings.Join(conditions, "\n\t\t  AND ")+qb.inScopeFormat("mf.edition_format"))
	}
	where := strings.Join(append([]string{"mf.missing_since IS NULL"}, conditions...), "\n\t\t  AND ")
	return fmt.Sprintf(`EXISTS (
		SELECT 1
		FROM media_files mf
		WHERE %s
		  AND %s
	)`, qb.mediaFileJoinCondition("mf"), where)
}

// finishedEditionsSQL selects a row for each time the profile finished an
// audiobook or ebook: every visible finished play, a finished progress row, and
// reading past the finished threshold. The profile's movies and episodes are
// among them; no caller finds a book for those. base is the user's placeholder,
// followed by the profile's.
func finishedEditionsSQL(base int) string {
	return fmt.Sprintf(`SELECT uwh.media_item_id AS edition_id, uwh.watched_at AS read_at, TRUE AS in_history
			FROM user_watch_history uwh
			WHERE uwh.user_id = $%[1]d
			  AND uwh.profile_id = $%[2]d
			  AND uwh.completed = TRUE
			  AND %[3]s
			UNION ALL
			SELECT uwp.media_item_id, uwp.updated_at, FALSE
			FROM user_watch_progress uwp
			WHERE uwp.user_id = $%[1]d
			  AND uwp.profile_id = $%[2]d
			  AND uwp.completed = TRUE
			  AND %[4]s
			UNION ALL
			SELECT erp.content_id, erp.updated_at, FALSE
			FROM ebook_reader_progress erp
			WHERE erp.user_id = $%[1]d
			  AND erp.profile_id = $%[2]d
			  AND erp.progress >= %[6]s
			  AND %[5]s`,
		base, base+1, HistoryCountsAsWatchedSQL("uwh"), notHiddenProgressSQL("uwp", "media_item_id"),
		notHiddenProgressSQL("erp", "content_id"), EbookFinishedProgressThresholdSQL)
}

// startedEditionsSQL selects the audiobooks and ebooks the profile is part way
// through, and how far. Like finishedEditionsSQL it does not leave out videos.
func startedEditionsSQL(base int) string {
	return fmt.Sprintf(`SELECT uwp.media_item_id AS edition_id, uwp.updated_at AS read_at,
				uwp.position_seconds::double precision / NULLIF(uwp.duration_seconds, 0) AS progress_ratio
			FROM user_watch_progress uwp
			WHERE uwp.user_id = $%[1]d
			  AND uwp.profile_id = $%[2]d
			  AND uwp.position_seconds > 0
			  AND %[3]s
			UNION ALL
			SELECT erp.content_id, erp.updated_at, erp.progress::double precision
			FROM ebook_reader_progress erp
			WHERE erp.user_id = $%[1]d
			  AND erp.profile_id = $%[2]d
			  AND erp.progress > 0
			  AND erp.progress < %[5]s
			  AND %[4]s`,
		base, base+1, notHiddenProgressSQL("uwp", "media_item_id"), notHiddenProgressSQL("erp", "content_id"),
		EbookFinishedProgressThresholdSQL)
}

// notHiddenProgressSQL keeps the progress rows of alias that the profile has
// not since removed from its history or marked unwatched. itemColumn names the
// item.
func notHiddenProgressSQL(alias, itemColumn string) string {
	return fmt.Sprintf(`NOT EXISTS (
				SELECT 1
				FROM user_history_hidden_items hhi
				WHERE hhi.user_id = %[1]s.user_id
				  AND hhi.profile_id = %[1]s.profile_id
				  AND hhi.media_item_id = %[1]s.%[2]s
				  AND %[1]s.updated_at <= hhi.hidden_before
			  )`, alias, itemColumn)
}

// readBooksSQL is the FROM clause of what editionReads finds, joined to editions
// ve, one of the relations above, and so to their books.
func readBooksSQL(editionReads, editions string) string {
	return fmt.Sprintf(`FROM (
			%s
		) read JOIN %s ve ON ve.edition_content_id = read.edition_id`, editionReads, editions)
}

// readBookClause matches the books among editions of what editionReads finds. That
// is what one profile read, a set small enough to look a book up in.
func (qb *QueryBuilder) readBookClause(editionReads func(base int) string, editions string, value bool) string {
	qb.args = append(qb.args, qb.userID, qb.profileID)
	base := qb.argIdx
	qb.argIdx += 2
	operator := "IN"
	if !value {
		operator = "NOT IN" // no ID in the set is NULL
	}
	return fmt.Sprintf("%s.content_id %s (SELECT ve.work_content_id %s)", qb.alias, operator, readBooksSQL(editionReads(base), editions))
}

// completedBookClause is the watched rule for a book: finished in any edition,
// also a hidden one. As userStateCompletedClause does for a movie, the finished
// books are found from what the profile read, and so are the others when all are
// counted. A page of the others, and a rule under OR, look at each book.
func (qb *QueryBuilder) completedBookClause(value bool) string {
	if value && !qb.perRowCompletion {
		return qb.readBookClause(finishedEditionsSQL, allEditions, true)
	}
	qb.args = append(qb.args, qb.userID, qb.profileID)
	base := qb.argIdx
	qb.argIdx += 2
	if !value && qb.books.counted && !qb.perRowCompletion {
		return fmt.Sprintf("NOT EXISTS (SELECT 1 %s WHERE ve.work_content_id = %s.content_id)", readBooksSQL(finishedEditionsSQL(base), allEditions), qb.alias)
	}
	clause := fmt.Sprintf(`EXISTS (
		SELECT 1
		FROM %s ve
		WHERE ve.work_content_id = %s.content_id
		  AND (%s OR %s)
	)`, allEditions, qb.alias,
		qb.videoLeafCompletionSQL("ve.edition_content_id", base), qb.ebookLeafCompletionSQL("ve.edition_content_id", base))
	if !value {
		return "NOT " + clause
	}
	return clause
}

// bookProgressJoin gives each book the profile is part way through how far it
// is into the edition it used last, for the progress sort.
func (qb *QueryBuilder) bookProgressJoin() string {
	return fmt.Sprintf(`LEFT JOIN (
			SELECT DISTINCT ON (ve.work_content_id) ve.work_content_id AS content_id, read.progress_ratio
			%s
			WHERE read.progress_ratio IS NOT NULL
			ORDER BY ve.work_content_id, read.read_at DESC
		) sort_book_progress ON sort_book_progress.content_id = %s.content_id`,
		readBooksSQL(startedEditionsSQL(qb.argIdx), qb.visibleEditions()), qb.alias)
}

// bookDateViewedJoin dates each book by when the profile last finished one of
// its editions, for the date_viewed sort.
func (qb *QueryBuilder) bookDateViewedJoin() string {
	return fmt.Sprintf(`LEFT JOIN (
			SELECT ve.work_content_id AS content_id, MAX(read.read_at) AS viewed_at
			%s
			GROUP BY ve.work_content_id
		) sort_book_viewed ON sort_book_viewed.content_id = %s.content_id`,
		readBooksSQL(finishedEditionsSQL(qb.argIdx), allEditions), qb.alias)
}

// bookPlaysJoin counts the plays of each book for the plays sort: the sum of its
// editions', each counted as playsSortPlan counts a title's. A book heard once
// and read once has two.
func (qb *QueryBuilder) bookPlaysJoin() string {
	return fmt.Sprintf(`LEFT JOIN (
			SELECT per_edition.content_id, SUM(per_edition.plays)::bigint AS play_count
			FROM (
				SELECT ve.work_content_id AS content_id, GREATEST(COUNT(*) FILTER (WHERE read.in_history), 1) AS plays
				%s
				GROUP BY ve.work_content_id, read.edition_id
			) per_edition
			GROUP BY per_edition.content_id
		) sort_book_plays ON sort_book_plays.content_id = %s.content_id`,
		readBooksSQL(finishedEditionsSQL(qb.argIdx), allEditions), qb.alias)
}

// bookSeriesSQL is the relation of the series of books, one row for each item
// that has one: those of works, and those of the editions without a work.
// mediaScope may name the format of the latter.
func bookSeriesSQL(mediaScope string, withWorks bool) string {
	var tables []string
	if withWorks {
		tables = append(tables, "book_series")
	}
	if mediaScope != librarykind.FormatEbook {
		tables = append(tables, "audiobook_series")
	}
	if mediaScope == librarykind.FormatEbook || withWorks && mediaScope != librarykind.FormatAudiobook {
		tables = append(tables, "ebook_series")
	}
	if len(tables) == 1 {
		return tables[0]
	}
	for i, table := range tables {
		tables[i] = "SELECT content_id, series_name, series_index FROM " + table
	}
	return "(" + strings.Join(tables, " UNION ALL ") + ")"
}

// readsEditions reports whether a rule or the sort of the definition reads what
// a book does not have itself, but its editions do, or its series, which books
// and editions keep in tables of their own.
func (q QueryDefinition) readsEditions() bool {
	switch NormalizeQuerySort(q.Sort).Field {
	case querySortRuntime, querySortBitrate, querySortResolution, querySortProgress, querySortDateViewed, querySortPlays, "series":
		return true
	}
	return slices.ContainsFunc(q.Groups, func(group QueryGroup) bool {
		return slices.ContainsFunc(group.Rules, func(rule QueryRule) bool {
			switch rule.Field {
			case "type":
				_, named := bookTypeOf(rule.Value)
				return named
			case querySortRuntime, "resolution", "hdr", "dolby_vision", "bitrate", "audio_language", "subtitle_language",
				"watched", "in_progress", "last_watched", "series":
				return true
			default:
				return false
			}
		})
	})
}

package catalog

import (
	"fmt"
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
// for the fragments that name them. Both have the columns of editionsSQL.
const (
	// visibleEditions are the editions the viewer may see. What a profile read or
	// heard counts for the book from any of them.
	visibleEditions = "visible_editions"
	// listedEditions are the ones the query lists their books for: visible, in
	// one of the query's libraries, and in the format its media scope names. The
	// rules on files, length and type read them.
	listedEditions = "listed_editions"
)

// bookEditions is how a QueryBuilder looks through books to their editions.
type bookEditions struct {
	// visible and listed are the filters behind the two relations.
	visible, listed         AccessFilter
	usesVisible, usesListed bool
	// counted says that the query reads every book, to count them.
	counted bool
}

// WithBooks says that every row of the query is a book. visible is the viewer's
// access and listed the filter that the query lists books with.
func (qb *QueryBuilder) WithBooks(visible, listed AccessFilter) *QueryBuilder {
	qb.books = &bookEditions{visible: visible, listed: listed}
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
			definitions = append(definitions, name+" AS NOT MATERIALIZED (\n\t"+editionsSQL(filter, &args, &argIdx)+"\n)")
		}
		if qb.books.usesVisible || qb.requireUserHistoryCTE {
			define(visibleEditions, qb.books.visible)
		}
		if qb.books.usesListed {
			define(listedEditions, qb.books.listed)
		}
	}
	switch {
	case !qb.requireUserHistoryCTE:
	case qb.books != nil:
		definitions = append(definitions, fmt.Sprintf(`user_last_watched AS (
	SELECT ve.work_content_id AS media_item_id, MAX(read.read_at) AS last_watched
	%s
	GROUP BY ve.work_content_id
)`, qb.readBooksSQL(finishedEditionsSQL(1))))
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

// editionConditions is what the filter demands of the edition be of a book,
// whose own row is edition. listed is ItemRead.Listed.
func editionConditions(filter AccessFilter, listed bool, args *[]any, argIdx *int) string {
	const editionID = "be.edition_content_id"
	binds := accessBinds{filter: filter, args: args, argIdx: argIdx}
	conditions := binds.libraryConditions("edition", editionID, ItemRead{Listed: listed}, everyRow)
	conditions = append(conditions, binds.limitConditions("edition", editionID, everyRow)...)
	return strings.Join(conditions, " AND ")
}

// ofListedEdition matches a book with a listed edition le for which condition
// holds. joins may bring in more of the edition.
func (qb *QueryBuilder) ofListedEdition(joins, condition string) string {
	return fmt.Sprintf(`EXISTS (
		SELECT 1
		FROM %s le%s
		WHERE le.work_content_id = %s.content_id
		  AND %s
	)`, qb.listedEditions(), joins, qb.alias, condition)
}

// bookTypeClause is the type rule for the values that name books. audiobook and
// ebook mean a book with an edition in that format, and an audiobook or ebook
// without a book; book means either format. ok is false where the rule compares
// the stored type.
func (qb *QueryBuilder) bookTypeClause(rule QueryRule) (clause string, ok bool) {
	format, isFormat := bookTypeOf(rule.Value)
	switch {
	case isFormat && format == bookItemType:
		clause = fmt.Sprintf("%s.type IN ('%s', '%s', '%s')", qb.alias, bookItemType, librarykind.FormatAudiobook, librarykind.FormatEbook)
	case isFormat && qb.books != nil:
		clause = qb.ofListedEdition("", "le.format = '"+format+"'")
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
	clause, err := qb.buildNumericRuleClause("NULLIF(le.runtime, 0)", rule)
	if err != nil {
		return "", err
	}
	return qb.ofListedEdition("", clause), nil
}

// bookRuntimeJoin gives each book the length of its longest listed edition, for
// the runtime sort.
func (qb *QueryBuilder) bookRuntimeJoin() string {
	return fmt.Sprintf(`LEFT JOIN (
			SELECT le.work_content_id AS content_id, MAX(le.runtime) AS runtime
			FROM %s le
			GROUP BY le.work_content_id
		) sort_book_runtime ON sort_book_runtime.content_id = %s.content_id`, qb.listedEditions(), qb.alias)
}

// fileClause matches an item with a present file for which every one of
// conditions on the alias mf holds, and a book through its listed editions.
func (qb *QueryBuilder) fileClause(conditions ...string) string {
	where := strings.Join(append([]string{"mf.missing_since IS NULL"}, conditions...), "\n\t\t  AND ")
	if qb.books != nil {
		return qb.ofListedEdition(" JOIN media_files mf ON mf.content_id = le.edition_content_id", where)
	}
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

// readBooksSQL is the FROM clause of what editionReads finds, joined to the
// editions ve that the viewer may see, and so to their books.
func (qb *QueryBuilder) readBooksSQL(editionReads string) string {
	return fmt.Sprintf(`FROM (
			%s
		) read JOIN %s ve ON ve.edition_content_id = read.edition_id`, editionReads, qb.visibleEditions())
}

// readBookClause matches the books of what editionReads finds. That is what one
// profile read, a set small enough to look a book up in.
func (qb *QueryBuilder) readBookClause(editionReads func(base int) string, value bool) string {
	qb.args = append(qb.args, qb.userID, qb.profileID)
	base := qb.argIdx
	qb.argIdx += 2
	operator := "IN"
	if !value {
		operator = "NOT IN" // no ID in the set is NULL
	}
	return fmt.Sprintf("%s.content_id %s (SELECT ve.work_content_id %s)", qb.alias, operator, qb.readBooksSQL(editionReads(base)))
}

// completedBookClause is the watched rule for a book: finished in any edition
// the viewer may see. As userStateCompletedClause does for a movie, the finished
// books are found from what the profile read, and so are the others when all are
// counted. A page of the others, and a rule under OR, look at each book.
func (qb *QueryBuilder) completedBookClause(value bool) string {
	if value && !qb.perRowCompletion {
		return qb.readBookClause(finishedEditionsSQL, true)
	}
	qb.args = append(qb.args, qb.userID, qb.profileID)
	base := qb.argIdx
	qb.argIdx += 2
	if !value && qb.books.counted && !qb.perRowCompletion {
		return fmt.Sprintf("NOT EXISTS (SELECT 1 %s WHERE ve.work_content_id = %s.content_id)", qb.readBooksSQL(finishedEditionsSQL(base)), qb.alias)
	}
	clause := fmt.Sprintf(`EXISTS (
		SELECT 1
		FROM %s ve
		WHERE ve.work_content_id = %s.content_id
		  AND (%s OR %s)
	)`, qb.visibleEditions(), qb.alias,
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
		qb.readBooksSQL(startedEditionsSQL(qb.argIdx)), qb.alias)
}

// bookDateViewedJoin dates each book by when the profile last finished one of
// its editions, for the date_viewed sort.
func (qb *QueryBuilder) bookDateViewedJoin() string {
	return fmt.Sprintf(`LEFT JOIN (
			SELECT ve.work_content_id AS content_id, MAX(read.read_at) AS viewed_at
			%s
			GROUP BY ve.work_content_id
		) sort_book_viewed ON sort_book_viewed.content_id = %s.content_id`,
		qb.readBooksSQL(finishedEditionsSQL(qb.argIdx)), qb.alias)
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
		qb.readBooksSQL(finishedEditionsSQL(qb.argIdx)), qb.alias)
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

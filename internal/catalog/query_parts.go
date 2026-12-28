package catalog

import (
	"fmt"
	"slices"
	"strings"
)

// queryPart is the kind of rows that one part of a definition's query reads.
//
// A movie has files, a length and a watched state of its own, and a book has
// them in its editions. One condition that asks for either stands under OR, where
// PostgreSQL cannot use a join for it: counting a large library then takes
// seconds. So a definition whose rules or sort read these is read in parts, each
// for one kind of row and with that kind's own conditions. The part without books
// is the query as it was before there were books.
//
// The parts audiobook and ebook are the ones of that type that have no book.
type queryPart string

const (
	// partEverything is the one part of a definition that needs none.
	partEverything queryPart = ""
	partBooks      queryPart = bookItemType
	// partPlainBooks and partLockedBooks are the books without and with a locked field,
	// in place of partBooks where the text of a book is that of the edition its viewer
	// is shown (shownBooks.plain).
	partPlainBooks  queryPart = "plain_books"
	partLockedBooks queryPart = "locked_books"
	// partNearBooks are partPlainBooks for a page that looks among the first of them, see
	// nearBooks.
	partNearBooks queryPart = "near_books"
	// partOthers is every item but the books and their editions.
	partOthers queryPart = "others"
)

// queryParts returns the parts that def is read in, one for a definition that
// needs none. scope is the media scope, and viewer decides which editions may be
// read. shownText says that the text of books is tested as the viewer is shown it.
func queryParts(def QueryDefinition, scope string, viewer *AccessFilter, shownText bool) []queryPart {
	types := MediaScopeItemTypes(scope)
	if !booksAmong(types, viewer) {
		return []queryPart{partEverything}
	}
	books := []queryPart{partBooks}
	if shownText {
		books = []queryPart{partPlainBooks, partLockedBooks}
	}
	if len(types) > 0 {
		// A scope that names books, whose rows are all books once every edition
		// has one.
		if loose, known := looseEditions.get(); known && !loose {
			return books
		}
	}
	if !def.readsEditions() && !shownText {
		return []queryPart{partEverything}
	}
	if len(types) == 0 {
		return append(books, partOthers)
	}
	parts := books
	for _, itemType := range types {
		if itemType != bookItemType {
			parts = append(parts, queryPart(itemType))
		}
	}
	return parts
}

// booksAmong reports whether books can be among the rows of types that viewer reads.
func booksAmong(types []string, viewer *AccessFilter) bool {
	return viewer != nil && rowsJudgedAmong(types, viewer.withoutAbsentBooks(types)) != everyRow
}

// mayReadBooks is booksAmong for the rows of e in scope.
func (e *QueryExecutor) mayReadBooks(scope string, access AccessFilter) bool {
	return booksAmong(MediaScopeItemTypes(scope), e.editionViewer(scope, access))
}

// isBooks reports whether every row of the part is a book.
func (p queryPart) isBooks() bool {
	return p == partBooks || p.isPlain() || p == partLockedBooks
}

// isPlain reports whether every row of the part is a book without a locked field.
func (p queryPart) isPlain() bool {
	return p == partPlainBooks || p == partNearBooks
}

// types are the item types the part keeps to, given those of the definition's
// media scope.
func (p queryPart) types(scopeTypes []string) []string {
	switch {
	case p == partEverything:
		return scopeTypes
	case p == partOthers:
		return nil
	case p.isBooks():
		return []string{bookItemType}
	default:
		return []string{string(p)}
	}
}

// scope is the media scope whose rules and sorts fit the rows of the part.
func (p queryPart) scope(scope string) string {
	switch {
	case p == partEverything, p == partOthers:
		return scope
	case p.isBooks():
		return ""
	default:
		return string(p)
	}
}

// access returns the read and the filter for the items of the part. A part
// without books leaves out their editions by a condition of its own, since for
// ApplyItemAccess an edition stands for itself where the query returns no books.
func (p queryPart) access(read ItemRead, viewer AccessFilter, scopeTypes []string, conditions *[]string) (ItemRead, AccessFilter) {
	read.Types = p.types(scopeTypes)
	switch {
	case p == partEverything:
	case p.isBooks():
		viewer = viewer.inFormatOf(scopeTypes)
		if p.isPlain() {
			*conditions = append(*conditions, "mi.locked_fields = '{}'")
		} else if p == partLockedBooks {
			*conditions = append(*conditions, "mi.locked_fields <> '{}'")
		}
	case p == partOthers:
		viewer.ExcludedMediaTypes = append(slices.Clone(viewer.ExcludedMediaTypes), bookItemType)
		*conditions = append(*conditions, LinkedEditionExclusionWhere("mi"))
	default:
		// Few editions or none have no book. Found first, they spare a page from
		// passing by all the others to look for them.
		*conditions = append(*conditions, "mi.content_id IN (SELECT loose.content_id FROM media_items loose WHERE loose.type = '"+string(p)+
			"' AND "+LinkedEditionExclusionWhere("loose")+" OFFSET 0)")
		read.OnePerBook = false
	}
	return read, viewer
}

// joinQueryParts makes one plan of the plans of a definition's parts, which
// share no row. Its rows come from the parts, with their sort keys as columns.
func joinQueryParts(parts []previewPagePlan) previewPagePlan {
	if len(parts) == 1 {
		return parts[0]
	}
	first := parts[0]
	plan := previewPagePlan{
		parts: parts, limit: first.limit, offset: first.offset, maxResults: first.maxResults,
		titleKey: first.titleKey, titleOrder: first.titleOrder,
		cursorTerms: slices.Clone(first.cursorTerms),
	}
	if slices.ContainsFunc(parts, func(part previewPagePlan) bool { return part.titleKey != first.titleKey }) {
		plan.titleKey = partTitleKey
	}
	for i := range plan.cursorTerms {
		plan.cursorTerms[i].notNull = !slices.ContainsFunc(parts, func(part previewPagePlan) bool { return !part.cursorTerms[i].notNull })
	}
	plan.orderBy = orderByPartSortKeys(plan.cursorTerms)
	plan.fromClausePaged, plan.args, _ = plan.partsRelation(nil, 0) // no cursor to refuse
	plan.fromClauseCount = plan.fromClausePaged
	plan.whereClause = "WHERE TRUE"
	plan.limitArgIdx = len(plan.args) + 1
	return plan
}

// orderByPartSortKeys is the ORDER BY of terms for a relation that has them as columns,
// which it makes their expressions.
func orderByPartSortKeys(terms []queryCursorTerm) string {
	order := make([]string, len(terms))
	for i := range terms {
		term := &terms[i]
		term.expression = partSortKey("mi", i)
		direction, nulls := cursorSQLAscending, "FIRST"
		if term.descending {
			direction = cursorSQLDescending
		}
		if term.nullsLast {
			nulls = "LAST"
		}
		order[i] = term.expression + " " + direction + " NULLS " + nulls
	}
	return "ORDER BY " + strings.Join(order, ", ")
}

// partTitleKey is the titleKey of a plan whose parts each have their own.
const partTitleKey = "mi.part_title_key"

func partSortKey(alias string, i int) string {
	return fmt.Sprintf("%s.part_sort_key_%d", alias, i)
}

// partsRelation renders the FROM clause of the parts' rows after the cursor,
// with the arguments it binds from $1. With a limit it takes only the first rows
// of each part, among which are the first of all.
func (p previewPagePlan) partsRelation(after *QueryCursor, limit int) (string, []any, error) {
	return p.unionOfParts(func(part previewPagePlan) (string, []any, error) {
		return p.partRows(part, after, limit)
	})
}

// partRows is partsRelation for one part.
func (p previewPagePlan) partRows(part previewPagePlan, after *QueryCursor, limit int) (string, []any, error) {
	seek, args, err := part.seekAfter(after)
	if err != nil {
		return "", nil, err
	}
	columns := "mi.*" + partSortKeyColumns(part.cursorTerms)
	if p.titleKey == partTitleKey {
		columns += ", " + part.titleKey + " AS " + strings.TrimPrefix(partTitleKey, "mi.")
	}
	if limit <= 0 {
		return part.withClause() + "SELECT " + columns + " " + part.fromClausePaged + " " + andWhere(part.whereClause, seek), args, nil
	}
	args = append(args, limit)
	sql := fmt.Sprintf("%sSELECT %s %s %s %s LIMIT $%d", part.withClause(), columns, fromLongRuntimes(part.fromClausePaged, part.longRuntime),
		andWhere(part.whereClause, seek), part.orderBy, len(args))
	if part.near == nil || limit > nearPage {
		return sql, args, nil
	}
	near, nearArgs, further, err := part.near.nearRows(after, limit)
	if err != nil {
		return "", nil, err
	}
	return fmt.Sprintf("WITH near AS MATERIALIZED (%s) SELECT * FROM near WHERE NOT (%s) UNION ALL SELECT * FROM (%s) every WHERE %s",
		near, further, rebindSQLPlaceholders(sql, len(nearArgs)), further), append(nearArgs, args...), nil
}

// nearRows renders the rows of the plan among the next books, and the condition further,
// under which the relation near of those rows lacks some: they are fewer than limit, and
// there are more books.
func (p previewPagePlan) nearRows(after *QueryCursor, limit int) (sql string, args []any, further string, err error) {
	seek, args, err := p.seekAfter(after)
	if err != nil {
		return "", nil, "", err
	}
	args = append(args, limit)
	next := fmt.Sprintf("FROM %s %s %s LIMIT %d", mediaItemsBaseRelation, andWhere("WHERE mi.type = '"+bookItemType+"'", seek), p.orderBy, nearBooks)
	// The sort keys are columns of the next books, so that the page stops when it is full.
	from := strings.Replace(p.fromClausePaged, "FROM "+mediaItemsBaseRelation, "FROM (SELECT mi.*"+partSortKeyColumns(p.cursorTerms)+" "+next+") mi", 1)
	order := orderByPartSortKeys(slices.Clone(p.cursorTerms))
	return fmt.Sprintf("%sSELECT mi.* %s %s %s LIMIT $%d", p.withClause(), from, p.whereClause, order, len(args)), args,
		fmt.Sprintf("(SELECT COUNT(*) FROM near) < $%d AND (SELECT COUNT(*) FROM (SELECT 1 %s) next) = %d", len(args), next, nearBooks), nil
}

func partSortKeyColumns(terms []queryCursorTerm) string {
	columns := ""
	for i, term := range terms {
		columns += ", " + term.expression + " AS " + strings.TrimPrefix(partSortKey("", i), ".")
	}
	return columns
}

// nearBooks is how many books a page with rules on their text looks through before it
// has PostgreSQL find all matches. When about one in a hundred matches, both take the
// same time. The planner cannot make this choice: it takes the matches to be far fewer
// than they are. A page that needs more than nearPage rows finds all at once.
var nearBooks = 3000

const nearPage = 300

// unionOfParts renders "FROM (part UNION ALL part) mi" from the statement that
// render gives for each part, whose arguments it numbers from $1.
func (p previewPagePlan) unionOfParts(render func(previewPagePlan) (string, []any, error)) (string, []any, error) {
	var args []any
	statements := make([]string, len(p.parts))
	for i, part := range p.parts {
		sql, partArgs, err := render(part)
		if err != nil {
			return "", nil, err
		}
		statements[i] = "(" + rebindSQLPlaceholders(sql, len(args)) + ")"
		args = append(args, partArgs...)
	}
	return "FROM (" + strings.Join(statements, " UNION ALL ") + ") mi", args, nil
}

// countPartsSQL is countSQL for a plan of parts.
func (p previewPagePlan) countPartsSQL() (string, []any) {
	from, args, _ := p.unionOfParts(func(part previewPagePlan) (string, []any, error) {
		if part.counted != nil {
			part = *part.counted
		}
		partArgs := append(slices.Clone(part.cteArgs), part.args...)
		return part.withClause() + "SELECT 1 " + part.fromClauseCount + " " + part.whereClause, partArgs, nil
	})
	if p.maxResults > 0 {
		args = append(args, p.maxResults)
		return fmt.Sprintf("SELECT COUNT(*) FROM (SELECT 1 %s LIMIT $%d) sub", from, len(args)), args
	}
	return "SELECT COUNT(*) " + from, args
}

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
	// partOthers is every item but the books and their editions.
	partOthers queryPart = "others"
)

// queryParts returns the parts that def is read in, one for a definition that
// needs none. scope is the media scope, and viewer decides which editions may be
// read.
func queryParts(def QueryDefinition, scope string, viewer *AccessFilter) []queryPart {
	types := MediaScopeItemTypes(scope)
	if viewer == nil || rowsJudgedAmong(types, viewer.withoutAbsentBooks(types)) == everyRow {
		return []queryPart{partEverything}
	}
	if len(types) > 0 {
		// A scope that names books, whose rows are all books once every edition
		// has one.
		if loose, known := looseEditions.get(); known && !loose {
			return []queryPart{partBooks}
		}
	}
	if !def.readsEditions() {
		return []queryPart{partEverything}
	}
	if len(types) == 0 {
		return []queryPart{partBooks, partOthers}
	}
	parts := []queryPart{partBooks}
	for _, itemType := range types {
		if itemType != bookItemType {
			parts = append(parts, queryPart(itemType))
		}
	}
	return parts
}

// types are the item types the part keeps to, given those of the definition's
// media scope.
func (p queryPart) types(scopeTypes []string) []string {
	switch p {
	case partEverything:
		return scopeTypes
	case partOthers:
		return nil
	default:
		return []string{string(p)}
	}
}

// scope is the media scope whose rules and sorts fit the rows of the part.
func (p queryPart) scope(scope string) string {
	switch p {
	case partEverything, partOthers:
		return scope
	case partBooks:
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
	switch p {
	case partEverything:
	case partBooks:
		viewer = viewer.inFormatOf(scopeTypes)
	case partOthers:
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
	order := make([]string, len(plan.cursorTerms))
	for i := range plan.cursorTerms {
		term := &plan.cursorTerms[i]
		term.expression = partSortKey("mi", i)
		term.notNull = !slices.ContainsFunc(parts, func(part previewPagePlan) bool { return !part.cursorTerms[i].notNull })
		direction, nulls := cursorSQLAscending, "FIRST"
		if term.descending {
			direction = cursorSQLDescending
		}
		if term.nullsLast {
			nulls = "LAST"
		}
		order[i] = term.expression + " " + direction + " NULLS " + nulls
	}
	plan.orderBy = "ORDER BY " + strings.Join(order, ", ")
	plan.fromClausePaged, plan.args, _ = plan.partsRelation(nil, 0) // no cursor to refuse
	plan.fromClauseCount = plan.fromClausePaged
	plan.whereClause = "WHERE TRUE"
	plan.limitArgIdx = len(plan.args) + 1
	return plan
}

func partSortKey(alias string, i int) string {
	return fmt.Sprintf("%s.part_sort_key_%d", alias, i)
}

// partsRelation renders the FROM clause of the parts' rows after the cursor,
// with the arguments it binds from $1. With a limit it takes only the first rows
// of each part, among which are the first of all.
func (p previewPagePlan) partsRelation(after *QueryCursor, limit int) (string, []any, error) {
	return p.unionOfParts(func(part previewPagePlan) (string, []any, error) {
		seek, partArgs, err := part.seekAfter(after)
		if err != nil {
			return "", nil, err
		}
		columns := "mi.*"
		for i, term := range part.cursorTerms {
			columns += ", " + term.expression + " AS " + strings.TrimPrefix(partSortKey("", i), ".")
		}
		from := part.fromClausePaged
		if limit > 0 {
			from = fromLongRuntimes(from, part.longRuntime)
		}
		sql := part.withClause() + "SELECT " + columns + " " + from + " " + andWhere(part.whereClause, seek)
		if limit > 0 {
			partArgs = append(partArgs, limit)
			sql += fmt.Sprintf(" %s LIMIT $%d", part.orderBy, len(partArgs))
		}
		return sql, partArgs, nil
	})
}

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

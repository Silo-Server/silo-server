package catalog

import (
	"context"
	"fmt"
)

// A movie or series list sorted by release date, runtime or a rating reads and
// sorts every match for each page: no index holds the whole order, and
// PostgreSQL cannot tell how far along an index a list's matches start. A
// library of old films listed newest first would walk past every newer one.
//
// So a page first looks only at a window, the next few titles of the whole
// server in the sort column's index, which an index bounds in either direction.
// The window includes every title that ties with its last one, so nothing
// outside it can sort before anything inside. When it fills the page, that page
// is the one the full query would return. When it does not, because the matches
// are few, far along or have no value, the full query runs as it always has.

// sortWindowPages is how many pages of titles a window holds. A page fills from
// it when about one title in this many matches.
const sortWindowPages = 8

// sortWindowColumn is a media_items column an index orders within one type.
type sortWindowColumn struct {
	name, sqlType string
	// descending and ascending are the two directions that index gives.
	descending, ascending string
	// moviesOnly marks a column that is the sort key of movies alone.
	moviesOnly bool
}

var sortWindowColumns = map[string]sortWindowColumn{
	// idx_media_items_movie_release_date_desc_content
	querySortReleaseDate: {name: "release_date", sqlType: "date", descending: "DESC NULLS LAST", ascending: "ASC NULLS FIRST", moviesOnly: true},
	// idx_media_items_type_runtime
	querySortRuntime: {name: "runtime", sqlType: "integer", descending: "DESC", ascending: "ASC"},
	// idx_media_items_type_rating_imdb and idx_media_items_type_rating_tmdb
	querySortRatingIMDb: {name: "rating_imdb", sqlType: "double precision", descending: "DESC NULLS LAST", ascending: "ASC NULLS FIRST"},
	querySortRatingTMDb: {name: "rating_tmdb", sqlType: "double precision", descending: "DESC NULLS LAST", ascending: "ASC NULLS FIRST"},
}

// sortWindow is the window of a page of one type of title.
type sortWindow struct {
	column     sortWindowColumn
	itemType   string
	descending bool
	// from is the cursor's value of the column; nil on the first page.
	from *string
	// titles is how many titles the window holds, ties of the last aside.
	titles int
}

// previewSortedPage is PreviewCursorPage, reading only a sort window when that
// fills the page.
func (e *QueryExecutor) previewSortedPage(ctx context.Context, def QueryDefinition, access AccessFilter, limit int, after *QueryCursor, includeTotal bool) (QueryCursorPage, error) {
	if window := e.sortWindowFor(def, limit, after); window != nil {
		windowed := *e
		windowed.sortWindow = window
		page, err := windowed.PreviewCursorPage(ctx, def, access, limit, after, false)
		if err == nil && includeTotal && fillsPage(page, def, after) {
			// The total comes from the snapshot its rows do. Reading this small
			// page again costs less than counting for one that misses.
			page, err = windowed.PreviewCursorPage(ctx, def, access, limit, after, true)
		}
		if err != nil || fillsPage(page, def, after) {
			return page, err
		}
	}
	return e.PreviewCursorPage(ctx, def, access, limit, after, includeTotal)
}

// fillsPage reports whether a page read from a window is all the full query
// would return: it has more after it, or reaches the limit def sets.
func fillsPage(page QueryCursorPage, def QueryDefinition, after *QueryCursor) bool {
	listed := len(page.Items)
	if after != nil {
		listed += after.Consumed
	}
	return page.HasMore || (def.Limit != nil && listed >= *def.Limit)
}

// sortWindowFor returns the window of a page of def after the cursor, or nil
// when the page's order has none.
func (e *QueryExecutor) sortWindowFor(def QueryDefinition, limit int, after *QueryCursor) *sortWindow {
	def = def.Normalize()
	column, ok := sortWindowColumns[def.Sort.Field]
	if !ok || e.GroupByWork || len(e.SourceOrder) > 0 || e.SourceCTE != "" || e.SourceJoin != "" || e.SourceWhere != "" {
		return nil
	}
	if def.MediaScope != playableTypeMovie && (def.MediaScope != playableTypeSeries || column.moviesOnly) {
		return nil
	}
	window := &sortWindow{column: column, itemType: def.MediaScope, descending: def.Sort.Order != querySortAsc, titles: sortWindowPages * (limit + 1)}
	if after != nil {
		// Past the last title with a value there is nothing to bound.
		if len(after.Keys) == 0 || after.Keys[0].Value == nil {
			return nil
		}
		window.from = after.Keys[0].Value
	}
	return window
}

// condition limits the rows of alias mi to the window, numbering its parameters
// from argIdx. It holds for no row when fewer titles than the window's are left.
func (w *sortWindow) condition(argIdx int) (string, []any) {
	near, far, order := ">=", "<=", w.column.ascending
	if w.descending {
		near, far, order = "<=", ">=", w.column.descending
	}
	column := "win." + w.column.name
	// Written out, the type lets a generic plan use the movies-only index too.
	next := fmt.Sprintf("FROM media_items win WHERE win.type = '%s' AND %s", w.itemType, column)
	args := []any{w.titles - 1}
	// The first page starts at the first value. Without that bound PostgreSQL
	// expects a third of the table in the window and reads it in parallel.
	rest := "IS NOT NULL"
	start := fmt.Sprintf("(SELECT %s %s %s ORDER BY %s %s LIMIT 1)", column, next, rest, column, order)
	if w.from != nil {
		args = append(args, *w.from)
		start = fmt.Sprintf("$%d::%s", argIdx+1, w.column.sqlType)
		rest = near + " " + start
	}
	end := fmt.Sprintf("(SELECT %s %s %s ORDER BY %s %s OFFSET $%d LIMIT 1)", column, next, rest, column, order, argIdx)
	return fmt.Sprintf("mi.%[1]s %[2]s %[3]s AND mi.%[1]s %[4]s %[5]s", w.column.name, near, start, far, end), args
}

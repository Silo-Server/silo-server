package catalog

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// A list sorted by release date, runtime or a rating reads and sorts every
// match for each page: no index holds the whole order, and PostgreSQL cannot
// tell how far along an index a list's matches start. A library of old films
// listed newest first would walk past every newer one.
//
// So a page first looks only at a window: the titles whose sort value lies
// between the cursor's and that of a title a few pages further along. Every
// title outside sorts after every title inside, so when the window fills the
// page, that page is the one the full query would return. When it does not,
// because the matches are few, far along or have no value, the full query runs
// as it always has.
//
// Only where the window ends depends on a type of title or a library's kind. A
// window holds titles of every type with a value in it, so a show in a movie
// library keeps its place, and a wrong guess costs time and not titles.

const (
	// sortWindowPages is how many pages of titles a window holds. A page fills
	// from it when about one title in this many matches.
	sortWindowPages = 8
	// sortWindowMinTitles is the library size up to which the full query is
	// quick enough to go without a window.
	sortWindowMinTitles = 1000
)

// sortWindowColumn is a media_items column that an index orders within a type.
type sortWindowColumn struct {
	name, sqlType string
	// least and greatest bound every value of the column. PostgreSQL expects
	// a third of the table behind a single bound and reads it in parallel.
	least, greatest string
	// descending and ascending are the two directions the index gives.
	descending, ascending string
}

var sortWindowColumns = map[string]sortWindowColumn{
	// idx_media_items_movie_release_date_desc_content
	querySortReleaseDate: {name: "release_date", sqlType: "date", least: "-infinity", greatest: "infinity", descending: "DESC NULLS LAST", ascending: "ASC NULLS FIRST"},
	// idx_media_items_type_runtime
	querySortRuntime: {name: "runtime", sqlType: "integer", least: "-2147483648", greatest: "2147483647", descending: "DESC", ascending: "ASC"},
	// idx_media_items_type_rating_imdb and idx_media_items_type_rating_tmdb
	querySortRatingIMDb: {name: "rating_imdb", sqlType: "double precision", least: "-infinity", greatest: "NaN", descending: "DESC NULLS LAST", ascending: "ASC NULLS FIRST"},
	querySortRatingTMDb: {name: "rating_tmdb", sqlType: "double precision", least: "-infinity", greatest: "NaN", descending: "DESC NULLS LAST", ascending: "ASC NULLS FIRST"},
}

// undatedSortSQL is what ReleaseDateSortSQL gives a title without a release
// date. idx_media_items_undated_first_air_date holds it.
const undatedSortSQL = "NULLIF(BTRIM(%s.first_air_date), '')"

// sortWindow is the window of one page.
type sortWindow struct {
	column     sortWindowColumn
	descending bool
	// itemType is the type whose titles the window counts. Empty takes it from
	// the kind of libraryIDs, and there is no window when their kinds differ.
	itemType   string
	libraryIDs []int
	// from is the cursor's value of the column; nil on the first page.
	from *string
	// titles is how many titles the window counts, ties of the last aside.
	titles int
}

// previewSortedPage is PreviewCursorPage, reading only a sort window when that
// fills the page.
func (e *QueryExecutor) previewSortedPage(ctx context.Context, def QueryDefinition, access AccessFilter, limit int, after *QueryCursor, includeTotal bool) (QueryCursorPage, error) {
	window := e.sortWindowFor(def, access, limit, after)
	if window != nil {
		// Reading only the listed titles is already quick, and a window that
		// misses would list them twice.
		reader, err := e.listingMatches(ctx, def, access, limit+1, 0)
		if err != nil {
			return QueryCursorPage{}, err
		}
		if reader.listedTitles {
			window = nil
		}
	}
	if window != nil {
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
// when the page has none.
func (e *QueryExecutor) sortWindowFor(def QueryDefinition, access AccessFilter, limit int, after *QueryCursor) *sortWindow {
	def = def.Normalize()
	column, ok := sortWindowColumns[def.Sort.Field]
	if !ok || e.GroupByWork || len(e.SourceOrder) > 0 || e.SourceCTE != "" || e.SourceJoin != "" || e.SourceWhere != "" {
		return nil
	}
	window := &sortWindow{column: column, itemType: def.MediaScope, descending: def.Sort.Order != querySortAsc, titles: sortWindowPages * (limit + 1)}
	window.libraryIDs, _ = access.LibraryScope(def.LibraryIDs)
	switch def.MediaScope {
	case playableTypeMovie:
	case playableTypeSeries:
		if def.Sort.Field == querySortReleaseDate {
			return nil
		}
	case "":
		if len(window.libraryIDs) == 0 {
			return nil
		}
	default:
		return nil
	}
	if after != nil {
		// Past the last title with a value there is nothing to bound.
		if len(after.Keys) == 0 || after.Keys[0].Value == nil {
			return nil
		}
		window.from = after.Keys[0].Value
	}
	switch def.Sort.Field {
	case querySortReleaseDate:
		// first_air_date is free text, so a cursor can hold any.
		if window.from != nil {
			if _, err := time.Parse(time.DateOnly, *window.from); err != nil {
				return nil
			}
		}
	case querySortRuntime:
		// Books have a runtime of 0. A window from there, without a type, would
		// hold every book on the server.
		fromZero := window.from == nil && !window.descending || window.from != nil && *window.from == "0"
		if window.itemType == "" && fromZero {
			return nil
		}
	}
	return window
}

// condition limits the rows of alias mi to the window, numbering its parameters
// from argIdx. It holds for no row when the window has no end: fewer titles than
// it counts are left, or the libraries are small or not of one kind.
func (w *sortWindow) condition(argIdx int) (string, []any) {
	near, far, order, first := ">=", "<=", w.column.ascending, w.column.least
	if w.descending {
		near, far, order, first = "<=", ">=", w.column.descending, w.column.greatest
	}
	args := []any{w.titles - 1}
	bind := func(value any) string {
		args = append(args, value)
		return fmt.Sprintf("$%d", argIdx+len(args)-1)
	}
	from := fmt.Sprintf("'%s'", first)
	if w.from != nil {
		from = bind(*w.from) + "::text"
	}
	start := from + "::" + w.column.sqlType

	column := "win." + w.column.name
	counted := []string{fmt.Sprintf("%s %s %s", column, near, start)}
	if w.itemType != "" {
		counted = append(counted, fmt.Sprintf("win.type = '%s'", w.itemType))
	}
	if len(w.libraryIDs) > 0 {
		libraries := bind(w.libraryIDs) + "::int[]"
		counted = append(counted, fmt.Sprintf("EXISTS (SELECT 1 FROM media_item_libraries WHERE media_folder_id = ANY(%s) OFFSET %d)", libraries, sortWindowMinTitles))
		switch {
		case w.itemType != "":
		case w.column.name == querySortReleaseDate:
			// Written out, the type lets PostgreSQL use the movies-only index.
			counted = append(counted, "win.type = 'movie'", libraryItemTypeSQL(libraries)+" = 'movie'")
		default:
			counted = append(counted, "win.type = "+libraryItemTypeSQL(libraries))
		}
	}
	end := fmt.Sprintf("(SELECT %[1]s FROM media_items win WHERE %[2]s ORDER BY %[1]s %[3]s OFFSET $%[4]d LIMIT 1)",
		column, strings.Join(counted, " AND "), order, argIdx)
	inside := fmt.Sprintf("mi.%[1]s %[2]s %[3]s AND mi.%[1]s %[4]s %[5]s", w.column.name, near, start, far, end)
	if w.column.name != querySortReleaseDate {
		return inside, args
	}

	// Release dates sort as text, which orders them alike. A title without one
	// sorts among them by its first_air_date (ReleaseDateSortSQL).
	undated := fmt.Sprintf(undatedSortSQL, "mi")
	if w.from == nil {
		// Text has no greatest value to start from.
		edge := "min"
		if w.descending {
			edge = "max"
		}
		from = fmt.Sprintf("(SELECT %s(%s) FROM media_items win WHERE win.release_date IS NULL)", edge, fmt.Sprintf(undatedSortSQL, "win"))
	}
	return fmt.Sprintf("((%s) OR (mi.release_date IS NULL AND %s %s %s AND %s %s %s::text))", inside, undated, near, from, undated, far, end), args
}

// libraryItemTypeSQL is the type of title the libraries are for, or NULL when
// they are not all movie or all TV libraries (see librarykind).
func libraryItemTypeSQL(libraries string) string {
	return fmt.Sprintf(`(SELECT CASE WHEN bool_and(lower(btrim(type)) IN ('movie', 'movies')) THEN 'movie'
		WHEN bool_and(lower(btrim(type)) IN ('series', 'tv', 'show', 'tvshows')) THEN 'series' END
		FROM media_folders WHERE id = ANY(%s))`, libraries)
}

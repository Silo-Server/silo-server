package catalog

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/librarykind"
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
// The list of a library names no type, and any library can hold a few titles of
// another one. Its window holds titles of every type, so a show in a movie
// library keeps its place. Movies and shows, or titles with and without a
// release date, are counted apart. The window ends where either count does, so it
// stays small on a server with many more of one than of the other.

const (
	// sortWindowPages is how many pages of titles a window holds. A page fills
	// from it when about one title in this many matches.
	sortWindowPages = 8
	// sortWindowMinTitles is the library size up to which the full query is
	// quick enough to go without a window.
	sortWindowMinTitles = 2000
)

// sortWindowTypes are the types an untyped window counts. No other type sorts
// by runtime or these ratings.
var sortWindowTypes = []string{playableTypeMovie, playableTypeSeries}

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
	// idx_media_items_movie_release_date_desc_content, and
	// idx_media_items_release_date for titles of any type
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
	// itemType is the only type of title listed, or empty.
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
	case playableTypeMovie, "":
	case playableTypeSeries:
		if def.Sort.Field == querySortReleaseDate {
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
		// first_air_date is free text, so a cursor can hold any. PostgreSQL has
		// no year 0.
		if window.from != nil {
			if date, err := time.Parse(time.DateOnly, *window.from); err != nil || date.Year() < 1 {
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
// from argIdx. It holds for no row when the libraries are small, when a list by
// release date has no library for movies, or when fewer titles than the window
// holds are left.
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
	start := "'" + first + "'"
	if w.from != nil {
		start = bind(*w.from) + "::text"
	}
	// end is the value of the last title counted, or NULL when too few are left.
	end := func(counted, value, start, order string) string {
		return fmt.Sprintf("(SELECT %[2]s FROM media_items win WHERE %[1]s AND %[2]s %[3]s %[4]s ORDER BY %[2]s %[5]s OFFSET $%[6]d LIMIT 1)",
			counted, value, near, start, order, argIdx)
	}

	var conditions []string
	if len(w.libraryIDs) > 0 {
		libraries := bind(w.libraryIDs)
		conditions = append(conditions, fmt.Sprintf("EXISTS (SELECT 1 FROM media_item_libraries WHERE media_folder_id = ANY(%s::int[]) OFFSET %d)", libraries, sortWindowMinTitles))
		if w.itemType == "" && w.column.name == querySortReleaseDate {
			// Shows rarely have a release date. On a server with many movies,
			// the movies' dates end the window before it holds a page of shows,
			// so libraries without movies go straight to the full query.
			conditions = append(conditions, fmt.Sprintf("EXISTS (SELECT 1 FROM media_folders WHERE id = ANY(%s::int[]) AND %s)", libraries, librarykind.HoldsMoviesSQL))
		}
	}
	if w.itemType != "" {
		// Written out, the type lets a generic plan use the movies-only index.
		conditions = append(conditions, fmt.Sprintf("mi.type = '%s'", w.itemType))
	}
	typedStart := start + "::" + w.column.sqlType
	if w.column.name == querySortReleaseDate {
		counted := "win.release_date IS NOT NULL"
		if w.itemType != "" {
			counted = fmt.Sprintf("win.type = '%s'", w.itemType)
		}
		datedEnd := end(counted, "win.release_date", typedStart, order)
		// Release dates sort as text, which orders them alike. A title without
		// one sorts among them by its first_air_date (ReleaseDateSortSQL). When
		// too few of those are left, they don't end the window.
		undated := fmt.Sprintf(undatedSortSQL, "mi")
		undatedWin := fmt.Sprintf(undatedSortSQL, "win")
		edge, direction, last := "min", cursorSQLAscending, "zzzz"
		if w.descending {
			edge, direction, last = "max", cursorSQLDescending, ""
		}
		if w.from == nil {
			// Text has no least or greatest value to write out.
			start = fmt.Sprintf("(SELECT %s(%s) FROM media_items win WHERE win.release_date IS NULL)", edge, undatedWin)
		}
		undatedEnd := fmt.Sprintf("COALESCE(%s, '%s')", end("win.release_date IS NULL", undatedWin, start, direction), last)
		conditions = append(conditions, fmt.Sprintf(`((mi.release_date %[1]s %[3]s AND mi.release_date %[2]s %[4]s AND mi.release_date::text %[2]s %[5]s)
			OR (mi.release_date IS NULL AND %[6]s %[1]s %[7]s AND %[6]s %[2]s %[4]s::text AND %[6]s %[2]s %[5]s))`,
			near, far, typedStart, datedEnd, undatedEnd, undated, start))
		return strings.Join(conditions, " AND "), args
	}

	types, nearest := []string{w.itemType}, "LEAST"
	if w.itemType == "" {
		types = sortWindowTypes
	}
	if w.descending {
		nearest = "GREATEST"
	}
	ends := make([]string, len(types))
	for i, itemType := range types {
		ends[i] = end(fmt.Sprintf("win.type = '%s'", itemType), "win."+w.column.name, typedStart, order)
	}
	conditions = append(conditions, fmt.Sprintf("mi.%[1]s %[2]s %[3]s AND mi.%[1]s %[4]s %[5]s(%[6]s)",
		w.column.name, near, typedStart, far, nearest, strings.Join(ends, ", ")))
	return strings.Join(conditions, " AND "), args
}

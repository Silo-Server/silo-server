package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// SortsBooksByEditions reports whether a list sorted by field puts books in the
// order of something their editions have: BookSortValues has the values.
func SortsBooksByEditions(field string) bool {
	return slices.Contains([]string{querySortRuntime, querySortBitrate, querySortProgress, querySortDateViewed, querySortPlays}, field)
}

// BookSortValue is what a list has a book sorted by: At for date_viewed, and else
// Number, which for runtime is in minutes and for progress from 0 to 1.
type BookSortValue struct {
	Number float64
	At     time.Time
}

// BookSortValues returns what a list of libraryIDs, or of all libraries without
// any, in mediaScope has each of the books bookIDs sorted by when it is sorted by
// field. It is read as the sort reads it, from the editions that the viewer may see
// there and from all that the profile finished. Only a length is of the files that the
// viewer may have, as on the book's card: the sort goes by the stored runtime, which
// can be that of a copy elsewhere. A book without a value is left out.
func BookSortValues(ctx context.Context, q rowQuerier, bookIDs []string, field, mediaScope string, libraryIDs []int, viewer AccessFilter) (map[string]BookSortValue, error) {
	scope, none := viewer.LibraryScope(libraryIDs)
	if none {
		return nil, nil
	}
	listed := viewer
	if len(libraryIDs) > 0 {
		listed.AllowedLibraryIDs = scope
	}
	builder := NewQueryBuilder("mi").WithUserScope(viewer.UserID, viewer.ProfileID).WithBooks(viewer, listed, mediaScope)
	builder.books.only = bookIDs
	sort, err := builder.BuildSortPlan(QuerySort{Field: field})
	if err != nil {
		return nil, err
	}
	value := sort.terms[0].expression
	if field == querySortRuntime {
		value, sort.Joins = "book_length.minutes", []string{builder.bookLengthJoin()}
	}
	with := ""
	ctes, args := builder.leadingCTEs()
	if len(ctes) > 0 {
		with = "WITH " + strings.Join(ctes, ", ") + "\n"
	}
	columns := value + "::float8, 'epoch'::timestamptz"
	if field == querySortDateViewed {
		columns = "0::float8, " + value
	}
	query := fmt.Sprintf(`SELECT mi.content_id, %s
		FROM media_items mi %s
		WHERE mi.content_id = ANY($%d::text[]) AND mi.type = '%s' AND %s IS NOT NULL`,
		columns, strings.Join(sort.Joins, " "), len(sort.Args)+1, bookItemType, value)
	args = append(append(args, sort.Args...), bookIDs)
	rows, err := q.Query(ctx, with+rebindSQLPlaceholders(query, len(args)-len(sort.Args)-1), args...)
	if err != nil {
		return nil, fmt.Errorf("reading what books are sorted by: %w", err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct {
		Book string
		BookSortValue
	}])
	if err != nil {
		return nil, fmt.Errorf("reading what books are sorted by: %w", err)
	}
	values := make(map[string]BookSortValue, len(found))
	for _, row := range found {
		values[row.Book] = row.BookSortValue
	}
	return values, nil
}

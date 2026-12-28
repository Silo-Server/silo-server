package catalog

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// SeriesPlace is a book series as a profile stands in it.
type SeriesPlace struct {
	Name string
	// Books are those the viewer may see that have a place in the series, in its
	// order. Several can share one place.
	Books []SeriesPlaceBook
}

// SeriesPlaceBook is one book of a SeriesPlace. A finished book is a started one too.
type SeriesPlaceBook struct {
	ContentID         string
	Position          float64
	Started, Finished bool
}

// longestSeriesGap is how many numbers in a row can be books that a library lacks.
// More of them are another way to number, such as by year.
const longestSeriesGap = 10

// maxSeriesPosition is far beyond any book, and small enough to count from. inSeriesSQL
// holds for a row of series s with a place up to it, which NaN and infinity are not.
const (
	maxSeriesPosition = 1e9
	inSeriesSQL       = "s.series_index BETWEEN -1e9 AND 1e9"
)

// MissingPositions are the whole numbers between the books of the series that no book
// has. How far the series goes on after the last one is not known.
func (p SeriesPlace) MissingPositions() []int {
	missing := []int{}
	for i := 1; i < len(p.Books); i++ {
		before, after := p.Books[i-1].Position, p.Books[i].Position
		// The numbers come from files. Counting does not end where a float64 no longer
		// tells n from n+1, and NaN passes no comparison.
		if !(after-before <= longestSeriesGap+1) || math.Abs(before) > maxSeriesPosition || math.Abs(after) > maxSeriesPosition {
			continue
		}
		for n := int(math.Floor(before)) + 1; float64(n) < after; n++ {
			missing = append(missing, n)
		}
	}
	return missing
}

// SeriesOfBooks returns the name of the series of each book, by content ID, as the
// viewer is shown it. A book with no place in a series is left out.
func (r *AudiobookNextRepository) SeriesOfBooks(ctx context.Context, q NextInSeriesQuery, contentIDs []string) (map[string]string, error) {
	names := make(map[string]string, len(contentIDs))
	if r == nil || r.pool == nil || len(contentIDs) == 0 {
		return names, nil
	}
	reads := q.seriesReads()
	args := append(reads.args, contentIDs)
	// PostgreSQL refuses arguments of no known type, so the unused $1 and $2 are named.
	//nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	rows, err := r.pool.Query(ctx, fmt.Sprintf(`
		SELECT mi.content_id, s.series_name FROM %s
		WHERE mi.content_id = ANY($%d::text[]) AND `+inSeriesSQL+` AND $1::int IS NOT NULL AND $2::text IS NOT NULL
		  AND mi.type = ANY($3) AND %s`, reads.from, len(args), reads.available), args...)
	if err != nil {
		return nil, fmt.Errorf("reading the series of books: %w", err)
	}
	var id, name string
	if _, err := pgx.ForEachRow(rows, []any{&id, &name}, func() error {
		names[id] = name
		return nil
	}); err != nil {
		return nil, fmt.Errorf("reading the series of books: %w", err)
	}
	return names, nil
}

// ListSeriesPlaces returns the named series with their books, in the order of names. A
// series of which the viewer sees no book is left out.
func (r *AudiobookNextRepository) ListSeriesPlaces(ctx context.Context, q NextInSeriesQuery, names []string) ([]SeriesPlace, error) {
	if r == nil || r.pool == nil || len(names) == 0 {
		return nil, nil
	}
	reads := q.seriesReads()
	args := append(reads.args, names)
	//nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	rows, err := r.pool.Query(ctx, fmt.Sprintf(`
		WITH `+usedBooksSQL+`, fs AS (
			SELECT LOWER(name) AS series_key, MIN(name) AS series_name, MIN(place) AS place
			FROM unnest($%d::text[]) WITH ORDINALITY AS wanted(name, place) GROUP BY 1
		)
		SELECT fs.place, fs.series_name, book.content_id, book.series_index::float8, used.content_id IS NOT NULL, used.finished_at IS NOT NULL
		FROM fs
		JOIN LATERAL (
			SELECT mi.content_id, s.series_index, %s AS title
			FROM %s
			  AND `+inSeriesSQL+`
			  AND mi.type = ANY($3)
			  AND (SELECT %s OFFSET 0)
		) book ON true
		LEFT JOIN used ON used.content_id = book.content_id
		ORDER BY fs.place, book.series_index, book.title, book.content_id`, len(args), reads.title, reads.named, reads.available), args...)
	if err != nil {
		return nil, fmt.Errorf("listing the books of series: %w", err)
	}
	var places []SeriesPlace
	var place, last int64
	var name string
	var book SeriesPlaceBook
	if _, err := pgx.ForEachRow(rows, []any{&place, &name, &book.ContentID, &book.Position, &book.Started, &book.Finished}, func() error {
		if place != last {
			places, last = append(places, SeriesPlace{Name: name}), place
		}
		of := &places[len(places)-1]
		of.Books = append(of.Books, book)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("listing the books of series: %w", err)
	}
	return places, nil
}

// ListFinishedBooks returns the books that the profile finished since a time, the last
// one first, at most limit of them, and how many there are.
func (r *AudiobookNextRepository) ListFinishedBooks(ctx context.Context, q NextInSeriesQuery, since time.Time) ([]string, int, error) {
	if r == nil || r.pool == nil || q.UserID <= 0 || q.ProfileID == "" {
		return nil, 0, nil
	}
	types := []string{bookItemType, editionItemTypes[0], editionItemTypes[1]}
	args := []any{q.UserID, q.ProfileID, since, types}
	argIdx := len(args) + 1
	conditions := []string{"mi.type = ANY($4)", MangaChapterExclusionWhere("mi")}
	ApplyItemAccess("mi", ItemRead{Listed: true, OnePerBook: true, ByKey: true, Types: types}, q.Access, &conditions, &args, &argIdx)
	//nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	rows, err := r.pool.Query(ctx, fmt.Sprintf(`
		WITH `+usedBooksSQL+`
		SELECT mi.content_id, COUNT(*) OVER ()
		FROM used JOIN media_items mi ON mi.content_id = used.content_id
		WHERE used.finished_at >= $3 AND %s
		ORDER BY used.finished_at DESC, mi.content_id
		LIMIT %d`, strings.Join(conditions, " AND "), max(q.Limit, 1)), args...)
	if err != nil {
		return nil, 0, fmt.Errorf("listing finished books: %w", err)
	}
	var ids []string
	var id string
	var total int
	if _, err := pgx.ForEachRow(rows, []any{&id, &total}, func() error {
		ids = append(ids, id)
		return nil
	}); err != nil {
		return nil, 0, fmt.Errorf("listing finished books: %w", err)
	}
	return ids, total, nil
}

// ListNewSeries returns up to q.Limit series of the library that the profile can start:
// at least three books in it, with the first one, and none that they started. The
// series that got a book last come first.
func (r *AudiobookNextRepository) ListNewSeries(ctx context.Context, q NextInSeriesQuery, libraryID int) ([]SeriesPlace, error) {
	if r == nil || r.pool == nil {
		return nil, nil
	}
	// What the viewer may see is checked for a few of the series, so some are to spare.
	rows, err := r.pool.Query(ctx, `
		SELECT MIN(s.series_name)
		FROM (`+anyBookSeriesSQL+`) s
		JOIN media_item_libraries mil ON mil.content_id = s.content_id AND mil.media_folder_id = $1
		WHERE NOT EXISTS (SELECT 1 FROM book_editions be WHERE be.edition_content_id = s.content_id)
		GROUP BY LOWER(s.series_name)
		HAVING COUNT(DISTINCT s.series_index) >= 3 AND BOOL_OR(s.series_index = 1)
		ORDER BY MAX(mil.first_seen_at) DESC, LOWER(s.series_name)
		LIMIT $2`, libraryID, 5*max(q.Limit, 1))
	if err != nil {
		return nil, fmt.Errorf("listing series to start: %w", err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("listing series to start: %w", err)
	}
	places, err := r.ListSeriesPlaces(ctx, q, names)
	if err != nil {
		return nil, err
	}
	places = slices.DeleteFunc(places, func(place SeriesPlace) bool {
		return len(place.Books) < 3 || place.Books[0].Position > 1 ||
			slices.ContainsFunc(place.Books, func(book SeriesPlaceBook) bool { return book.Started })
	})
	return places[:min(len(places), max(q.Limit, 1))], nil
}

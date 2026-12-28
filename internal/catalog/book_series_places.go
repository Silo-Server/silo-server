package catalog

import (
	"context"
	"fmt"
	"math"
	"strconv"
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
		if !(math.Ceil(after)-math.Floor(before)-1 <= longestSeriesGap) || math.Abs(before) > maxSeriesPosition || math.Abs(after) > maxSeriesPosition {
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
	rows, err := r.pool.Query(ctx, fmt.Sprintf(`
		WITH `+usedBooksSQL("")+`, fs AS (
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
	type placed struct {
		Place  int64
		Series string
		SeriesPlaceBook
	}
	books, err := pgx.CollectRows(rows, pgx.RowToStructByPos[placed])
	if err != nil {
		return nil, fmt.Errorf("listing the books of series: %w", err)
	}
	var places []SeriesPlace
	var last int64
	for _, book := range books {
		if book.Place != last {
			places, last = append(places, SeriesPlace{Name: book.Series}), book.Place
		}
		of := &places[len(places)-1]
		of.Books = append(of.Books, book.SeriesPlaceBook)
	}
	return places, nil
}

// ListFinishedBooks returns the books that the profile finished since a time, the last
// one first, at most limit of them, and how many there are: in any format, or in that of
// a list about one (AccessFilter.BookFormat).
func (r *AudiobookNextRepository) ListFinishedBooks(ctx context.Context, q NextInSeriesQuery, since time.Time) ([]string, int, error) {
	if r == nil || r.pool == nil || q.UserID <= 0 || q.ProfileID == "" {
		return nil, 0, nil
	}
	args := []any{q.UserID, q.ProfileID, since, seriesItemTypes}
	argIdx := len(args) + 1
	conditions := []string{"mi.type = ANY($4)", MangaChapterExclusionWhere("mi")}
	ApplyItemAccess("mi", ItemRead{Listed: true, OnePerBook: true, ByKey: true, Types: seriesItemTypes}, q.Access, &conditions, &args, &argIdx)
	rows, err := r.pool.Query(ctx, fmt.Sprintf(`
		WITH `+usedBooksSQL(q.Access.BookFormat)+`
		SELECT mi.content_id, COUNT(*) OVER ()
		FROM used JOIN media_items mi ON mi.content_id = used.content_id
		WHERE used.finished_at >= $3 AND %s
		ORDER BY used.finished_at DESC, mi.content_id
		LIMIT %d`, strings.Join(conditions, " AND "), max(q.Limit, 1)), args...)
	if err != nil {
		return nil, 0, fmt.Errorf("listing finished books: %w", err)
	}
	type finished struct {
		ContentID string
		Total     int
	}
	books, err := pgx.CollectRows(rows, pgx.RowToStructByPos[finished])
	if err != nil {
		return nil, 0, fmt.Errorf("listing finished books: %w", err)
	}
	if len(books) == 0 {
		return nil, 0, nil
	}
	ids := make([]string, len(books))
	for i, book := range books {
		ids[i] = book.ContentID
	}
	return ids, books[0].Total, nil
}

const (
	// newSeriesPage is how many of a library's newest books ListNewSeries looks at in
	// one step, and newSeriesPages how many steps it takes at most.
	newSeriesPage  = 300
	newSeriesPages = 5
)

// ListNewSeries returns up to q.Limit series of the library that the profile can start:
// books at three places or more, with the first one, and none that they started. The
// series that got a book last come first. Only series with one of the newest books of
// the library are found, so that the cost does not grow with it. Books that the viewer
// may not see change nothing: they are passed over before the books are counted.
func (r *AudiobookNextRepository) ListNewSeries(ctx context.Context, q NextInSeriesQuery, libraryID int) ([]SeriesPlace, error) {
	if r == nil || r.pool == nil {
		return nil, nil
	}
	var found []SeriesPlace
	seen := map[string]bool{}
	var after *newestBook
	for range newSeriesPages {
		newest, err := r.newestBooks(ctx, q, libraryID, after)
		if err != nil {
			return nil, fmt.Errorf("listing series to start: %w", err)
		}
		var names []string
		for _, book := range newest {
			if book.Series == nil {
				continue
			}
			if key := strings.ToLower(*book.Series); !seen[key] {
				seen[key] = true
				names = append(names, *book.Series)
			}
		}
		places, err := r.ListSeriesPlaces(ctx, q, names)
		if err != nil {
			return nil, err
		}
		for _, place := range places {
			if place.canStart() {
				found = append(found, place)
			}
			if len(found) == max(q.Limit, 1) {
				return found, nil
			}
		}
		if len(newest) < newSeriesPage {
			break
		}
		after = &newest[len(newest)-1]
	}
	return found, nil
}

// newestBook is a book of a library with the name of its series, nil for none.
type newestBook struct {
	ContentID string
	AddedAt   time.Time
	Series    *string
}

// newestBooks returns the newSeriesPage books that the library got before after, or its
// newest, as far as the viewer may open them. It walks the library's index by date.
func (r *AudiobookNextRepository) newestBooks(ctx context.Context, q NextInSeriesQuery, libraryID int, after *newestBook) ([]newestBook, error) {
	reads := q.seriesReads()
	// PostgreSQL refuses arguments of no known type, so the unused $1 and $2 are named.
	args := append(reads.args, libraryID)
	where := "added.media_folder_id = $" + strconv.Itoa(len(args)) + " AND $1::int IS NOT NULL AND $2::text IS NOT NULL"
	if after != nil {
		args = append(args, after.AddedAt, after.ContentID)
		where += fmt.Sprintf(" AND added.first_seen_at <= $%[1]d AND (added.first_seen_at < $%[1]d OR added.content_id > $%[2]d)", len(args)-1, len(args))
	}
	rows, err := r.pool.Query(ctx, fmt.Sprintf(`
		SELECT newest.content_id, newest.first_seen_at,
		       (SELECT s.series_name FROM %s WHERE mi.content_id = newest.content_id AND `+inSeriesSQL+` LIMIT 1)
		FROM (
			SELECT added.content_id, added.first_seen_at
			FROM media_item_libraries added JOIN media_items mi ON mi.content_id = added.content_id
			WHERE %s AND mi.type = ANY($3) AND (SELECT %s OFFSET 0)
			ORDER BY added.first_seen_at DESC, added.content_id
			LIMIT %d
		) newest
		ORDER BY newest.first_seen_at DESC, newest.content_id`, reads.from, where, reads.available, newSeriesPage), args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[newestBook])
}

// canStart reports whether the series has a first book and two later ones, none begun.
func (p SeriesPlace) canStart() bool {
	places := map[float64]bool{}
	for _, book := range p.Books {
		if book.Started {
			return false
		}
		places[book.Position] = true
	}
	return len(places) >= 3 && p.Books[0].Position <= 1
}

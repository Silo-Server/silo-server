package catalog

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// NextInSeriesQuery controls the next-in-series lookup.
type NextInSeriesQuery struct {
	UserID    int
	ProfileID string
	Limit     int
	// Access is what the viewer may see in the libraries of the row. It decides
	// which book is next, so a hidden one does not end its series.
	Access AccessFilter
}

// NextInSeriesResult is one row from the next-in-series query: the next
// unstarted book in a series the profile has finished a book of.
type NextInSeriesResult struct {
	ContentID      string
	SeriesName     string
	SeriesIndex    *float64
	LastFinishedAt time.Time
}

// AudiobookNextRepository queries book series progression for the next_in_series
// section.
type AudiobookNextRepository struct {
	pool *pgxpool.Pool
}

// NewAudiobookNextRepository creates a AudiobookNextRepository.
func NewAudiobookNextRepository(pool *pgxpool.Pool) *AudiobookNextRepository {
	return &AudiobookNextRepository{pool: pool}
}

// ListNextInSeries returns, for each book series the profile has finished at
// least one book of, the lowest-indexed later book the profile has not started
// yet. Series surface in most-recently-finished order. Books already in progress
// are excluded: they belong to the Continue rows, not here.
//
// A book is finished or started through any of its editions. An audiobook or
// ebook without a book counts as one, in the series of its own row.
func (r *AudiobookNextRepository) ListNextInSeries(ctx context.Context, q NextInSeriesQuery) ([]NextInSeriesResult, error) {
	if r == nil || r.pool == nil || q.UserID <= 0 || q.ProfileID == "" {
		return nil, nil
	}

	limit := q.Limit
	if limit <= 0 {
		limit = 20
	}

	types := []string{bookItemType, editionItemTypes[0], editionItemTypes[1]}
	args := []any{q.UserID, q.ProfileID, types}
	argIdx := len(args) + 1
	candidate := []string{
		"NOT EXISTS (SELECT 1 FROM used WHERE used.content_id = mi.content_id)",
		MangaChapterExclusionWhere("mi"),
		`(EXISTS (SELECT 1 FROM media_files mf WHERE mf.content_id = mi.content_id AND mf.missing_since IS NULL)
			OR EXISTS (SELECT 1 FROM book_editions be JOIN media_files mf ON mf.content_id = be.edition_content_id
				WHERE be.work_content_id = mi.content_id AND mf.missing_since IS NULL))`,
	}
	ApplyItemAccess("mi", ItemRead{Listed: true, OnePerBook: true, ByKey: true, Types: types}, q.Access, &candidate, &args, &argIdx)

	// The series are read in order and each looks up its next book by index, until
	// the row is full. OFFSET 0 keeps the checks on a book lookups too: as joins
	// they would read whole tables for each series.
	query := fmt.Sprintf(`
		WITH used AS MATERIALIZED (
			SELECT COALESCE(be.work_content_id, u.content_id) AS content_id, MAX(u.used_at) FILTER (WHERE u.finished) AS finished_at
			FROM (
				SELECT media_item_id AS content_id, updated_at AS used_at, completed AS finished
				FROM user_watch_progress WHERE user_id = $1 AND profile_id = $2
				UNION ALL
				SELECT content_id, updated_at, progress >= %[1]s
				FROM ebook_reader_progress WHERE user_id = $1 AND profile_id = $2 AND progress > 0
			) u
			LEFT JOIN book_editions be ON be.edition_content_id = u.content_id
			GROUP BY 1
		), finished_series AS (
			SELECT LOWER(s.series_name) AS series_key, MIN(s.series_name) AS series_name,
			       MAX(s.series_index) AS max_finished_index, MAX(used.finished_at) AS last_finished_at
			FROM used JOIN (%[2]s) s ON s.content_id = used.content_id
			WHERE used.finished_at IS NOT NULL AND s.series_index IS NOT NULL
			GROUP BY 1
			ORDER BY last_finished_at DESC, series_key
		)
		SELECT next_book.content_id, fs.series_name, next_book.series_index, fs.last_finished_at
		FROM finished_series fs
		JOIN LATERAL (
			SELECT mi.content_id, s.series_index
			FROM (%[2]s) s
			JOIN media_items mi ON mi.content_id = s.content_id
			WHERE LOWER(s.series_name) = fs.series_key
			  AND s.series_index > fs.max_finished_index
			  AND mi.type = ANY($3)
			  AND (SELECT %[3]s OFFSET 0)
			ORDER BY s.series_index, LOWER(mi.sort_title), mi.content_id
			LIMIT 1
		) next_book ON true
		ORDER BY fs.last_finished_at DESC, fs.series_key
		LIMIT %[4]d`, EbookFinishedProgressThresholdSQL, anyBookSeriesSQL, strings.Join(candidate, " AND "), limit)

	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying next-in-series books: %w", err)
	}
	defer rows.Close()

	var results []NextInSeriesResult
	for rows.Next() {
		var res NextInSeriesResult
		if err := rows.Scan(&res.ContentID, &res.SeriesName, &res.SeriesIndex, &res.LastFinishedAt); err != nil {
			return nil, fmt.Errorf("scanning next-in-series row: %w", err)
		}
		results = append(results, res)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating next-in-series rows: %w", err)
	}
	return results, nil
}

// anyBookSeriesSQL selects the series rows of books and of their editions. An
// edition's counts only while it has no book.
const anyBookSeriesSQL = `
	SELECT content_id, series_name, series_index FROM book_series
	UNION ALL SELECT content_id, series_name, series_index FROM audiobook_series
	UNION ALL SELECT content_id, series_name, series_index FROM ebook_series`

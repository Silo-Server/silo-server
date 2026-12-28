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
// A book is finished or started through any of its editions, by the rules of its
// card: a finished play counts without progress, and what the profile removed from
// its history does not count. An audiobook or ebook without a book counts as one, in
// the series of its own row. A viewer with limits finds a book in the series of the
// edition that they are shown, and a finished one that they may no longer see counts
// for nothing. A number that no series has, from a broken file, is no place in one.
func (r *AudiobookNextRepository) ListNextInSeries(ctx context.Context, q NextInSeriesQuery) ([]NextInSeriesResult, error) {
	if r == nil || r.pool == nil || q.UserID <= 0 || q.ProfileID == "" {
		return nil, nil
	}

	limit := q.Limit
	if limit <= 0 {
		limit = 20
	}

	reads := q.seriesReads()
	// The books that they finished in any library of theirs count.
	seen, argIdx := []string{"TRUE"}, len(reads.args)+1
	ApplyItemAccess("mi", ItemRead{ByKey: true, Types: seriesItemTypes}, q.Access.viewer(), &seen, &reads.args, &argIdx)

	// The series are read in order and each looks up its next book by index, until
	// the row is full. OFFSET 0 keeps the checks on a book lookups too: as joins
	// they would read whole tables for each series.
	query := fmt.Sprintf(`
		WITH `+usedBooksSQL("")+`, finished_series AS (
			SELECT LOWER(s.series_name) AS series_key, MIN(s.series_name) AS series_name,
			       MAX(s.series_index) AS max_finished_index, MAX(used.finished_at) AS last_finished_at
			FROM %[1]s
			WHERE used.finished_at IS NOT NULL AND `+inSeriesSQL+` AND %[6]s
			GROUP BY 1
			ORDER BY last_finished_at DESC, series_key
		)
		SELECT next_book.content_id, fs.series_name, next_book.series_index, fs.last_finished_at
		FROM finished_series fs
		JOIN LATERAL (
			SELECT mi.content_id, s.series_index
			FROM %[4]s
			  AND s.series_index > fs.max_finished_index AND `+inSeriesSQL+`
			  AND mi.type = ANY($3)
			  AND NOT EXISTS (SELECT 1 FROM used WHERE used.content_id = mi.content_id)
			  AND (SELECT %[2]s OFFSET 0)
			ORDER BY s.series_index, %[5]s, mi.content_id
			LIMIT 1
		) next_book ON true
		ORDER BY fs.last_finished_at DESC, fs.series_key
		LIMIT %[3]d`, reads.used, reads.available, limit, reads.named, reads.title, strings.Join(seen, " AND "))

	rows, err := r.pool.Query(ctx, query, reads.args...)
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

// usedBooksSQL are the CTEs of the books that profile $2 of user $1 finished or
// started: used has the ID of each, and when they last finished it, NULL for never. A
// format, audiobook or ebook, leaves out what they did in the other one.
//
// A profile can have tens of thousands of plays, nearly all of them videos, so the
// last play of each title comes from the index alone, and only those of audiobooks go
// on.
func usedBooksSQL(format string) string {
	var uses []string
	if format != detailTypeEbook {
		uses = append(uses, `
				SELECT plays.media_item_id AS edition_id, plays.watched_at AS finished_at
				FROM plays WHERE `+isAudiobookSQL("plays.media_item_id")+` AND `+HistoryCountsAsWatchedSQL("plays"), `
				SELECT uwp.media_item_id AS edition_id, CASE WHEN uwp.completed THEN uwp.updated_at END AS finished_at
				FROM user_watch_progress uwp
				WHERE uwp.user_id = $1 AND uwp.profile_id = $2 AND (uwp.completed OR uwp.position_seconds > 0)
				  AND `+isAudiobookSQL("uwp.media_item_id")+` AND `+notHiddenProgressSQL("uwp", "media_item_id"))
	}
	if format != detailTypeAudiobook {
		uses = append(uses, `
				SELECT erp.content_id AS edition_id, CASE WHEN erp.progress >= `+EbookFinishedProgressThresholdSQL+` THEN erp.updated_at END AS finished_at
				FROM ebook_reader_progress erp
				WHERE erp.user_id = $1 AND erp.profile_id = $2 AND erp.progress > 0 AND `+notHiddenProgressSQL("erp", "content_id"))
	}
	return `plays AS MATERIALIZED (
			SELECT user_id, profile_id, media_item_id, MAX(watched_at) AS watched_at
			FROM user_watch_history
			WHERE user_id = $1 AND profile_id = $2 AND completed = TRUE
			GROUP BY 1, 2, 3
		), used AS MATERIALIZED (
			SELECT COALESCE(be.work_content_id, u.edition_id) AS content_id, MAX(u.finished_at) AS finished_at
			FROM (` + strings.Join(uses, `
				UNION ALL`) + `
			) u
			LEFT JOIN book_editions be ON be.edition_content_id = u.edition_id
			GROUP BY 1
		)`
}

// seriesItemTypes are the items that stand in a series: books, and editions without one.
var seriesItemTypes = []string{bookItemType, editionItemTypes[0], editionItemTypes[1]}

// seriesReads are the parts of a query for the books mi of series s, as the viewer of
// a NextInSeriesQuery is shown them. $1 to $3 are the account, the profile and the
// item types.
type seriesReads struct {
	args []any
	// from joins the books to their series, and used the books of usedBooksSQL.
	from, used string
	// named is from, for the books of the series whose lower-case name is
	// fs.series_key. More conditions can follow it.
	named string
	// available holds for a book that the viewer may open, and title orders the
	// books at one place.
	available, title string
}

func (q NextInSeriesQuery) seriesReads() seriesReads {
	args := []any{q.UserID, q.ProfileID, seriesItemTypes}
	argIdx := len(args) + 1
	shown := newShownBooks(q.Access, seriesItemTypes, true, &args, &argIdx)
	// For a viewer without limits, the series is on the row of the book.
	const series = "(" + anyBookSeriesSQL + ")"
	editions := "book_editions"
	reads := seriesReads{
		from:  series + " s JOIN media_items mi ON mi.content_id = s.content_id",
		used:  "used JOIN media_items mi ON mi.content_id = used.content_id JOIN " + series + " s ON s.content_id = mi.content_id",
		title: shown.text("LOWER(mi.sort_title)"),
	}
	reads.named = reads.from + `
			WHERE LOWER(s.series_name) = fs.series_key`
	if shown != nil {
		editions = shown.relation()
		ofShown := shown.join() + " JOIN " + series + " s ON s.content_id = " + shown.owner(fieldSeriesLocked)
		reads.from = "media_items mi" + ofShown
		reads.used = "used JOIN media_items mi ON mi.content_id = used.content_id" + ofShown
		reads.named = reads.from + `
			WHERE LOWER(s.series_name) = fs.series_key
			  AND mi.content_id = ANY(ARRAY(` + shown.candidates("SELECT named.content_id FROM "+series+" named WHERE LOWER(named.series_name) = fs.series_key") + "))"
	}
	available := []string{
		MangaChapterExclusionWhere("mi"),
		`(EXISTS (SELECT 1 FROM media_files mf WHERE mf.content_id = mi.content_id AND mf.missing_since IS NULL)
			OR EXISTS (SELECT 1 FROM ` + editions + ` be JOIN media_files mf ON mf.content_id = be.edition_content_id
				WHERE be.work_content_id = mi.content_id AND mf.missing_since IS NULL))`,
	}
	ApplyItemAccess("mi", ItemRead{Listed: true, OnePerBook: true, ByKey: true, Types: seriesItemTypes}, q.Access, &available, &args, &argIdx)
	reads.args, reads.available = args, strings.Join(available, " AND ")
	return reads
}

// isAudiobookSQL holds for the ID of an audiobook. It is a lookup, never a join.
func isAudiobookSQL(id string) string {
	return `(SELECT listened.type FROM media_items listened WHERE listened.content_id = ` + id + `) = '` + detailTypeAudiobook + `'`
}

// anyBookSeriesSQL selects the series rows of books and of their editions. An
// edition's counts only while it has no book, or for a viewer who is shown that edition.
const anyBookSeriesSQL = `
	SELECT content_id, series_name, series_index FROM book_series
	UNION ALL SELECT content_id, series_name, series_index FROM audiobook_series
	UNION ALL SELECT content_id, series_name, series_index FROM ebook_series`

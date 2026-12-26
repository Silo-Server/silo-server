package catalog

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/ctxerr"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/models"
)

const (
	// relatedBooksLimit bounds the row of books by the same author and that of
	// similar ones, and seriesBooksLimit the books of a series.
	relatedBooksLimit = 12
	seriesBooksLimit  = 30
)

// relatedBooks is what the page of a book, audiobook or ebook lists of others.
type relatedBooks struct {
	// seriesName and seriesIndex are the page's own place in its series. series
	// is nil when the viewer sees no other book of it.
	seriesName  string
	seriesIndex *float64
	series      *AudiobookSeriesGroup
	byAuthor    []AudiobookRelatedItem
	similar     []AudiobookRelatedItem
}

func (r relatedBooks) content() AudiobookRelatedContent {
	rows := AudiobookRelatedContent{AlsoByAuthor: r.byAuthor, Similar: r.similar}
	if rows.AlsoByAuthor == nil {
		rows.AlsoByAuthor = []AudiobookRelatedItem{}
	}
	if rows.Similar == nil {
		rows.Similar = []AudiobookRelatedItem{}
	}
	return rows
}

// relatedBooks reads the rows of the page of item, each with one tile for a
// book. bookID is the book that an edition's page belongs to, "" for others. The
// rows only add to the page: one that cannot be read is left out.
func (s *DetailService) relatedBooks(ctx context.Context, item *models.MediaItem, bookID string, filter AccessFilter) relatedBooks {
	var related relatedBooks
	if s.itemRepo == nil || s.itemRepo.pool == nil {
		return related
	}
	failed := func(row string, err error) bool {
		if err != nil {
			slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "related books left out", "component", "catalog", "row", row, "error", err)
		}
		return err != nil
	}
	series, err := s.booksInSeries(ctx, item, bookID, filter)
	failed("series", err)
	related.seriesName, related.seriesIndex = series.name, series.index
	byAuthor, err := s.booksByAuthor(ctx, item, bookID, filter)
	failed("author", err)
	similar, err := s.similarBooks(ctx, item, bookID, filter)
	failed("similar", err)
	if len(series.ids) < 2 {
		series.ids = nil // Only the book itself.
	}
	items, err := s.shownItems(ctx, append(append(append([]string{}, series.ids...), byAuthor...), similar...), filter)
	if failed("items", err) {
		return related
	}
	tiles, err := s.relatedBookTiles(ctx, items, filter)
	if failed("tiles", err) {
		return related
	}
	pick := func(ids []string) []AudiobookRelatedItem {
		row := make([]AudiobookRelatedItem, 0, len(ids))
		for _, id := range ids {
			if tile, ok := tiles[id]; ok {
				row = append(row, tile)
			}
		}
		return row
	}
	related.byAuthor, related.similar = pick(byAuthor), pick(similar)
	if entries := pick(series.ids); len(entries) > 1 {
		for i := range entries {
			position := series.positions[entries[i].ContentID]
			entries[i].SeriesPosition = position
			if position != nil && *position == math.Trunc(*position) {
				entries[i].SeriesIndex = new(int(*position))
			}
		}
		related.series = &AudiobookSeriesGroup{Name: series.name, Entries: entries}
	}
	return related
}

// relatedBookTypes are the items that the rows are made of.
var relatedBookTypes = MediaScopeItemTypes(bookItemType)

// relatedBookAccess appends what every row demands of its books mi: that the
// viewer may see them, one for each book, and no chapters of manga.
func relatedBookAccess(filter AccessFilter, conditions *[]string, args *[]any, argIdx *int) {
	*conditions = append(*conditions, fmt.Sprintf("mi.type = ANY($%d)", *argIdx), MangaChapterExclusionWhere("mi"))
	*args = append(*args, relatedBookTypes)
	*argIdx++
	ApplyItemAccess("mi", ItemRead{Listed: true, OnePerBook: true, Types: relatedBookTypes, ByKey: true}, filter, conditions, args, argIdx)
}

func (s *DetailService) relatedBookIDs(ctx context.Context, query string, args []any) ([]string, error) {
	rows, err := s.itemRepo.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// sharesAuthor holds for a book mi by one of the authors of the item $1. $2 is their kind.
func sharesAuthor(shown *shownBooks) string {
	return `EXISTS (
			SELECT 1 FROM item_people ip
			WHERE ip.content_id = ` + shown.owner(fieldCastLocked, fieldCrewLocked) + `
			  AND ip.kind = $2
			  AND ip.person_id IN (SELECT person_id FROM item_people WHERE content_id = $1 AND kind = $2)
		)`
}

func (s *DetailService) booksByAuthor(ctx context.Context, item *models.MediaItem, bookID string, filter AccessFilter) ([]string, error) {
	args := []any{authorsID(item), models.PersonKindAuthor, []string{item.ContentID, bookID}}
	argIdx := 4
	shown := newShownBooks(filter, relatedBookTypes, true, &args, &argIdx)
	conditions := []string{
		"mi.content_id IN (" + shown.candidates(`
			SELECT others.content_id
			FROM item_people author
			JOIN item_people others ON others.person_id = author.person_id AND others.kind = author.kind
			WHERE author.content_id = $1 AND author.kind = $2
		`) + ")",
		"mi.content_id <> ALL($3::text[])",
	}
	if shown != nil {
		conditions = append(conditions, sharesAuthor(shown))
	}
	relatedBookAccess(filter, &conditions, &args, &argIdx)
	order := shown.text("mi.year DESC NULLS LAST, LOWER(mi.sort_title), mi.content_id")
	return s.relatedBookIDs(ctx, fmt.Sprintf(`
		SELECT mi.content_id
		FROM media_items mi%s
		WHERE %s
		ORDER BY %s
		LIMIT %d`, shown.join(), strings.Join(conditions, " AND "), order, relatedBooksLimit), args)
}

// similarBooks ranks the books of other authors by how many genres they share
// with item, then the newest first. A genre can hold much of a library, so the
// books are ranked first and checked in that order, until enough of them are for
// the viewer.
//
// A viewer with limits has a book ranked by the edition that they are shown. Editions
// are ranked by their own rows, as books are, and the check then keeps one of these for
// each book. A book with a lock can show the genres of one and the year of another, so
// these few are read as they are shown from the start.
func (s *DetailService) similarBooks(ctx context.Context, item *models.MediaItem, bookID string, filter AccessFilter) ([]string, error) {
	if len(item.Genres) == 0 {
		return nil, nil
	}
	args := []any{authorsID(item), models.PersonKindAuthor, []string{item.ContentID, bookID}, item.Genres, relatedBookTypes}
	argIdx := 6
	shown := newShownBooks(filter, relatedBookTypes, true, &args, &argIdx)
	conditions := []string{"NOT " + sharesAuthor(shown)}
	relatedBookAccess(filter, &conditions, &args, &argIdx)
	shared := make([]string, len(item.Genres))
	for i := range shared {
		shared[i] = fmt.Sprintf("(($4::text[])[%d] = ANY(mi.genres))::int", i+1)
	}
	rank := strings.Join(shared, " + ") + " AS shared, COALESCE(mi.year, 0) AS year"
	const genres = "mi.genres && $4::text[]"
	candidates := `SELECT mi.content_id, ` + rank + `
				FROM media_items mi
				WHERE ` + genres + ` AND mi.type = ANY($5) AND mi.content_id <> ALL($3::text[])`
	ofRank := "JOIN media_items mi ON mi.content_id = ranked.content_id"
	if shown != nil {
		locked := fmt.Sprintf("(mi.type = '%s' AND mi.locked_fields <> '{}' AND mi.locked_fields && ARRAY[%d, %d])", bookItemType, fieldGenresLocked, fieldReleaseDatesLocked)
		candidates += " AND NOT " + locked + `
				UNION ALL
				SELECT mi.content_id, ` + shown.text(rank) + `
				FROM media_items mi` + shown.join() + `
				WHERE ` + shown.text(genres) + " AND " + locked
		ofRank = "LEFT JOIN book_editions ranks ON ranks.edition_content_id = ranked.content_id" +
			" JOIN media_items mi ON mi.content_id = COALESCE(ranks.work_content_id, ranked.content_id)" + shown.join()
		conditions = append(conditions, "mi.content_id <> ALL($3::text[])", `CASE
				WHEN mi.type <> '`+bookItemType+`' THEN true
				WHEN ranks.work_content_id IS NULL THEN shown.shown_order = 1 OR `+locked+`
				ELSE shown.shown_order > 1 AND shown.edition_content_id = ranked.content_id AND NOT `+locked+`
			END`)
	}
	ranked := func(candidates string) ([]string, error) {
		return s.relatedBookIDs(ctx, fmt.Sprintf(`
			SELECT mi.content_id
			FROM (
				%s
				ORDER BY shared DESC, year DESC, content_id
				OFFSET 0
			) ranked
			%s
			WHERE %s
			ORDER BY ranked.shared DESC, ranked.year DESC, ranked.content_id
			LIMIT %d`, candidates, ofRank, strings.Join(conditions, " AND "), relatedBooksLimit), args)
	}
	// Books with all of the genres rank before the rest and are far fewer, so
	// the rest are read only when these do not fill the row.
	ids, err := ranked(strings.ReplaceAll(candidates, "&& $4", "@> $4"))
	if err != nil || len(ids) == relatedBooksLimit || len(item.Genres) == 1 {
		return ids, err
	}
	return ranked(candidates)
}

// seriesBooks are the books of a series in its order.
type seriesBooks struct {
	name      string
	index     *float64
	ids       []string
	positions map[string]*float64
}

// booksInSeries reads the series of item with seriesBooksLimit of its books: the
// page's own one, which is bookID when item is an edition, and those around it. It is
// among them too when that edition names another series than its book.
func (s *DetailService) booksInSeries(ctx context.Context, item *models.MediaItem, bookID string, filter AccessFilter) (seriesBooks, error) {
	var series seriesBooks
	err := s.itemRepo.pool.QueryRow(ctx, `
		SELECT s.series_name, s.series_index::float8 FROM `+bookSeriesSQL("", true)+` s
		WHERE s.content_id = $1`, seriesID(item)).Scan(&series.name, &series.index)
	if errors.Is(err, pgx.ErrNoRows) {
		return series, nil
	}
	if err != nil {
		return series, err
	}
	args := []any{series.name, cmp.Or(bookID, item.ContentID), series.index}
	argIdx := 4
	shown := newShownBooks(filter, relatedBookTypes, true, &args, &argIdx)
	conditions := []string{"LOWER(s.series_name) = LOWER($1)", "mi.content_id <> $2"}
	relatedBookAccess(filter, &conditions, &args, &argIdx)
	title, everySeries := shown.text("LOWER(mi.sort_title)"), bookSeriesSQL("", true)
	from := everySeries + " s JOIN media_items mi ON mi.content_id = s.content_id"
	if shown != nil {
		from = "media_items mi" + shown.join() + " JOIN " + everySeries + " s ON s.content_id = " + shown.owner(fieldSeriesLocked)
		conditions = append(conditions, "mi.content_id IN ("+shown.candidates("SELECT named.content_id FROM "+everySeries+" named WHERE LOWER(named.series_name) = LOWER($1)")+")")
	}
	//nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	rows, err := s.itemRepo.pool.Query(ctx, fmt.Sprintf(`
		WITH books AS (
			SELECT mi.content_id, s.series_index, %[4]s AS title
			FROM %[1]s
			WHERE %[2]s
			UNION ALL
			SELECT mi.content_id, $3::float8::numeric, %[4]s FROM media_items mi%[5]s WHERE mi.content_id = $2
		), placed AS (
			SELECT *, row_number() OVER (ORDER BY series_index NULLS LAST, title, content_id) AS place, COUNT(*) OVER () AS total FROM books
		), before AS (
			SELECT GREATEST(LEAST(place - %[3]d / 2, total - %[3]d), 0) AS places FROM placed WHERE content_id = $2
		)
		SELECT placed.content_id, placed.series_index::float8
		FROM placed, before
		WHERE placed.place > before.places
		ORDER BY placed.place
		LIMIT %[3]d`, from, strings.Join(conditions, " AND "), seriesBooksLimit, title, shown.join()), args...)
	if err != nil {
		return series, err
	}
	series.positions = make(map[string]*float64)
	var id string
	var position *float64
	_, err = pgx.ForEachRow(rows, []any{&id, &position}, func() error {
		series.ids = append(series.ids, id)
		series.positions[id] = position
		return nil
	})
	return series, err
}

// shownItems reads items as the viewer may see them.
func (s *DetailService) shownItems(ctx context.Context, ids []string, filter AccessFilter) ([]*models.MediaItem, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	items, err := s.itemRepo.GetByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	return s.LocalizeItemModels(ctx, items, filter)
}

// relatedBookTiles builds the tiles of the books items, by content ID, with one
// lookup of each kind for all rows. The listening time of a book is that of its
// longest edition, over the files the viewer may play.
func (s *DetailService) relatedBookTiles(ctx context.Context, items []*models.MediaItem, filter AccessFilter) (map[string]AudiobookRelatedItem, error) {
	if len(items) == 0 {
		return nil, nil
	}
	var bookIDs []string
	posters := make([]string, 0, len(items))
	for _, item := range items {
		if item.Type == bookItemType {
			bookIDs = append(bookIDs, item.ContentID)
		}
		posters = append(posters, item.PosterPath)
	}
	editions, err := editionsForViewer(ctx, s.itemRepo.pool, bookIDs, filter)
	if err != nil {
		return nil, err
	}
	var all, visible []BookEdition
	editionsOf := func(item *models.MediaItem) []viewerEdition {
		if item.Type == bookItemType {
			return editions[item.ContentID]
		}
		return []viewerEdition{{BookEdition{ContentID: item.ContentID, Type: item.Type}, true}}
	}
	for _, item := range items {
		for _, edition := range editionsOf(item) {
			all = append(all, edition.BookEdition)
			if edition.visible {
				visible = append(visible, edition.BookEdition)
			}
		}
	}
	durations, err := s.listeningTimes(ctx, visible, filter)
	if err != nil {
		return nil, err
	}
	states := s.viewerEditionStates(ctx, all, filter)
	posterURLs := s.PresignImageURLs(ctx, posters, "poster", string(filter.ImageSizeFor(imagesize.SlotPoster)))
	tiles := make(map[string]AudiobookRelatedItem, len(items))
	for _, item := range items {
		tile := AudiobookRelatedItem{
			ContentID:       item.ContentID,
			Title:           item.Title,
			Year:            item.Year,
			PosterURL:       posterURLs[item.PosterPath],
			PosterThumbhash: item.PosterThumbhash,
		}
		for _, edition := range editionsOf(item) {
			tile.DurationSeconds = max(tile.DurationSeconds, durations[edition.ContentID])
		}
		tile.Played, tile.ProgressRatio = bookState(editionsOf(item), states)
		tiles[item.ContentID] = tile
	}
	return tiles, nil
}

// listeningTimes sums the length of the present files the viewer may play of
// each audiobook among editions, as its own total_duration_seconds does.
func (s *DetailService) listeningTimes(ctx context.Context, editions []BookEdition, filter AccessFilter) (map[string]int, error) {
	var ids []string
	for _, edition := range editions {
		if edition.Type == detailTypeAudiobook {
			ids = append(ids, edition.ContentID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	conditions, args := MediaFileAccessSQL("mf", filter, []any{ids})
	//nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	rows, err := s.itemRepo.pool.Query(ctx, `
		SELECT mf.content_id, SUM(mf.duration)::int
		FROM media_files mf
		WHERE mf.content_id = ANY($1::text[]) AND `+playableFileExists+` AND mf.duration > 0
		  AND `+strings.Join(conditions, " AND ")+`
		GROUP BY mf.content_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("reading listening times: %w", err)
	}
	times := make(map[string]int, len(ids))
	var id string
	var seconds int
	if _, err := pgx.ForEachRow(rows, []any{&id, &seconds}, func() error {
		times[id] = seconds
		return nil
	}); err != nil {
		return nil, fmt.Errorf("reading listening times: %w", err)
	}
	return times, nil
}

package catalog

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/ctxerr"
	"github.com/Silo-Server/silo-server/internal/models"
)

// A book's row holds the text and cover of one of its editions, the source edition.
// It is the first in the order that book_editions.shown_order stores. A viewer who
// may not see that edition is shown the first one they may see instead: on the
// book's page, on every card, and in all that filters a list (book_filters.go).
// Everything reads the stored order, so that a card and the filter that found it
// speak of the same edition, also while the order waits to be worked out again.
// Lists still sort by the row.

// BestEditionOrder is the ORDER BY of the order that is stored: the edition an admin
// chose, else a matched one, else one with a cover, else an ebook, whose cover is
// upright, else the oldest. One in no library comes after all others. bookworks works
// it out when a book or its editions change. Nothing else may read it: the order that
// counts is the stored one.
//
// The query names the item of the edition "edition", and the book's row of
// book_works "bw", which may be missing.
var BestEditionOrder = InBooksLibraryWhere("edition.content_id") + ` DESC,
			(edition.content_id = bw.chosen_edition_id) IS TRUE DESC,
			` + matchedEditionSQL + ` DESC,
			COALESCE(edition.poster_path, '') <> '' DESC,
			edition.type = 'ebook' DESC,
			edition.created_at, edition.content_id`

// matchedEditionSQL holds when a metadata provider or an admin matched the item
// edition. ISBN and ASIN also come from the files, so neither is a match.
const matchedEditionSQL = `(edition.status = 'matched'
			OR EXISTS (SELECT 1 FROM media_item_provider_ids p WHERE p.content_id = edition.content_id AND p.provider NOT IN ('isbn', 'asin'))
			OR EXISTS (SELECT 1 FROM audiobook_enrichment_state a WHERE a.content_id = edition.content_id AND a.outcome = 'success')
			OR EXISTS (SELECT 1 FROM ebook_enrichment_state b WHERE b.content_id = edition.content_id AND b.outcome = 'success'))`

// isSourceSQL holds when the row of its book has the text and cover of the edition be.
const isSourceSQL = "be.shown_order = 1"

// shownEditionSQL selects columns of the edition whose text and cover the book
// bookID shows, among those conditions admit (editionConditions).
func shownEditionSQL(bookID, columns, conditions string) string {
	return `SELECT ` + columns + `
		FROM book_editions be
		JOIN media_items edition ON edition.content_id = be.edition_content_id
		WHERE be.work_content_id = ` + bookID + `
		  AND ` + conditions + `
		ORDER BY be.shown_order, be.edition_content_id
		LIMIT 1`
}

// ApplySourceShown adds to conditions that the viewer may see the edition which the row of
// a book alias has its text from. What was made of that row, such as an embedding, tells of
// that edition, and no other can stand in for it. A viewer without limits and a query for
// types without books get no condition.
func ApplySourceShown(alias string, types []string, filter AccessFilter, conditions *[]string, args *[]any, argIdx *int) {
	viewer := limitedReader(filter, types)
	if viewer == nil {
		return
	}
	*conditions = append(*conditions, "("+alias+".type <> '"+bookItemType+"' OR "+sourceShownSQL(alias+".content_id", editionConditions(*viewer, false, args, argIdx))+")")
}

// sourceShownSQL holds when conditions admit the edition that the book bookID has its text
// from.
func sourceShownSQL(bookID, conditions string) string {
	return `EXISTS (
				SELECT 1 FROM book_editions be
				JOIN media_items edition ON edition.content_id = be.edition_content_id
				WHERE be.work_content_id = ` + bookID + ` AND ` + isSourceSQL + ` AND ` + conditions + `)`
}

// editionsShownInstead returns the edition that a book shows its text and cover
// from, for each of bookIDs that would otherwise show those of an edition the
// viewer may not see. The edition is "" when they may see none.
func editionsShownInstead(ctx context.Context, q rowQuerier, bookIDs []string, filter AccessFilter) (map[string]string, error) {
	filter = filter.viewer()
	if len(bookIDs) == 0 || !filter.NarrowsCatalog() {
		return nil, nil
	}
	args := []any{bookIDs}
	argIdx := 2
	rows, err := q.Query(ctx, `
		SELECT book.content_id, COALESCE(shown.content_id, '')
		FROM media_items book
		LEFT JOIN LATERAL (`+shownEditionSQL("book.content_id", "edition.content_id, "+isSourceSQL+" AS is_source",
		editionConditions(filter, false, &args, &argIdx))+`) shown ON TRUE
		WHERE book.content_id = ANY($1::text[]) AND book.type = '`+bookItemType+`' AND shown.is_source IS NOT TRUE`, args...)
	if err != nil {
		return nil, fmt.Errorf("choosing the editions books show: %w", err)
	}
	pairs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ Book, Edition string }])
	if err != nil {
		return nil, fmt.Errorf("choosing the editions books show: %w", err)
	}
	shown := make(map[string]string, len(pairs))
	for _, pair := range pairs {
		shown[pair.Book] = pair.Edition
	}
	return shown, nil
}

// ShowBooksTo returns items as the viewer may read them: a book whose text and
// cover are those of an edition they may not see has those of the best edition
// they may see. Call it on a finished page of items that the viewer may see,
// before it becomes cards; LocalizeItemModels and the detail reads include it.
//
// For a viewer with limits it reads the text of every book on the page, in one
// query with the choice of the edition: items can come from a cache, filled before
// the book took its text from another edition. It costs a viewer without limits
// nothing. It changes copies, since callers share items between viewers. When the
// read fails, the books have no text.
func (r *ItemRepository) ShowBooksTo(ctx context.Context, items []*models.MediaItem, filter AccessFilter) []*models.MediaItem {
	shown, err := r.booksShownTo(ctx, items, filter)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "books shown without text", "component", "catalog", "error", err)
	}
	return shown
}

// ShowBooksTo is ItemRepository.ShowBooksTo.
func (s *DetailService) ShowBooksTo(ctx context.Context, items []*models.MediaItem, filter AccessFilter) []*models.MediaItem {
	return s.itemRepo.ShowBooksTo(ctx, items, filter)
}

func (s *DetailService) booksShownTo(ctx context.Context, items []*models.MediaItem, filter AccessFilter) ([]*models.MediaItem, error) {
	return s.itemRepo.booksShownTo(ctx, items, filter)
}

func (r *ItemRepository) booksShownTo(ctx context.Context, items []*models.MediaItem, filter AccessFilter) ([]*models.MediaItem, error) {
	filter = filter.viewer()
	var bookIDs []string
	for _, item := range items {
		if item != nil && item.Type == bookItemType {
			bookIDs = append(bookIDs, item.ContentID)
		}
	}
	if len(bookIDs) == 0 || !filter.NarrowsCatalog() {
		return items, nil
	}
	texts, err := r.bookTexts(ctx, bookIDs, filter)
	shown := slices.Clone(items)
	for i, item := range items {
		if item == nil || item.Type != bookItemType {
			continue
		}
		text := texts[item.ContentID]
		if text == nil {
			text = &models.MediaItem{TextFrom: noEdition}
		}
		shown[i] = withTextOf(item, text)
	}
	return shown, err
}

// bookTextColumns are the columns a book takes from its source edition
// (bookworks' workColumns).
var bookTextColumns = []string{
	"title", "sort_title", "original_title", "overview", "tagline", "default_metadata_language",
	"poster_path", "poster_thumbhash", "poster_source_path", "genres", "year", "release_date",
}

// bookTextDests are the scan destinations of bookTextOf's columns.
func bookTextDests(item *models.MediaItem) []any {
	return []any{
		&item.Title, &item.SortTitle, &item.OriginalTitle, &item.Overview, &item.Tagline, &item.DefaultMetadataLanguage,
		&item.PosterPath, &item.PosterThumbhash, &item.PosterSourcePath, &item.Genres, &item.Year, &item.ReleaseDate,
	}
}

// bookTextOf selects bookTextColumns of alias, whose row may be missing.
func bookTextOf(alias string) string {
	exprs := make([]string, len(bookTextColumns))
	for i, column := range bookTextColumns {
		switch column {
		case "genres":
			exprs[i] = alias + "." + column
		case "year":
			exprs[i] = "COALESCE(" + alias + "." + column + ", 0)"
		case "release_date":
			exprs[i] = alias + "." + column + "::text"
		default:
			exprs[i] = "COALESCE(" + alias + "." + column + ", '')"
		}
	}
	return strings.Join(exprs, ", ")
}

// bookTexts reads the text and cover that the viewer is shown of each of bookIDs:
// the book's own while they may see its source edition, else another edition's.
func (r *ItemRepository) bookTexts(ctx context.Context, bookIDs []string, filter AccessFilter) (map[string]*models.MediaItem, error) {
	if r == nil || r.pool == nil {
		return nil, errors.New("no item repository")
	}
	args := []any{bookIDs}
	argIdx := 2
	//nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	rows, err := r.pool.Query(ctx, `
		SELECT book.content_id, book.locked_fields, COALESCE(shown.content_id, ''), shown.is_source IS TRUE,
			`+bookTextOf("book")+`,
			`+bookTextOf("shown")+`
		FROM media_items book
		LEFT JOIN LATERAL (`+shownEditionSQL("book.content_id", "edition.content_id, "+isSourceSQL+" AS is_source, edition."+strings.Join(bookTextColumns, ", edition."),
		editionConditions(filter, false, &args, &argIdx))+`) shown ON TRUE
		WHERE book.content_id = ANY($1::text[]) AND book.type = '`+bookItemType+`'`, args...)
	if err != nil {
		return nil, fmt.Errorf("reading the text books show: %w", err)
	}
	texts := make(map[string]*models.MediaItem, len(bookIDs))
	var book, edition models.MediaItem
	var isSource bool
	dests := slices.Concat([]any{&book.ContentID, &book.LockedFields, &edition.ContentID, &isSource}, bookTextDests(&book), bookTextDests(&edition))
	if _, err := pgx.ForEachRow(rows, dests, func() error {
		if isSource {
			texts[book.ContentID] = cloneMediaItem(&book)
		} else {
			texts[book.ContentID] = BookAs(&book, &edition)
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("reading the text books show: %w", err)
	}
	return texts, nil
}

// anyPosterSQL holds for the book bookID when one of its editions has a cover. The
// viewer may not see that edition, so shownPosterSQL decides.
func anyPosterSQL(bookID string) string {
	return "EXISTS (SELECT 1 FROM book_editions be JOIN media_items edition ON edition.content_id = be.edition_content_id" +
		" WHERE be.work_content_id = " + bookID + " AND edition.poster_path <> '')"
}

// shownPosterSQL is the poster path of the item alias as the viewer may see it,
// for a query that reads only posters.
func shownPosterSQL(alias string, filter AccessFilter, args *[]any, argIdx *int) string {
	filter = filter.viewer()
	if !filter.NarrowsCatalog() {
		return alias + ".poster_path"
	}
	return "CASE WHEN " + alias + ".type <> '" + bookItemType + "' OR " + itemSlotLockedSQL(alias+".locked_fields", fieldPosterLocked) +
		" THEN " + alias + ".poster_path ELSE (" +
		shownEditionSQL(alias+".content_id", "edition.poster_path", editionConditions(filter, false, args, argIdx)) + ") END"
}

// noEdition is the TextFrom of a book that has no text here, so that what reads
// more of the edition it names finds nothing, and does not take the book's own.
const noEdition = "none"

// BookAs returns a copy of book with the text and cover of edition, except the
// fields an admin locked on the book. An edition without an ID is none.
func BookAs(book, edition *models.MediaItem) *models.MediaItem {
	text := cloneMediaItem(edition)
	text.TextFrom, text.LockedFields = cmp.Or(edition.ContentID, noEdition), book.LockedFields
	// The source of the edition's cover is the edition's to download and repair.
	text.PosterSourcePath = ""
	locked := func(field int) bool { return slices.Contains(book.LockedFields, field) }
	if locked(fieldNameLocked) {
		text.Title, text.SortTitle, text.OriginalTitle = book.Title, book.SortTitle, book.OriginalTitle
	}
	if locked(fieldOverviewLocked) {
		text.Overview, text.Tagline = book.Overview, book.Tagline
	}
	if locked(fieldGenresLocked) {
		text.Genres = book.Genres
	}
	if locked(fieldReleaseDatesLocked) {
		text.Year, text.ReleaseDate = book.Year, book.ReleaseDate
	}
	if artworkSlotLocked(book.LockedFields, fieldPosterLocked) {
		text.PosterPath, text.PosterThumbhash, text.PosterSourcePath = book.PosterPath, book.PosterThumbhash, book.PosterSourcePath
	}
	return withTextOf(book, text)
}

// withTextOf returns a copy of book with the text and cover that text holds, and
// the locks that go with them.
func withTextOf(book, text *models.MediaItem) *models.MediaItem {
	shown := cloneMediaItem(book)
	shown.TextFrom, shown.LockedFields, shown.DefaultMetadataLanguage = text.TextFrom, text.LockedFields, text.DefaultMetadataLanguage
	shown.Title, shown.SortTitle, shown.OriginalTitle = text.Title, text.SortTitle, text.OriginalTitle
	shown.Overview, shown.Tagline = text.Overview, text.Tagline
	shown.Genres, shown.Year, shown.ReleaseDate = text.Genres, text.Year, text.ReleaseDate
	shown.PosterPath, shown.PosterThumbhash, shown.PosterSourcePath = text.PosterPath, text.PosterThumbhash, text.PosterSourcePath
	return shown
}

// textID is the item whose localizations describe item.
func textID(item *models.MediaItem) string {
	if item.TextFrom != "" {
		return item.TextFrom
	}
	return item.ContentID
}

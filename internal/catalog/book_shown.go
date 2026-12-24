package catalog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/ctxerr"
	"github.com/Silo-Server/silo-server/internal/models"
)

// A book's row holds the text and cover of one of its editions, the source
// edition (book_works.source_edition_id). A viewer who may not see that edition
// is shown the text and cover of the best one they may see instead: on its page
// and on every card. Lists still sort and filter by the row.

// matchedEditionSQL holds when a metadata provider or an admin matched the item
// edition. It repeats the rule of internal/bookworks, which imports this package.
const matchedEditionSQL = `(edition.status = 'matched'
			OR EXISTS (SELECT 1 FROM media_item_provider_ids p WHERE p.content_id = edition.content_id AND p.provider NOT IN ('isbn', 'asin'))
			OR EXISTS (SELECT 1 FROM audiobook_enrichment_state a WHERE a.content_id = edition.content_id AND a.outcome = 'success')
			OR EXISTS (SELECT 1 FROM ebook_enrichment_state b WHERE b.content_id = edition.content_id AND b.outcome = 'success'))`

// shownEditionSQL selects columns of the edition whose text and cover the book
// bookID shows, among those conditions admit (editionConditions): its source
// edition, else the next in the order that chose that one.
func shownEditionSQL(bookID, columns, conditions string) string {
	return `SELECT ` + columns + `
		FROM book_editions be
		JOIN media_items edition ON edition.content_id = be.edition_content_id
		LEFT JOIN book_works bw ON bw.work_content_id = be.work_content_id
		WHERE be.work_content_id = ` + bookID + `
		  AND ` + conditions + `
		ORDER BY (edition.content_id = bw.source_edition_id) IS TRUE DESC,
			` + InSomeLibraryWhere("edition.content_id") + ` DESC,
			(edition.content_id = bw.chosen_edition_id) IS TRUE DESC,
			` + matchedEditionSQL + ` DESC, edition.created_at, edition.content_id
		LIMIT 1`
}

// editionsShownInstead returns the edition that a book shows its text and cover
// from, for each of bookIDs that would otherwise show those of an edition the
// viewer may not see. The edition is "" when they may see none.
func editionsShownInstead(ctx context.Context, q rowQuerier, bookIDs []string, filter AccessFilter) (map[string]string, error) {
	if len(bookIDs) == 0 || !filter.NarrowsCatalog() {
		return nil, nil
	}
	args := []any{bookIDs}
	argIdx := 2
	rows, err := q.Query(ctx, `
		SELECT book.content_id, COALESCE(shown.content_id, '')
		FROM media_items book
		LEFT JOIN LATERAL (`+shownEditionSQL("book.content_id", "edition.content_id, edition.content_id = bw.source_edition_id AS is_source",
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
// before it becomes cards; LocalizeItemModels and the detail reads include it. It
// changes a copy, since callers share items between viewers, and costs a viewer
// without limits nothing. When the editions cannot be read, such books have no
// text.
func (s *DetailService) ShowBooksTo(ctx context.Context, items []*models.MediaItem, filter AccessFilter) []*models.MediaItem {
	shown, err := s.booksShownTo(ctx, items, filter)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "books shown without text", "component", "catalog", "error", err)
	}
	return shown
}

func (s *DetailService) booksShownTo(ctx context.Context, items []*models.MediaItem, filter AccessFilter) ([]*models.MediaItem, error) {
	return s.itemRepo.booksShownTo(ctx, items, filter)
}

func (r *ItemRepository) booksShownTo(ctx context.Context, items []*models.MediaItem, filter AccessFilter) ([]*models.MediaItem, error) {
	var bookIDs []string
	for _, item := range items {
		if item != nil && item.Type == bookItemType {
			bookIDs = append(bookIDs, item.ContentID)
		}
	}
	if len(bookIDs) == 0 || !filter.NarrowsCatalog() {
		return items, nil
	}
	instead, editions, err := r.shownEditions(ctx, bookIDs, filter)
	shown := slices.Clone(items)
	for i, item := range items {
		if item == nil || item.Type != bookItemType {
			continue
		}
		if editionID, replaced := instead[item.ContentID]; replaced || err != nil {
			shown[i] = describedBy(item, editions[editionID])
		}
	}
	return shown, err
}

// shownEditions is editionsShownInstead with the rows of the editions.
func (r *ItemRepository) shownEditions(ctx context.Context, bookIDs []string, filter AccessFilter) (instead map[string]string, editions map[string]*models.MediaItem, err error) {
	if r == nil || r.pool == nil {
		return nil, nil, errors.New("no item repository")
	}
	instead, err = editionsShownInstead(ctx, r.pool, bookIDs, filter)
	if err != nil || len(instead) == 0 {
		return instead, nil, err
	}
	items, err := r.GetByIDs(ctx, slices.Collect(maps.Values(instead)))
	if err != nil {
		return nil, nil, err
	}
	editions = make(map[string]*models.MediaItem, len(items))
	for _, item := range items {
		editions[item.ContentID] = item
	}
	return instead, editions, nil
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

// describedBy returns a copy of book with the text and cover of edition, none
// for a nil one, except the fields an admin locked on the book. The fields are
// those a book takes from its source edition.
func describedBy(book, edition *models.MediaItem) *models.MediaItem {
	if edition == nil {
		edition = &models.MediaItem{ContentID: noEdition}
	}
	shown := cloneMediaItem(book)
	shown.TextFrom = edition.ContentID
	shown.DefaultMetadataLanguage = edition.DefaultMetadataLanguage
	locked := func(field int) bool { return slices.Contains(book.LockedFields, field) }
	if !locked(fieldNameLocked) {
		shown.Title, shown.SortTitle, shown.OriginalTitle = edition.Title, edition.SortTitle, edition.OriginalTitle
	}
	if !locked(fieldOverviewLocked) {
		shown.Overview, shown.Tagline = edition.Overview, edition.Tagline
	}
	if !locked(fieldGenresLocked) {
		shown.Genres = edition.Genres
	}
	if !locked(fieldReleaseDatesLocked) {
		shown.Year, shown.ReleaseDate = edition.Year, edition.ReleaseDate
	}
	if !artworkSlotLocked(book.LockedFields, fieldPosterLocked) {
		shown.PosterPath, shown.PosterThumbhash, shown.PosterSourcePath = edition.PosterPath, edition.PosterThumbhash, ""
	}
	return shown
}

// textID is the item whose localizations describe item.
func textID(item *models.MediaItem) string {
	if item.TextFrom != "" {
		return item.TextFrom
	}
	return item.ContentID
}

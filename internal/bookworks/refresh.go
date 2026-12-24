package bookworks

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// matchedEditionSQL holds when a metadata provider or an admin matched the
// edition e. ISBN and ASIN also come from the files, so neither is a match.
const matchedEditionSQL = `(e.status = 'matched'
	OR EXISTS (SELECT 1 FROM media_item_provider_ids p WHERE p.content_id = e.content_id AND p.provider NOT IN ('isbn', 'asin'))
	OR EXISTS (SELECT 1 FROM audiobook_enrichment_state a WHERE a.content_id = e.content_id AND a.outcome = 'success')
	OR EXISTS (SELECT 1 FROM ebook_enrichment_state b WHERE b.content_id = e.content_id AND b.outcome = 'success'))`

// The field locks of metadata.MetadataField a work can carry. That package
// imports the scanner, whose tests import this one, so the values are repeated
// here, as the scanner and the catalog repeat theirs.
const (
	fieldName         = 0
	fieldOverview     = 1
	fieldGenres       = 2
	fieldCast         = 4
	fieldCrew         = 5
	fieldImages       = 10
	fieldReleaseDates = 13
	fieldPoster       = 14
	fieldSeries       = 18
)

// workColumns are the media_items columns a work takes from its source
// edition, the locks that keep each as an admin set it, and the value it takes
// where that is not the edition's.
//
// The rating columns are left out on purpose and stay empty. Access to a book
// is judged on its editions, one at a time; a copied rating would settle it for
// all of them. Publisher, language and runtime belong to an edition.
var workColumns = []struct {
	name  string
	locks []int
	value string
}{
	{"title", []int{fieldName}, ""},
	{"sort_title", []int{fieldName}, ""},
	{"original_title", []int{fieldName}, ""},
	{"overview", []int{fieldOverview}, ""},
	{"tagline", []int{fieldOverview}, ""},
	{"genres", []int{fieldGenres}, ""},
	{"year", []int{fieldReleaseDates}, ""},
	{"release_date", []int{fieldReleaseDates}, ""},
	{"poster_path", []int{fieldImages, fieldPoster}, ""},
	{"poster_thumbhash", []int{fieldImages, fieldPoster}, ""},
	// With the edition's cached cover and no source, the work has no artwork of
	// its own to download, cache or repair. trg_book_edition_cover carries later
	// changes of the path.
	{"poster_source_path", []int{fieldImages, fieldPoster}, "''"},
	{"default_metadata_language", nil, ""},
}

// refreshWorkSQL copies workColumns from edition $2 to work $1, and writes
// nothing when they already match.
var refreshWorkSQL = func() string {
	names := make([]string, len(workColumns))
	values := make([]string, len(workColumns))
	for i, column := range workColumns {
		names[i] = column.name
		value := cmp.Or(column.value, "e."+column.name)
		values[i] = value + " AS " + column.name
		if len(column.locks) > 0 {
			locks := make([]string, len(column.locks))
			for j, lock := range column.locks {
				locks[j] = fmt.Sprintf("%d = ANY(w.locked_fields)", lock)
			}
			values[i] = fmt.Sprintf("CASE WHEN %s THEN w.%s ELSE %s END AS %[2]s", strings.Join(locks, " OR "), column.name, value)
		}
	}
	list := func(alias string) string { return alias + strings.Join(names, ", "+alias) }
	return `
	UPDATE media_items w
	SET (` + list("") + `, updated_at) = ROW(` + list("n.") + `, now())
	FROM (
		SELECT w.content_id, ` + strings.Join(values, ", ") + `
		FROM media_items w, media_items e
		WHERE w.content_id = $1 AND e.content_id = $2
	) n
	WHERE w.content_id = n.content_id
	  AND (` + list("w.") + `) IS DISTINCT FROM (` + list("n.") + `)`
}()

// refreshWork sets a work's own fields from its editions: text, cover, authors
// and series from the source edition, narrators from all of them, and the
// earliest date any of them was added.
//
// The source is the edition an admin chose, else a matched one before an
// unmatched one, else the oldest. An edition in no library is used only when
// every one is.
func (s *Service) refreshWork(ctx context.Context, tx pgx.Tx, workID string) error {
	var sourceID, seriesTable string
	var locks []int
	err := tx.QueryRow(ctx, `
		SELECT e.content_id, CASE e.type WHEN 'audiobook' THEN 'audiobook_series' ELSE 'ebook_series' END, w.locked_fields
		FROM book_editions be
		JOIN media_items e ON e.content_id = be.edition_content_id
		JOIN media_items w ON w.content_id = be.work_content_id
		LEFT JOIN book_works bw ON bw.work_content_id = be.work_content_id
		WHERE be.work_content_id = $1
		ORDER BY `+inBookLibrarySQL("e.content_id")+` DESC,
		         (e.content_id = bw.chosen_edition_id) IS TRUE DESC,
		         `+matchedEditionSQL+` DESC, e.created_at, e.content_id
		LIMIT 1`, workID).Scan(&sourceID, &seriesTable, &locks)
	if errors.Is(err, pgx.ErrNoRows) {
		return errBooksChanged
	}
	if err != nil {
		return fmt.Errorf("choosing the source edition of work %s: %w", workID, err)
	}
	locked := func(fields ...int) bool {
		return slices.ContainsFunc(fields, func(field int) bool { return slices.Contains(locks, field) })
	}

	tag, err := tx.Exec(ctx, refreshWorkSQL, workID, sourceID)
	if err != nil {
		return fmt.Errorf("refreshing work %s from edition %s: %w", workID, sourceID, err)
	}
	if tag.RowsAffected() > 0 {
		if err := catalog.EnqueueSearchIndexUpsert(ctx, tx, workID); err != nil {
			return fmt.Errorf("queueing the search update of work %s: %w", workID, err)
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE media_items w SET created_at = first.created_at
		FROM (SELECT MIN(e.created_at) AS created_at FROM book_editions be
		      JOIN media_items e ON e.content_id = be.edition_content_id WHERE be.work_content_id = $1) first
		WHERE w.content_id = $1 AND w.created_at > first.created_at`, workID); err != nil {
		return fmt.Errorf("dating work %s: %w", workID, err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE media_item_libraries mine SET first_seen_at = first.seen
		FROM (SELECT el.media_folder_id, MIN(el.first_seen_at) AS seen FROM book_editions be
		      JOIN media_item_libraries el ON el.content_id = be.edition_content_id
		      WHERE be.work_content_id = $1 GROUP BY el.media_folder_id) first
		WHERE mine.content_id = $1 AND mine.media_folder_id = first.media_folder_id
		  AND mine.first_seen_at > first.seen`, workID); err != nil {
		return fmt.Errorf("dating work %s in its libraries: %w", workID, err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO book_works (work_content_id, source_edition_id) VALUES ($1, $2)
		ON CONFLICT (work_content_id) DO UPDATE SET source_edition_id = EXCLUDED.source_edition_id, updated_at = now()
		WHERE book_works.source_edition_id IS DISTINCT FROM EXCLUDED.source_edition_id`, workID, sourceID); err != nil {
		return fmt.Errorf("recording the source edition of work %s: %w", workID, err)
	}
	if !locked(fieldSeries) {
		if err := refreshSeries(ctx, tx, workID, sourceID, seriesTable); err != nil {
			return err
		}
	}
	// The cast and crew locks both cover a book's credits, as on an edition.
	if locked(fieldCast, fieldCrew) {
		return nil
	}
	return s.refreshPeople(ctx, tx, workID, sourceID)
}

func refreshSeries(ctx context.Context, tx pgx.Tx, workID, sourceID, seriesTable string) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO book_series (content_id, series_name, series_index)
		SELECT $1, series_name, series_index FROM `+seriesTable+` WHERE content_id = $2
		ON CONFLICT (content_id) DO UPDATE
		SET series_name = EXCLUDED.series_name, series_index = EXCLUDED.series_index, updated_at = now()
		WHERE (book_series.series_name, book_series.series_index) IS DISTINCT FROM (EXCLUDED.series_name, EXCLUDED.series_index)`,
		workID, sourceID); err != nil {
		return fmt.Errorf("refreshing the series of work %s: %w", workID, err)
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM book_series WHERE content_id = $1
		  AND NOT EXISTS (SELECT 1 FROM `+seriesTable+` WHERE content_id = $2)`, workID, sourceID); err != nil {
		return fmt.Errorf("refreshing the series of work %s: %w", workID, err)
	}
	return nil
}

// refreshPeople credits a work with its source edition's authors and with the
// narrators of every edition, the source's first.
func (s *Service) refreshPeople(ctx context.Context, tx pgx.Tx, workID, sourceID string) error {
	credits := func(query string, args ...any) ([]models.ItemPerson, error) {
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("reading the credits of work %s: %w", workID, err)
		}
		people, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (models.ItemPerson, error) {
			var p models.ItemPerson
			err := row.Scan(&p.ID, &p.Kind)
			return p, err
		})
		if err != nil {
			return nil, fmt.Errorf("reading the credits of work %s: %w", workID, err)
		}
		return people, nil
	}
	want, err := credits(`
		SELECT ip.person_id, ip.kind
		FROM book_editions be
		JOIN item_people ip ON ip.content_id = be.edition_content_id
		WHERE be.work_content_id = $1
		  AND (ip.kind = $4 OR (ip.kind = $3 AND ip.content_id = $2))
		GROUP BY ip.person_id, ip.kind
		ORDER BY ip.kind, bool_or(ip.content_id = $2) DESC, MIN(ip.sort_order), ip.person_id`,
		workID, sourceID, models.PersonKindAuthor, models.PersonKindNarrator)
	if err != nil {
		return err
	}
	have, err := credits(`
		SELECT person_id, kind FROM item_people WHERE content_id = $1 AND kind IN ($2, $3)
		ORDER BY kind, sort_order, person_id`, workID, models.PersonKindAuthor, models.PersonKindNarrator)
	if err != nil {
		return err
	}
	same := func(a, b models.ItemPerson) bool { return a.ID == b.ID && a.Kind == b.Kind }
	if slices.EqualFunc(want, have, same) {
		return nil
	}
	for i := range want {
		want[i].SortOrder = i
	}
	kinds := []models.PersonKind{models.PersonKindAuthor, models.PersonKindNarrator}
	if err := s.items.ReplacePeopleKindsTx(ctx, tx, workID, kinds, want); err != nil {
		return fmt.Errorf("crediting work %s: %w", workID, err)
	}
	return nil
}

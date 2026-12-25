package bookworks

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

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

// createWorksSQL inserts a work under each ID in $1 for the edition at the same place
// in $2, with that edition's fields: mostly it stays the only one, and nothing is
// left to refresh.
//
// 'matched' keeps works off the lists of titles waiting for a match, which read any
// other status as unfinished work.
var createWorksSQL = func() string {
	names, values := make([]string, len(workColumns)), make([]string, len(workColumns))
	for i, column := range workColumns {
		names[i], values[i] = column.name, cmp.Or(column.value, "e."+column.name)
	}
	return `
	INSERT INTO media_items (content_id, type, status, created_at, ` + strings.Join(names, ", ") + `)
	SELECT k.work, 'book', 'matched', e.created_at, ` + strings.Join(values, ", ") + `
	FROM unnest($1::text[], $2::text[]) AS k(work, edition) JOIN media_items e ON e.content_id = k.edition
	ON CONFLICT (content_id) DO NOTHING`
}()

// refreshWorksSQL copies workColumns to each work in $1 from its edition at the same
// place in $2, and dates the work by its oldest edition. It returns the works that
// changed, and writes nothing to one that has all of it.
var refreshWorksSQL = func() string {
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
	SET (` + list("") + `, created_at, updated_at) = ROW(` + list("n.") + `, n.created_at, now())
	FROM (
		SELECT w.content_id, ` + strings.Join(values, ", ") + `,
		       (SELECT MIN(any_e.created_at) FROM book_editions be
		        JOIN media_items any_e ON any_e.content_id = be.edition_content_id
		        WHERE be.work_content_id = w.content_id) AS created_at
		FROM unnest($1::text[], $2::text[]) AS k(work, source)
		JOIN media_items w ON w.content_id = k.work
		JOIN media_items e ON e.content_id = k.source
	) n
	WHERE w.content_id = n.content_id
	  AND (` + list("w.") + `, w.created_at) IS DISTINCT FROM (` + list("n.") + `, n.created_at)
	RETURNING w.content_id`
}()

// refreshed is a work with the edition that describes it now.
type refreshed struct {
	Work, Source string
	Locks        []int
}

func (r refreshed) locked(fields ...int) bool {
	return slices.ContainsFunc(fields, func(field int) bool { return slices.Contains(r.Locks, field) })
}

// worksAndSources returns the works that keep reports true for, and the source of
// each.
func worksAndSources(all []refreshed, keep func(refreshed) bool) (works, sources []string) {
	for _, r := range all {
		if keep(r) {
			works, sources = append(works, r.Work), append(sources, r.Source)
		}
	}
	return works, sources
}

// placeInOrder is the shown_order that the edition be of a book should have. The
// column's default comes after every place.
var placeInOrder = `LEAST(row_number() OVER (PARTITION BY be.work_content_id ORDER BY ` + catalog.BestEditionOrder + `), 32766)::smallint`

// refreshWorks sets the own fields of works from their editions: text, cover,
// authors and series from the source edition, and narrators from all of them.
//
// The source is the first edition in catalog.BestEditionOrder. The place of every
// edition in it is stored with the choice: queries for viewers who may not see the
// source read the next one from there.
func (s *Service) refreshWorks(ctx context.Context, tx pgx.Tx, workIDs []string) error {
	if len(workIDs) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `
		WITH ordered AS (
			SELECT be.work_content_id, be.edition_content_id, be.shown_order AS stored, `+placeInOrder+` AS place
			FROM book_editions be
			JOIN media_items edition ON edition.content_id = be.edition_content_id
			LEFT JOIN book_works bw ON bw.work_content_id = be.work_content_id
			WHERE be.work_content_id = ANY($1::text[])
		), placed AS (
			UPDATE book_editions be SET shown_order = ordered.place
			FROM ordered
			WHERE be.edition_content_id = ordered.edition_content_id AND ordered.place <> ordered.stored
		)
		SELECT ordered.work_content_id, ordered.edition_content_id, w.locked_fields
		FROM ordered
		JOIN media_items w ON w.content_id = ordered.work_content_id
		WHERE ordered.place = 1
		ORDER BY ordered.work_content_id`, workIDs)
	if err != nil {
		return fmt.Errorf("choosing the source editions of works %q: %w", workIDs, err)
	}
	all, err := pgx.CollectRows(rows, pgx.RowToStructByPos[refreshed])
	if err != nil {
		return fmt.Errorf("choosing the source editions of works %q: %w", workIDs, err)
	}
	if len(all) != len(workIDs) {
		return errBooksChanged // one has no edition any more
	}
	works, sources := worksAndSources(all, func(refreshed) bool { return true })
	rows, err = tx.Query(ctx, refreshWorksSQL, works, sources)
	if err != nil {
		return fmt.Errorf("refreshing works %q: %w", works, err)
	}
	changed, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("refreshing works %q: %w", works, err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO book_works (work_content_id, source_edition_id) SELECT * FROM unnest($1::text[], $2::text[])
		ON CONFLICT (work_content_id) DO UPDATE SET source_edition_id = EXCLUDED.source_edition_id, updated_at = now()
		WHERE book_works.source_edition_id IS DISTINCT FROM EXCLUDED.source_edition_id`, works, sources); err != nil {
		return fmt.Errorf("recording the source editions of works %q: %w", works, err)
	}
	if err := refreshSeries(ctx, tx, all); err != nil {
		return err
	}
	credited, err := s.refreshPeople(ctx, tx, all)
	if err != nil {
		return err
	}
	if err := catalog.EnqueueSearchIndexUpserts(ctx, tx, slices.Compact(slices.Sorted(slices.Values(append(changed, credited...))))); err != nil {
		return fmt.Errorf("queueing the search update of works %q: %w", works, err)
	}
	return nil
}

func refreshSeries(ctx context.Context, tx pgx.Tx, all []refreshed) error {
	works, sources := worksAndSources(all, func(r refreshed) bool { return !r.locked(fieldSeries) })
	if len(works) == 0 {
		return nil
	}
	const series = `
		SELECT k.work, s.series_name, s.series_index FROM unnest($1::text[], $2::text[]) AS k(work, source) JOIN audiobook_series s ON s.content_id = k.source
		UNION ALL
		SELECT k.work, s.series_name, s.series_index FROM unnest($1::text[], $2::text[]) AS k(work, source) JOIN ebook_series s ON s.content_id = k.source`
	if _, err := tx.Exec(ctx, `
		INSERT INTO book_series (content_id, series_name, series_index)`+series+`
		ON CONFLICT (content_id) DO UPDATE
		SET series_name = EXCLUDED.series_name, series_index = EXCLUDED.series_index, updated_at = now()
		WHERE (book_series.series_name, book_series.series_index) IS DISTINCT FROM (EXCLUDED.series_name, EXCLUDED.series_index)`,
		works, sources); err != nil {
		return fmt.Errorf("refreshing the series of works %q: %w", works, err)
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM book_series WHERE content_id = ANY($1::text[])
		  AND NOT EXISTS (SELECT 1 FROM (`+series+`) named WHERE named.work = book_series.content_id)`, works, sources); err != nil {
		return fmt.Errorf("refreshing the series of works %q: %w", works, err)
	}
	return nil
}

// refreshPeople credits works with their source edition's authors and with the
// narrators of every edition, the source's first. Another edition that is in no
// library does not count: a library that hides audiobooks names no narrators. It
// returns the works whose credits changed.
func (s *Service) refreshPeople(ctx context.Context, tx pgx.Tx, all []refreshed) (changed []string, err error) {
	// The cast and crew locks both cover a book's credits, as on an edition.
	works, sources := worksAndSources(all, func(r refreshed) bool { return !r.locked(fieldCast, fieldCrew) })
	if len(works) == 0 {
		return nil, nil
	}
	credits := func(query string, args ...any) (map[string][]models.ItemPerson, error) {
		rows, err := tx.Query(ctx, query, args...) //nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
		if err != nil {
			return nil, fmt.Errorf("reading the credits of works %q: %w", works, err)
		}
		people := make(map[string][]models.ItemPerson)
		var work string
		var p models.ItemPerson
		if _, err := pgx.ForEachRow(rows, []any{&work, &p.ID, &p.Kind}, func() error {
			p.SortOrder = len(people[work])
			people[work] = append(people[work], p)
			return nil
		}); err != nil {
			return nil, fmt.Errorf("reading the credits of works %q: %w", works, err)
		}
		return people, nil
	}
	want, err := credits(`
		SELECT k.work, ip.person_id, ip.kind
		FROM unnest($1::text[], $2::text[]) AS k(work, source)
		JOIN book_editions be ON be.work_content_id = k.work
		JOIN item_people ip ON ip.content_id = be.edition_content_id
		WHERE (ip.content_id = k.source OR (ip.kind = $4 AND `+catalog.InBooksLibraryWhere("ip.content_id")+`))
		  AND ip.kind IN ($3, $4)
		GROUP BY k.work, ip.person_id, ip.kind
		ORDER BY k.work, ip.kind, bool_or(ip.content_id = k.source) DESC, MIN(ip.sort_order), ip.person_id`,
		works, sources, models.PersonKindAuthor, models.PersonKindNarrator)
	if err != nil {
		return nil, err
	}
	have, err := credits(`
		SELECT content_id, person_id, kind FROM item_people WHERE content_id = ANY($1::text[]) AND kind IN ($2, $3)
		ORDER BY content_id, kind, sort_order, person_id`, works, models.PersonKindAuthor, models.PersonKindNarrator)
	if err != nil {
		return nil, err
	}
	same := func(a, b models.ItemPerson) bool { return a.ID == b.ID && a.Kind == b.Kind }
	differs := make(map[string][]models.ItemPerson)
	for _, work := range works {
		if !slices.EqualFunc(want[work], have[work], same) {
			differs[work], changed = want[work], append(changed, work)
		}
	}
	kinds := []models.PersonKind{models.PersonKindAuthor, models.PersonKindNarrator}
	if err := s.items.ReplacePeopleKindsOfItemsTx(ctx, tx, kinds, differs); err != nil {
		return nil, fmt.Errorf("crediting works %q: %w", changed, err)
	}
	return changed, nil
}

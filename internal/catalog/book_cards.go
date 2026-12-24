package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// CardEdition is an edition as the card or the page of its book needs it. All
// about its files is of those that are there and the viewer may have.
type CardEdition struct {
	BookEdition
	// Shown is set on the edition the viewer is shown the book's text and cover
	// from. None has it when that one is in another library.
	Shown bool
	// Playable is set when it has a file.
	Playable bool
	// DurationSeconds is an audiobook's length over its files and PageCount an
	// ebook's, 0 when they do not say.
	DurationSeconds, PageCount int
	// FileIDs are the files, for a page (PageEditions) only.
	FileIDs []int
}

// CardEditions returns the editions of each book in bookIDs that filter's viewer
// may see, in the book's order, for the cards of a list. A list from libraryIDs
// keeps to editions and files in those libraries when versions are kept to the
// library that a title is opened from (AccessFilter.ScopeFilesToLibrary).
func CardEditions(ctx context.Context, q rowQuerier, bookIDs []string, libraryIDs []int, filter AccessFilter) (map[string][]CardEdition, error) {
	return cardEditions(ctx, q, bookIDs, libraryIDs, filter, false)
}

// PageEditions is CardEditions for the pages of books and what is done there. An
// edition that is in no library any more is among them.
func PageEditions(ctx context.Context, q rowQuerier, bookIDs []string, filter AccessFilter) (map[string][]CardEdition, error) {
	return cardEditions(ctx, q, bookIDs, nil, filter, true)
}

func cardEditions(ctx context.Context, q rowQuerier, bookIDs []string, libraryIDs []int, filter AccessFilter, onPage bool) (map[string][]CardEdition, error) {
	if len(bookIDs) == 0 {
		return nil, nil
	}
	args := []any{bookIDs}
	argIdx := 2
	bind := func(value any) int {
		args = append(args, value)
		argIdx++
		return argIdx - 1
	}
	conditions := []string{"be.work_content_id = ANY($1::text[])", editionConditions(filter, !onPage, &args, &argIdx)}
	files := append([]string{"mf.content_id = edition.content_id", playableFileExists},
		shownFileAccessConditions("mf", fileShownByFormatSQL("mf", "edition.type"), filter, bind)...)
	if libraries := filter.versionLibraries(libraryIDs); len(libraries) > 0 {
		scope, none := filter.LibraryScope(libraries)
		if none {
			return nil, nil
		}
		within := bind(scope)
		conditions = append(conditions, fmt.Sprintf(`EXISTS (
			SELECT 1 FROM media_item_libraries mil
			WHERE mil.content_id = edition.content_id AND mil.media_folder_id = ANY($%d::int[]))`, within))
		files = append(files, fmt.Sprintf("mf.media_folder_id = ANY($%d::int[])", within))
	}
	fileIDs := "NULL::int[]"
	if onPage {
		fileIDs = "array_agg(mf.id)"
	}
	// An ebook's files are formats of one text, and their duration is its page
	// count.
	//nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	rows, err := q.Query(ctx, `
		SELECT be.work_content_id, edition.content_id, edition.type, (bw.source_edition_id = edition.content_id) IS TRUE,
		       files.found > 0,
		       CASE edition.type WHEN 'audiobook' THEN files.total ELSE 0 END,
		       CASE edition.type WHEN 'ebook' THEN files.longest ELSE 0 END,
		       files.ids
		FROM book_editions be
		JOIN media_items edition ON edition.content_id = be.edition_content_id
		LEFT JOIN book_works bw ON bw.work_content_id = be.work_content_id
		CROSS JOIN LATERAL (
			SELECT COUNT(*) AS found, COALESCE(SUM(GREATEST(mf.duration, 0)), 0)::int AS total,
			       COALESCE(MAX(mf.duration), 0) AS longest, `+fileIDs+` AS ids
			FROM media_files mf
			JOIN media_folders pf ON pf.id = mf.media_folder_id AND pf.enabled
			WHERE `+strings.Join(files, " AND ")+`
		) files
		WHERE `+strings.Join(conditions, " AND ")+`
		ORDER BY be.work_content_id, be.created_at, be.edition_content_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("reading the editions of books and their files: %w", err)
	}
	editions := make(map[string][]CardEdition, len(bookIDs))
	var book string
	var edition CardEdition
	if _, err := pgx.ForEachRow(rows, []any{&book, &edition.ContentID, &edition.Type, &edition.Shown, &edition.Playable, &edition.DurationSeconds, &edition.PageCount, &edition.FileIDs}, func() error {
		editions[book] = append(editions[book], edition)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("reading the editions of books and their files: %w", err)
	}
	instead, err := editionsShownInstead(ctx, q, bookIDs, filter)
	if err != nil {
		return nil, err
	}
	for book, shown := range instead {
		for i := range editions[book] {
			editions[book][i].Shown = editions[book][i].ContentID == shown
		}
	}
	return editions, nil
}

// OpenedEdition returns the edition that a button of a book opens (PlayEdition):
// one with a file, in format unless that is "". It is nil when there is none.
// lastUse holds the editions the profile ever used.
//
// Every surface asks this one which edition a book opens, so that a card, the page
// behind it and a mark on the book agree.
func OpenedEdition(editions []CardEdition, format string, lastUse map[string]time.Time) *CardEdition {
	return chooseEdition(editions, lastUse, func(edition CardEdition) bool {
		return edition.Playable && (format == "" || edition.Type == format)
	})
}

// DescribedEdition returns the edition that describes a book and that a mark on it
// changes: the one its main button opens, else what that would be if every edition
// had a file. It is nil without editions.
func DescribedEdition(editions []CardEdition, lastUse map[string]time.Time) *CardEdition {
	if opened := OpenedEdition(editions, "", lastUse); opened != nil {
		return opened
	}
	return chooseEdition(editions, lastUse, func(CardEdition) bool { return true })
}

func chooseEdition(editions []CardEdition, lastUse map[string]time.Time, among func(CardEdition) bool) *CardEdition {
	var candidates []BookEdition
	shown := ""
	for _, edition := range editions {
		if !among(edition) {
			continue
		}
		candidates = append(candidates, edition.BookEdition)
		if edition.Shown {
			shown = edition.ContentID
		}
	}
	id := PlayEdition(candidates, shown, lastUse)
	i := slices.IndexFunc(editions, func(edition CardEdition) bool { return edition.ContentID == id })
	if i < 0 {
		return nil
	}
	return &editions[i]
}

package audiobooks

import (
	"context"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanqueue"
)

// ABSAdminStore is the audiobook catalog as the Audiobookshelf admin routes
// read and clean it (abs.AdminCatalog). Callers are administrators, so it
// reads every enabled audiobook library.
type ABSAdminStore struct {
	Pool *pgxpool.Pool
	// RefreshBooks, when set, starts a refresh of the books whose editions left
	// a library, and does not wait for it.
	RefreshBooks func()
}

var _ abs.AdminCatalog = (*ABSAdminStore)(nil)

// inAudiobookLibrarySQL holds for a book (mi) listed in an enabled
// audiobook library.
const inAudiobookLibrarySQL = `EXISTS (
	SELECT 1 FROM media_item_libraries mil
	JOIN media_folders ON media_folders.id = mil.media_folder_id
	WHERE mil.content_id = mi.content_id AND ` + holdsAudiobooksSQL + ` AND media_folders.enabled)`

// ListBookGenres returns the genres of audiobooks in audiobook libraries,
// each once, in the order the books were added and then the book's genre
// order, as Audiobookshelf lists them from its book rows.
func (s *ABSAdminStore) ListBookGenres(ctx context.Context) ([]string, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT genre FROM (
			SELECT g.genre, row_number() OVER (ORDER BY mi.created_at, mi.content_id, g.pos) AS seen
			FROM media_items mi
			CROSS JOIN LATERAL unnest(mi.genres) WITH ORDINALITY AS g(genre, pos)
			WHERE mi.type = 'audiobook' AND g.genre <> '' AND `+inAudiobookLibrarySQL+`
		) occurrences
		GROUP BY genre
		ORDER BY MIN(seen)`)
	if err != nil {
		return nil, fmt.Errorf("abs admin: list genres: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// bookFieldsSelect reads abs.BookFields for the books (mi) a query picks.
var bookFieldsSelect = `
	SELECT mi.content_id, COALESCE(mi.genres, '{}'), mi.locked_fields,
	       COALESCE((SELECT array_agg(p.name ORDER BY ip.sort_order, p.id)
	                 FROM item_people ip JOIN people p ON p.id = ip.person_id
	                 WHERE ip.content_id = mi.content_id AND ip.kind = ` + narratorKind + `), '{}')
	FROM media_items mi`

var narratorKind = strconv.Itoa(int(models.PersonKindNarrator))

func (s *ABSAdminStore) bookFields(ctx context.Context, sql string, args ...any) ([]abs.BookFields, error) {
	rows, err := s.Pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (abs.BookFields, error) {
		var b abs.BookFields
		err := row.Scan(&b.ContentID, &b.Genres, &b.Locked, &b.Narrators)
		return b, err
	})
}

// BooksWithGenres returns the audiobooks in audiobook libraries carrying any
// of genres.
func (s *ABSAdminStore) BooksWithGenres(ctx context.Context, genres []string) ([]abs.BookFields, error) {
	books, err := s.bookFields(ctx, bookFieldsSelect+`
		WHERE mi.type = 'audiobook' AND mi.genres && $1::text[] AND `+inAudiobookLibrarySQL+`
		ORDER BY mi.created_at, mi.content_id`, genres)
	if err != nil {
		return nil, fmt.Errorf("abs admin: books with genres: %w", err)
	}
	return books, nil
}

// BooksWithNarrator returns the library's audiobooks crediting a narrator
// named name.
func (s *ABSAdminStore) BooksWithNarrator(ctx context.Context, libraryID int64, name string) ([]abs.BookFields, error) {
	books, err := s.bookFields(ctx, bookFieldsSelect+`
		WHERE mi.type = 'audiobook'
		  AND EXISTS (SELECT 1 FROM media_item_libraries mil WHERE mil.content_id = mi.content_id AND mil.media_folder_id = $1)
		  AND EXISTS (SELECT 1 FROM item_people ip JOIN people p ON p.id = ip.person_id
		              WHERE ip.content_id = mi.content_id AND ip.kind = `+narratorKind+` AND p.name = $2)
		ORDER BY mi.created_at, mi.content_id`, libraryID, name)
	if err != nil {
		return nil, fmt.Errorf("abs admin: books with narrator: %w", err)
	}
	return books, nil
}

// RemoveIssueBooks takes the library's books that list as issues (no
// present file in the library, the ABS issues filter) out of the library
// through Silo's membership reconciliation: a book with no present file
// there loses its membership, and one left with no membership and no file
// rows is deleted. Files on disk are never touched.
func (s *ABSAdminStore) RemoveIssueBooks(ctx context.Context, libraryID int64) (int, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT mil.content_id
		FROM media_item_libraries mil
		JOIN media_items mi ON mi.content_id = mil.content_id AND mi.type = 'audiobook'
		WHERE mil.media_folder_id = $1
		  AND NOT EXISTS (SELECT 1 FROM audiobook_item_file_stats fs
		                  WHERE fs.content_id = mil.content_id AND fs.media_folder_id = $1)`, libraryID)
	if err != nil {
		return 0, fmt.Errorf("abs admin: list issue books: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, fmt.Errorf("abs admin: list issue books: %w", err)
	}
	removed, _, _, err := catalog.NewLibraryItemRepository(s.Pool).ReconcileRelinkedItems(ctx, int(libraryID), ids)
	if err != nil {
		return 0, fmt.Errorf("abs admin: remove issue books: %w", err)
	}
	if removed > 0 && s.RefreshBooks != nil {
		s.RefreshBooks()
	}
	return removed, nil
}

// ListActiveScans returns the accepted and running library scans, oldest
// request first.
func (s *ABSAdminStore) ListActiveScans(ctx context.Context) ([]abs.ActiveScan, error) {
	runs, err := scanqueue.NewRepository(s.Pool).ListActive(ctx)
	if err != nil {
		return nil, fmt.Errorf("abs admin: list scans: %w", err)
	}
	out := make([]abs.ActiveScan, 0, len(runs))
	for _, run := range runs {
		started := run.RequestedAt
		if run.StartedAt != nil {
			started = *run.StartedAt
		}
		out = append(out, abs.ActiveScan{ID: run.ID, LibraryID: int64(run.MediaFolderID), StartedAt: started})
	}
	return out, nil
}

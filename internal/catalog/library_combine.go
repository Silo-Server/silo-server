package catalog

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Two books libraries can be combined into one (internal/librarycombine). This
// file holds what other packages need to know about that, and what the combine
// needs from the repositories here.

// ErrLibraryCombining refuses a change to a library while it is being combined
// with another.
var ErrLibraryCombining = errors.New("the library is being combined with another")

// IsLibraryCombining reports that a write was refused for that reason, by
// CheckNotCombining or by the database (refuse_change_of_combining_library).
func IsLibraryCombining(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return errors.Is(err, ErrLibraryCombining) || ok && pgErr.Code == "SL409"
}

// CombiningSQL is true for a library that is being combined with another, or
// was when the server stopped. Its files and books are then partly in one and
// partly in the other, so nothing may scan or refresh either. The database
// itself refuses edits.
func CombiningSQL(libraryIDExpr string) string {
	return `EXISTS (SELECT 1 FROM library_combines combining
		WHERE combining.finished_at IS NULL
		  AND ` + libraryIDExpr + ` IN (combining.source_library_id, combining.target_library_id))`
}

// CheckNotCombining returns ErrLibraryCombining for such a library.
func CheckNotCombining(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, libraryID int) error {
	var combining bool
	if err := q.QueryRow(ctx, `SELECT `+CombiningSQL("$1::int"), libraryID).Scan(&combining); err != nil {
		return fmt.Errorf("checking whether library %d is being combined: %w", libraryID, err)
	}
	if combining {
		return ErrLibraryCombining
	}
	return nil
}

// MoveCollectionToLibraryTx points a collection at another library. When that
// one has a collection with its slug, the moved one gets the first free
// "<slug>-<n>".
func MoveCollectionToLibraryTx(ctx context.Context, tx pgx.Tx, collectionID, slug string, libraryID int) error {
	return moveCollectionToLibrary(ctx, tx, collectionID, slug, []int32{int32(libraryID)}) //nolint:gosec // G115: a library ID is an int4 key
}

// NoteFoldersChanged drops this server's cached library rows, after a change
// that did not go through FolderRepository.
func NoteFoldersChanged() { folderReadRevision.Add(1) }

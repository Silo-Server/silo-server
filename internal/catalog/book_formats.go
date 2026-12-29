package catalog

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/librarykind"
)

// A books library holds audiobooks, ebooks, or both (media_folders.book_formats).
// Switching a format off moves the library memberships of its books from
// media_item_libraries to book_format_hidden_items; switching it on moves them
// back. Every catalog list reads media_item_libraries, so the books leave the
// lists, search and counts at once. Reads by ID apply notHiddenByBookFormatSQL,
// through ApplyItemAccess.
// No file, item or progress row changes, and no file is read. A database
// trigger diverts memberships that a scan in progress still inserts.

// LibraryMembershipsWithHidden is a subquery of every library membership,
// including the hidden ones. Use it to decide which libraries own an item, for
// a deletion or for who may edit the item: hiding a book does not end its
// library's claim on it.
const LibraryMembershipsWithHidden = `(
	SELECT content_id, media_folder_id, first_seen_at FROM media_item_libraries
	UNION ALL
	SELECT content_id, media_folder_id, first_seen_at FROM book_format_hidden_items
)`

// HidesFormatSQL is the rule for what a books library hides: it is true for a
// media_folders row, aliased library, that does not show books of the type the
// expression itemType names.
func HidesFormatSQL(library, itemType string) string {
	return fmt.Sprintf(`(%[1]s.type = 'books' AND cardinality(%[1]s.book_formats) = 1
		AND %[2]s = CASE %[1]s.book_formats[1] WHEN 'audiobook' THEN 'ebook' ELSE 'audiobook' END)`, library, itemType)
}

// FileHiddenByFormatSQL is true for a media_files row, aliased file, whose own
// library hides books of its item's type. Such a file is not offered, played,
// read or downloaded, though another library may show the same book with files
// of its own. The one-format libraries are read once per query, so the files
// of every other library cost no lookup.
func FileHiddenByFormatSQL(file string) string {
	return `(` + file + `.media_folder_id = ANY (ARRAY(
			SELECT id FROM media_folders WHERE type = 'books' AND cardinality(book_formats) = 1))
		AND EXISTS (SELECT 1 FROM media_folders file_library, media_items file_item
			WHERE file_library.id = ` + file + `.media_folder_id AND file_item.content_id = ` + file + `.content_id
			  AND ` + HidesFormatSQL("file_library", "file_item.type") + `))`
}

// fileShownByFormatSQL is NOT FileHiddenByFormatSQL for a query that knows the
// format of the file's book, an audiobook or an ebook: the expression format. The
// libraries that hide each are read once.
func fileShownByFormatSQL(file, format string) string {
	hiding := func(format string) string {
		return "ARRAY(SELECT hiding.id FROM media_folders hiding WHERE " + HidesFormatSQL("hiding", "'"+format+"'") + ")"
	}
	return file + ".media_folder_id <> ALL (CASE " + format + " WHEN '" + librarykind.FormatAudiobook + "' THEN " +
		hiding(librarykind.FormatAudiobook) + " ELSE " + hiding(librarykind.FormatEbook) + " END)"
}

// ErrFormatNotShown reports that a library is not, or no longer, a books
// library that shows a format. A scan of the format then has nothing to do.
var ErrFormatNotShown = errors.New("the library does not show books of this format")

// LockShownFormatTx returns ErrFormatNotShown unless the library is a books
// library that shows the format, and keeps it one until the transaction ends:
// a change of type or formats locks the row FOR UPDATE, which this waits for
// and then blocks. A scan calls it before it writes or removes a book, since
// the library may have changed after the scan began.
func LockShownFormatTx(ctx context.Context, tx pgx.Tx, folderID int, format string) error {
	var shown bool
	err := tx.QueryRow(ctx, `SELECT type = 'books' AND $2 = ANY (book_formats) FROM media_folders WHERE id = $1 FOR KEY SHARE`,
		folderID, format).Scan(&shown)
	switch {
	case errors.Is(err, pgx.ErrNoRows), err == nil && !shown:
		return ErrFormatNotShown
	case err != nil:
		return fmt.Errorf("reading book formats of folder %d: %w", folderID, err)
	}
	return nil
}

// ApplyBookFormatsTx moves the folder's memberships to match its stored type
// and formats. The caller holds the folder row FOR UPDATE.
func ApplyBookFormatsTx(ctx context.Context, tx pgx.Tx, folderID int) error {
	if _, err := tx.Exec(ctx, `
		WITH hidden AS (
			DELETE FROM media_item_libraries mil
			USING media_folders f, media_items mi
			WHERE mil.media_folder_id = $1 AND f.id = $1
			  AND f.type = 'books' AND cardinality(f.book_formats) < 2
			  AND mi.content_id = mil.content_id
			  AND mi.type IN ('audiobook', 'ebook') AND mi.type <> ALL (f.book_formats)
			RETURNING mil.content_id, mil.media_folder_id, mil.first_seen_at
		)
		INSERT INTO book_format_hidden_items (content_id, media_folder_id, first_seen_at)
		SELECT content_id, media_folder_id, first_seen_at FROM hidden
		ON CONFLICT (content_id, media_folder_id) DO NOTHING
	`, folderID); err != nil {
		return fmt.Errorf("hiding books of a switched-off format: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		WITH shown AS (
			DELETE FROM book_format_hidden_items hidden
			USING media_folders f, media_items mi
			WHERE hidden.media_folder_id = $1 AND f.id = $1
			  AND mi.content_id = hidden.content_id
			  AND (f.type <> 'books' OR mi.type = ANY (f.book_formats))
			RETURNING hidden.content_id, hidden.media_folder_id, hidden.first_seen_at
		)
		INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at)
		SELECT content_id, media_folder_id, first_seen_at FROM shown
		ON CONFLICT (content_id, media_folder_id) DO NOTHING
	`, folderID); err != nil {
		return fmt.Errorf("showing books of a switched-on format: %w", err)
	}
	return nil
}

// notHiddenByBookFormatSQL is false for an item that every library holding it
// hides because its format is switched off, and for a book whose editions are
// all hidden so. A viewer with library limits needs no such check, since those
// already demand a visible membership; for everyone else a read by ID would
// otherwise still open the book.
func notHiddenByBookFormatSQL(contentIDExpr string) string {
	return itemShownByFormatSQL(contentIDExpr) + " AND " + bookShownByFormatSQL(contentIDExpr)
}

// itemShownByFormatSQL is notHiddenByBookFormatSQL for an item that is not a
// book: an edition has hidden memberships of its own.
func itemShownByFormatSQL(contentIDExpr string) string {
	return `NOT EXISTS (
		SELECT 1 FROM book_format_hidden_items hidden
		WHERE hidden.content_id = ` + contentIDExpr + `
		  AND NOT EXISTS (SELECT 1 FROM media_item_libraries shown WHERE shown.content_id = hidden.content_id)
	)`
}

// bookShownByFormatSQL is notHiddenByBookFormatSQL for a book, and true for any
// other item. It starts from the hidden editions, of which most servers have
// none.
func bookShownByFormatSQL(contentIDExpr string) string {
	return `NOT EXISTS (
		SELECT 1 FROM book_editions be
		JOIN book_format_hidden_items hidden_edition ON hidden_edition.content_id = be.edition_content_id
		WHERE be.work_content_id = ` + contentIDExpr + `
		  AND NOT EXISTS (SELECT 1 FROM book_editions other
			WHERE other.work_content_id = be.work_content_id AND ` + itemShownByFormatSQL("other.edition_content_id") + `)
	)`
}

// ErrBooksTypeNeedsEmptyFolder refuses a change to or from the books type for
// a library that holds a file or an item, hidden ones included.
var ErrBooksTypeNeedsEmptyFolder = errors.New("a library that holds files cannot change to or from the books type")

// LockFolderForUpdateTx locks the library's row for a change of its type or
// formats and reports whether the library is enabled. The lock waits for the
// files and memberships a scan is storing, which lock the row FOR KEY SHARE,
// and keeps new ones out until the change commits. Books are read by their
// own scanners, which do not clean up after the video scanner or the reverse,
// so a newType that crosses to or from books needs an empty library.
func LockFolderForUpdateTx(ctx context.Context, tx pgx.Tx, id int, newType *string) (enabled bool, err error) {
	var oldType string
	err = tx.QueryRow(ctx, `SELECT type, enabled FROM media_folders WHERE id = $1 FOR UPDATE`, id).Scan(&oldType, &enabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrFolderNotFound
	}
	if err != nil {
		return false, fmt.Errorf("locking folder %d: %w", id, err)
	}
	if newType == nil || librarykind.IsBooks(oldType) == librarykind.IsBooks(*newType) {
		return enabled, nil
	}
	var holds bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM media_files WHERE media_folder_id = $1)
		    OR EXISTS (SELECT 1 FROM `+LibraryMembershipsWithHidden+` held WHERE held.media_folder_id = $1)`, id).Scan(&holds); err != nil {
		return false, fmt.Errorf("checking whether folder %d is empty: %w", id, err)
	}
	if holds {
		return false, ErrBooksTypeNeedsEmptyFolder
	}
	return enabled, nil
}

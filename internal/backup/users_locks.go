package backup

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/backup/userdata"
	"github.com/Silo-Server/silo-server/internal/catalog/reattribute"
)

// prepareImport takes every data type's locks for the documents an import is
// about to write, after the caller took the account locks
// (pgstore.LockAccountForImport) and before any data row. Both import
// entrypoints, a selective restore's account and a profile import, use it,
// so they take locks in the one order userdata.Preparer documents.
func prepareImport(ctx context.Context, tx pgx.Tx, docs map[string][]userdata.Prepared) error {
	return userdata.PrepareAll(ctx, tx, userDataTypes, docs)
}

// lockImportedBooks locks the books and editions that an import's documents
// name, all at once and before the first data row, as every writer of several
// favorites, ratings or collection entries does (reattribute.LockBookState).
// The types lock their own again, which then takes nothing new.
func lockImportedBooks(ctx context.Context, tx pgx.Tx, items *itemResolver) error {
	_, err := reattribute.LockBookState(ctx, tx, items.localIDs())
	return err
}

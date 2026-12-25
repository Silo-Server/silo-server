package main

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// A server that kept its user data in SQLite must not start on the empty
// PostgreSQL tables, while new servers and PostgreSQL ones start as before.
func TestCheckUserStoreBackendDB(t *testing.T) {
	db := newOldSchemaDatabaseWithoutTools(t)
	ctx := t.Context()

	empty, err := pgxpool.New(ctx, db.newDatabase())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(empty.Close)
	if err := checkUserStoreBackend(ctx, empty); err != nil {
		t.Errorf("new database: %v", err)
	}

	for _, tc := range []struct {
		name, sql string
		want      error
	}{
		{"PostgreSQL", `UPDATE server_settings SET value = 'postgres' WHERE key = 'userdb.backend'`, nil},
		{"SQLite", `UPDATE server_settings SET value = 'sqlite' WHERE key = 'userdb.backend'`, errSQLiteUserStore},
		{"not stored", `DELETE FROM server_settings WHERE key = 'userdb.backend'`, nil},
	} {
		if tag, err := db.pool.Exec(ctx, tc.sql); err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("%s: changed %d rows, %v", tc.name, tag.RowsAffected(), err)
		}
		if err := checkUserStoreBackend(ctx, db.pool); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, err, tc.want)
		}
	}
}

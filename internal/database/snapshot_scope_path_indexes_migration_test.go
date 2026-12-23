package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

// goose records the snapshot scope index migration only after its last
// statement, so a run that stopped there runs again. Each direction must
// recover an index an interrupted build left invalid and, on a retry, keep the
// index it already built rather than drop it and leave the table without one
// while it is rebuilt.
func TestSnapshotScopePathIndexesMigrationRetriesKeepTheBuiltIndexesPostgres(t *testing.T) {
	lab := newSnapshotIndexLab(t)
	ctx := t.Context()
	// An earlier attempt stopped mid-build of the first pattern index.
	lab.failBuild(snapshotScopePathIndexes[0].name, snapshotScopePathIndexes[0].table)

	if err := buildSnapshotScopePathIndexes(ctx, lab.db, lab.schema); err != nil {
		t.Fatal(err)
	}
	built := lab.requirePatterns("up")
	lab.requireGone("up", groupLocationsPlainIndex)
	if err := buildSnapshotScopePathIndexes(ctx, lab.db, lab.schema); err != nil {
		t.Fatal(err)
	}
	for name, oid := range lab.requirePatterns("up retry") {
		if built[name] != oid {
			t.Fatalf("up retry rebuilt %s that the first run built", name)
		}
	}
	lab.requireGone("up retry", groupLocationsPlainIndex)

	// An earlier attempt of the down direction stopped mid-build of the plain index.
	lab.failBuild(groupLocationsPlainIndex, "media_group_locations")
	if err := dropSnapshotScopePathIndexes(ctx, lab.db, lab.schema); err != nil {
		t.Fatal(err)
	}
	plain := lab.requirePlain("down")
	for _, pattern := range snapshotScopePathIndexes {
		lab.requireGone("down", pattern.name)
	}
	if err := dropSnapshotScopePathIndexes(ctx, lab.db, lab.schema); err != nil {
		t.Fatal(err)
	}
	if lab.requirePlain("down retry") != plain {
		t.Fatal("down retry rebuilt the plain index the first run built")
	}
}

// snapshotIndexLab is a scratch schema holding the three tables the migration
// indexes and the plain group-locations index it replaces.
type snapshotIndexLab struct {
	t      *testing.T
	db     *sql.DB
	schema string
}

type snapshotIndexState struct {
	oid        uint32
	valid      bool
	definition string
}

func newSnapshotIndexLab(t *testing.T) *snapshotIndexLab {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	db := stdlib.OpenDB(*config)
	t.Cleanup(func() { _ = db.Close() })
	lab := &snapshotIndexLab{t: t, db: db, schema: fmt.Sprintf("snapshot_scope_indexes_%d", time.Now().UnixNano())}
	lab.exec("CREATE SCHEMA " + lab.schema)
	t.Cleanup(func() {
		if _, err := db.ExecContext(context.Background(), "DROP SCHEMA "+lab.schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	// Two rows per table share a media_folder_id, so a unique build over it
	// fails and leaves an invalid index behind, as an interrupted build does.
	for _, index := range snapshotScopePathIndexes {
		lab.exec(fmt.Sprintf("CREATE TABLE %s.%s (media_folder_id integer NOT NULL, %s text NOT NULL)", lab.schema, index.table, index.column))
		lab.exec(fmt.Sprintf("INSERT INTO %s.%s VALUES (1, '/a'), (1, '/b')", lab.schema, index.table))
	}
	lab.exec("CREATE INDEX " + groupLocationsPlainIndex + " ON " + lab.schema + "." + groupLocationsPlainColumns)
	return lab
}

func (l *snapshotIndexLab) exec(query string) {
	l.t.Helper()
	if _, err := l.db.ExecContext(l.t.Context(), query); err != nil {
		l.t.Fatal(err)
	}
}

// failBuild leaves an invalid index named name on table: a unique build over a
// column with duplicates fails after it created the index.
func (l *snapshotIndexLab) failBuild(name, table string) {
	l.t.Helper()
	_, err := l.db.ExecContext(l.t.Context(), "CREATE UNIQUE INDEX CONCURRENTLY "+name+" ON "+l.schema+"."+table+" (media_folder_id)")
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != "23505" {
		l.t.Fatalf("expected failed concurrent build of %s, got %v", name, err)
	}
}

func (l *snapshotIndexLab) lookup(name string) snapshotIndexState {
	l.t.Helper()
	var got snapshotIndexState
	if err := l.db.QueryRowContext(l.t.Context(), `SELECT coalesce(to_regclass($1)::oid, 0),
		coalesce((SELECT indisvalid FROM pg_index WHERE indexrelid = to_regclass($1)), false),
		coalesce(pg_get_indexdef(to_regclass($1)), '')`, l.schema+"."+name).Scan(&got.oid, &got.valid, &got.definition); err != nil {
		l.t.Fatal(err)
	}
	return got
}

// requirePatterns requires every pattern index to be valid and returns their OIDs.
func (l *snapshotIndexLab) requirePatterns(step string) map[string]uint32 {
	l.t.Helper()
	oids := make(map[string]uint32, len(snapshotScopePathIndexes))
	for _, want := range snapshotScopePathIndexes {
		got := l.lookup(want.name)
		columns := "(media_folder_id, " + want.column + " text_pattern_ops)"
		if !got.valid || !strings.HasPrefix(got.definition, "CREATE INDEX") || !strings.Contains(got.definition, columns) {
			l.t.Fatalf("%s: %s = %+v, want a valid index %s", step, want.name, got, columns)
		}
		oids[want.name] = got.oid
	}
	return oids
}

// requirePlain requires the plain group-locations index to be valid and returns its OID.
func (l *snapshotIndexLab) requirePlain(step string) uint32 {
	l.t.Helper()
	got := l.lookup(groupLocationsPlainIndex)
	columns := "(media_folder_id, observed_root_path)"
	if !got.valid || !strings.HasPrefix(got.definition, "CREATE INDEX") || !strings.Contains(got.definition, columns) || strings.Contains(got.definition, "text_pattern_ops") {
		l.t.Fatalf("%s: %s = %+v, want a valid plain index %s", step, groupLocationsPlainIndex, got, columns)
	}
	return got.oid
}

func (l *snapshotIndexLab) requireGone(step, name string) {
	l.t.Helper()
	if l.lookup(name).oid != 0 {
		l.t.Fatalf("%s: %s still exists", step, name)
	}
}

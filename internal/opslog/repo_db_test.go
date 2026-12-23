package opslog

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// A row cap keeps the newest rows, and rows tied at the cutoff timestamp are
// deleted together, so the survivors do not depend on how ties are ordered. Of
// five rows with the 3rd and 4th tied and the 5th older, a cap of 3 leaves the
// two strictly newer rows.
//
// The test also stops a second failure the plan pin cannot see: pruneByRowCap
// skips the cap when the cutoff query fails (cleanup.go), and the plan pin
// binds no arguments. A wrong placeholder number or argument order in
// cutoffQuery would stop row-cap pruning with only a warning in the log; this
// test then sees nothing deleted.
func TestRowCapKeepsNewestRowsAcrossTimestampTieDB(t *testing.T) {
	pool := testPool(t)
	ctx := t.Context()
	component := fmt.Sprintf("cutoff-tie-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM operational_logs WHERE component = $1`, component)
	})

	// Positions 0 and 1 are strictly newest, 2 and 3 share one timestamp, 4 is
	// strictly older.
	base := time.Now().UTC().Truncate(time.Second)
	offsets := []time.Duration{time.Hour, 2 * time.Hour, 3 * time.Hour, 3 * time.Hour, 4 * time.Hour}
	ids := make([]int64, len(offsets))
	for position, offset := range offsets {
		err := pool.QueryRow(ctx, `
			INSERT INTO operational_logs ("timestamp", level, component, message)
			VALUES ($1, 'info', $2, 'tie fixture') RETURNING id`,
			base.Add(-offset), component).Scan(&ids[position])
		if err != nil {
			t.Fatalf("insert position %d: %v", position, err)
		}
	}

	pruneByRowCap(ctx, pool, 3, component, "info")

	rows, err := pool.Query(ctx, `SELECT id FROM operational_logs WHERE component = $1 ORDER BY id`, component)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		t.Fatal(err)
	}
	want := []int64{ids[0], ids[1]}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("surviving ids = %v, want the ids of positions 0 and 1 = %v (all ids by position: %v)", got, want, ids)
	}
}

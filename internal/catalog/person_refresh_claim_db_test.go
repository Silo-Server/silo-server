package catalog

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// peopleOnlyPool connects to a schema with empty copies of the tables a claim
// reads: a claim picks from the whole table, so people other tests left behind
// would take part.
func peopleOnlyPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := "people_claim_" + uuid.NewString()
	quoted := pgx.Identifier{schema}.Sanitize()
	cfg.ConnConfig.RuntimeParams["search_path"] = quoted
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = pool.Exec(ctx, `DROP SCHEMA IF EXISTS `+quoted+` CASCADE`)
		pool.Close()
	})
	if _, err := pool.Exec(t.Context(), `CREATE SCHEMA `+quoted+`;
		CREATE TABLE people (LIKE public.people INCLUDING ALL);
		CREATE TABLE item_people (LIKE public.item_people INCLUDING ALL)`); err != nil {
		t.Fatal(err)
	}
	return pool
}

// During a long scan a server claims one batch every ten minutes while more
// new people arrive than a batch holds. Everyone who was waiting before must
// still be claimed, within a number of batches that depends on how many wait
// and not on how many keep arriving, and the new cast must keep most of the
// batch.
func TestPeopleRefreshReachesWaitingPeopleUnderSteadyArrivalsDB(t *testing.T) {
	pool := peopleOnlyPool(t)
	ctx := t.Context()
	repo := NewPersonRepository(pool)

	// Four of each kind wait, and a batch of ten reserves two places for each
	// kind, so two batches reach them all.
	const (
		waitingEach = 4
		batch       = 10
		batches     = 2
	)
	waiting := make(map[int64]string)
	next := int64(1)
	add := func(kind string, count int, attemptedAt, outcome, dueAt string) {
		t.Helper()
		for range count {
			if _, err := pool.Exec(ctx, fmt.Sprintf(`
				INSERT INTO people (id, name, tmdb_id, metadata_refresh_attempted_at, metadata_refresh_outcome, metadata_refresh_due_at)
				VALUES ($1, 'Example Person', $1::bigint::text, %s, %s, %s)`, attemptedAt, outcome, dueAt), next); err != nil {
				t.Fatal(err)
			}
			if kind != "" {
				waiting[next] = kind
			}
			next++
		}
	}
	add("never looked up", waitingEach, "NULL", "NULL", "NULL")
	add("retry after a failure", waitingEach/2, "now() - interval '2 hours'", "'failed'", "now() - interval '1 hour'")
	add("claim nobody finished", waitingEach/2, "NULL", "NULL", "now() - interval '1 minute'")
	add("attempt without an outcome", waitingEach, "now() - interval '8 days'", "NULL", "NULL")

	for range batches {
		add("", 2*batch, "NULL", "NULL", "NULL")
		newest := next - 1
		ids, err := repo.ClaimRefreshCandidates(ctx, batch)
		if err != nil {
			t.Fatal(err)
		}
		if len(ids) != batch {
			t.Fatalf("claimed %d people, want a full batch of %d", len(ids), batch)
		}
		for want := newest; want > newest-4; want-- {
			if !slices.Contains(ids, want) {
				t.Errorf("batch %v leaves out person %d, one of the four newest", ids, want)
			}
		}
		for _, id := range ids {
			delete(waiting, id)
		}
	}
	for id, kind := range waiting {
		t.Errorf("person %d (%s) is still waiting after %d batches", id, kind, batches)
	}
}

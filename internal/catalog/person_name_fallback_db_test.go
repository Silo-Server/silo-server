package catalog

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/models"
)

// TestPersonNameFallbackKeepsNamesakesApartPostgres covers the name fallback
// that FindOrCreate and BatchFindOrCreate use when no stored TMDB or IMDb ID
// matches. Two people who share a name but carry different provider IDs are
// different people; a shared provider ID, or no IDs on either side, still
// resolves to the stored person.
func TestPersonNameFallbackKeepsNamesakesApartPostgres(t *testing.T) {
	pool := collectionSortTestPool(t)
	ctx := t.Context()
	repo := NewPersonRepository(pool)
	suffix := uuid.NewString()
	name := "Namesake " + suffix
	placeholderName := "Placeholder " + suffix
	var ids []int64
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = pool.Exec(cleanup, `DELETE FROM people WHERE id = ANY($1)`, ids)
	})
	findOrCreate := func(p models.Person) int64 {
		t.Helper()
		id, err := repo.FindOrCreate(ctx, p)
		if err != nil {
			t.Fatalf("FindOrCreate(%+v): %v", p, err)
		}
		ids = append(ids, id)
		return id
	}

	stored := findOrCreate(models.Person{Name: name, TmdbID: "tmdb-a-" + suffix, TvdbID: "tvdb-a-" + suffix})

	if got := findOrCreate(models.Person{Name: name, TmdbID: "tmdb-b-" + suffix}); got == stored {
		t.Fatalf("FindOrCreate merged a namesake with another TMDB ID into person %d", stored)
	}
	batch, err := repo.BatchFindOrCreate(ctx, []models.Person{{Name: name, ImdbID: "nm-c-" + suffix}})
	if err != nil {
		t.Fatalf("BatchFindOrCreate: %v", err)
	}
	ids = append(ids, batch...)
	if len(batch) != 1 || batch[0] == 0 || batch[0] == stored {
		t.Fatalf("BatchFindOrCreate = %v, want a new person apart from %d", batch, stored)
	}

	if got := findOrCreate(models.Person{Name: name, TvdbID: "tvdb-a-" + suffix}); got != stored {
		t.Fatalf("FindOrCreate with the stored TVDB ID = %d, want person %d", got, stored)
	}

	placeholder := findOrCreate(models.Person{Name: placeholderName})
	if got := findOrCreate(models.Person{Name: placeholderName}); got != placeholder {
		t.Fatalf("a second name-only credit = %d, want the name-only person %d", got, placeholder)
	}
}

// TestPersonEnrichmentSkipsHeldProviderIDsPostgres covers a credit that names a
// TMDB or IMDb ID its person may not take: another person holds it, another
// person in the batch would take it too, or another writer takes it between the
// lookup and the write. Only that ID is left out, the write succeeds, and each
// credit still resolves to the same person.
func TestPersonEnrichmentSkipsHeldProviderIDsPostgres(t *testing.T) {
	pool := collectionSortTestPool(t)
	ctx := t.Context()
	repo := NewPersonRepository(pool)
	suffix := uuid.NewString()
	var ids []int64
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = pool.Exec(cleanup, `DELETE FROM people WHERE id = ANY($1)`, ids)
	})
	id := func(value string) string { return value + "-" + suffix }
	batch := func(what string, people ...models.Person) []int64 {
		t.Helper()
		got, err := repo.BatchFindOrCreate(ctx, people)
		if err != nil {
			t.Fatalf("BatchFindOrCreate, %s: %v", what, err)
		}
		ids = append(ids, got...)
		return got
	}
	assertStored := func(personID int64, tmdbID, imdbID, bio string) {
		t.Helper()
		got, err := repo.Get(ctx, personID)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.TmdbID != tmdbID || got.ImdbID != imdbID || got.Bio != bio {
			t.Errorf("person %q = tmdb %q imdb %q bio %q, want tmdb %q imdb %q bio %q",
				got.Name, got.TmdbID, got.ImdbID, got.Bio, tmdbID, imdbID, bio)
		}
	}

	// One actor held twice, one row per provider, and people with gaps to fill.
	actor, other := id("Actor"), id("Other")
	seeded := batch("seeding",
		models.Person{Name: actor, TmdbID: id("tmdb-actor")},
		models.Person{Name: actor, ImdbID: id("nm-actor")},
		models.Person{Name: other, TmdbID: id("tmdb-other")},
		models.Person{Name: id("Twin A"), TmdbID: id("tmdb-twin-a")},
		models.Person{Name: id("Twin B"), TmdbID: id("tmdb-twin-b")},
		models.Person{Name: id("Raced"), TmdbID: id("tmdb-raced")},
		models.Person{Name: id("Twin C"), ImdbID: id("nm-twin-c")},
		models.Person{Name: id("Twin D"), ImdbID: id("nm-twin-d")},
	)
	byTMDB, byIMDb, second, twinA, twinB, raced := seeded[0], seeded[1], seeded[2], seeded[3], seeded[4], seeded[5]
	twinC, twinD := seeded[6], seeded[7]
	both := models.Person{Name: actor, TmdbID: id("tmdb-actor"), ImdbID: id("nm-actor"), Bio: "actor bio"}
	secondCredit := models.Person{Name: other, TmdbID: id("tmdb-other"), ImdbID: id("nm-other"), Bio: "other bio"}
	// The same person under another spelling: their two credits count once.
	alias := secondCredit
	alias.Name = id("Other alias")

	if got := batch("an ID another person holds", both, secondCredit, alias); !slices.Equal(got, []int64{byTMDB, second, second}) {
		t.Fatalf("BatchFindOrCreate = %v, want [%d %d %d]", got, byTMDB, second, second)
	}
	assertStored(byTMDB, id("tmdb-actor"), "", "actor bio")
	assertStored(byIMDb, "", id("nm-actor"), "")
	assertStored(second, id("tmdb-other"), id("nm-other"), "other bio")

	single := both
	single.Birthplace = "Lisbon"
	got, err := repo.FindOrCreate(ctx, single)
	if err != nil || got != byTMDB {
		t.Fatalf("FindOrCreate = %d, %v, want person %d", got, err, byTMDB)
	}
	assertStored(byTMDB, id("tmdb-actor"), "", "actor bio")
	if person, err := repo.Get(ctx, byTMDB); err != nil || person.Birthplace != "Lisbon" {
		t.Errorf("FindOrCreate left the birthplace unfilled: %+v, %v", person, err)
	}

	twins := batch("two people wanting one free ID, per provider",
		models.Person{Name: id("Twin A"), TmdbID: id("tmdb-twin-a"), ImdbID: id("nm-twins"), Bio: "a bio"},
		models.Person{Name: id("Twin B"), TmdbID: id("tmdb-twin-b"), ImdbID: id("nm-twins"), Bio: "b bio"},
		models.Person{Name: id("Twin C"), TmdbID: id("tmdb-twins"), ImdbID: id("nm-twin-c"), Bio: "c bio"},
		models.Person{Name: id("Twin D"), TmdbID: id("tmdb-twins"), ImdbID: id("nm-twin-d"), Bio: "d bio"},
	)
	if !slices.Equal(twins, []int64{twinA, twinB, twinC, twinD}) {
		t.Fatalf("BatchFindOrCreate = %v, want [%d %d %d %d]", twins, twinA, twinB, twinC, twinD)
	}
	assertStored(twinA, id("tmdb-twin-a"), "", "a bio")
	assertStored(twinB, id("tmdb-twin-b"), "", "b bio")
	assertStored(twinC, "", id("nm-twin-c"), "c bio")
	assertStored(twinD, "", id("nm-twin-d"), "d bio")

	// Another writer takes a free ID between the lookup and the write.
	holderID, racedIDs, err := batchBehindUncommittedWriter(t, repo,
		models.Person{Name: id("Holder"), ImdbID: id("nm-raced")},
		models.Person{Name: id("Raced"), TmdbID: id("tmdb-raced"), ImdbID: id("nm-raced"), Bio: "raced bio"})
	ids = append(ids, holderID)
	if err != nil {
		t.Fatalf("BatchFindOrCreate after another writer took the ID: %v", err)
	}
	if !slices.Equal(racedIDs, []int64{raced}) {
		t.Fatalf("BatchFindOrCreate = %v, want [%d]", racedIDs, raced)
	}
	assertStored(raced, id("tmdb-raced"), "", "raced bio")
}

// batchBehindUncommittedWriter runs BatchFindOrCreate on credit while another
// transaction holds an uncommitted insert of other, so the batch's lookups
// cannot see it and a write that takes one of its IDs waits on the unique
// index. Once the batch is blocked there, other is committed. It returns
// other's person ID and the batch's result.
func batchBehindUncommittedWriter(t *testing.T, repo *PersonRepository, other, credit models.Person) (int64, []int64, error) {
	t.Helper()
	ctx := t.Context()
	holder, err := repo.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin other writer: %v", err)
	}
	defer func() { _ = holder.Rollback(context.Background()) }()
	var holderPID int
	if err := holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
		t.Fatalf("other writer pid: %v", err)
	}
	holderID, err := insertPerson(ctx, holder, other)
	if err != nil {
		t.Fatalf("other writer insert: %v", err)
	}
	type result struct {
		ids []int64
		err error
	}
	done := make(chan result, 1)
	go func() {
		got, err := repo.BatchFindOrCreate(ctx, []models.Person{credit})
		done <- result{got, err}
	}()
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for blocked := false; !blocked; {
		if err := repo.pool.QueryRow(waitCtx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, holderPID).Scan(&blocked); err != nil {
			t.Fatalf("waiting for the write to block on the other writer: %v", err)
		}
		select {
		case r := <-done:
			t.Fatalf("BatchFindOrCreate finished (%v, %v) before the other writer committed", r.ids, r.err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatalf("commit other writer: %v", err)
	}
	r := <-done
	return holderID, r.ids, r.err
}

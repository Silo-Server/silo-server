package catalog

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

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

// TestPersonSaveKeepsConflictingPeopleApartPostgres covers credits whose IDs
// name different people: they never resolve onto one row, an ID two new people
// name goes to neither, and a credit that carries its person's id stays there.
func TestPersonSaveKeepsConflictingPeopleApartPostgres(t *testing.T) {
	pool := collectionSortTestPool(t)
	ctx := t.Context()
	repo := NewPersonRepository(pool)
	suffix := uuid.NewString()
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = pool.Exec(cleanup, `DELETE FROM people WHERE name LIKE '%' || $1`, suffix)
	})
	id := func(value string) string { return value + " " + suffix }
	batch := func(what string, people ...models.Person) []int64 {
		t.Helper()
		got, err := repo.BatchFindOrCreate(ctx, people)
		if err != nil {
			t.Fatalf("BatchFindOrCreate, %s: %v", what, err)
		}
		return got
	}
	assertIDs := func(personID int64, tmdbID, imdbID string) {
		t.Helper()
		got, err := repo.Get(ctx, personID)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.TmdbID != tmdbID || got.ImdbID != imdbID {
			t.Errorf("person %q = tmdb %q imdb %q, want tmdb %q imdb %q", got.Name, got.TmdbID, got.ImdbID, tmdbID, imdbID)
		}
	}

	chris := id("Chris")
	stored := batch("seeding an IMDb-only person", models.Person{Name: chris, ImdbID: id("nm-chris")})[0]
	two := batch("two TMDB people naming one IMDb ID",
		models.Person{Name: chris, TmdbID: id("tmdb-first"), ImdbID: id("nm-chris")},
		models.Person{Name: chris, TmdbID: id("tmdb-second"), ImdbID: id("nm-chris")},
	)
	if two[0] != stored || two[1] == stored {
		t.Fatalf("BatchFindOrCreate = %v, want the first on person %d and the second apart", two, stored)
	}
	assertIDs(stored, id("tmdb-first"), id("nm-chris"))
	assertIDs(two[1], id("tmdb-second"), "")

	third, err := repo.FindOrCreate(ctx, models.Person{Name: chris, TmdbID: id("tmdb-third"), ImdbID: id("nm-chris")})
	if err != nil || third == stored || third == two[1] {
		t.Fatalf("FindOrCreate = %d, %v, want a third person apart from %d and %d", third, err, stored, two[1])
	}
	assertIDs(third, id("tmdb-third"), "")

	created := batch("two new people naming one IMDb ID",
		models.Person{Name: id("Dana"), TmdbID: id("tmdb-dana"), ImdbID: id("nm-shared")},
		models.Person{Name: id("Eli"), TmdbID: id("tmdb-eli"), ImdbID: id("nm-shared")},
	)
	if created[0] == created[1] {
		t.Fatalf("BatchFindOrCreate = %v, want two people", created)
	}
	assertIDs(created[0], id("tmdb-dana"), "")
	assertIDs(created[1], id("tmdb-eli"), "")

	hal := batch("seeding a TMDB-only person", models.Person{Name: id("Hal"), TmdbID: id("tmdb-hal")})[0]
	contested := batch("a stored and a new person both gaining one IMDb ID",
		models.Person{Name: id("Hal"), TmdbID: id("tmdb-hal"), ImdbID: id("nm-contested")},
		models.Person{Name: id("Ivy"), TmdbID: id("tmdb-ivy"), ImdbID: id("nm-contested")},
		models.Person{Name: id("Jo"), ImdbID: id("nm-contested")},
	)
	if contested[0] != hal || contested[1] == hal || contested[2] == hal || contested[2] == contested[1] {
		t.Fatalf("BatchFindOrCreate = %v, want person %d, then two others apart", contested, hal)
	}
	assertIDs(hal, id("tmdb-hal"), "")
	assertIDs(contested[1], id("tmdb-ivy"), "")
	assertIDs(contested[2], "", "")

	fay := batch("namesakes within one batch",
		models.Person{Name: id("Fay"), TvdbID: id("tvdb-fay")},
		models.Person{Name: id("Fay"), TvdbID: id("tvdb-other-fay")},
		models.Person{Name: id("Fay"), TvdbID: id("tvdb-fay"), PlexGUID: id("plex-fay")},
	)
	if fay[0] == fay[1] || fay[0] != fay[2] {
		t.Fatalf("BatchFindOrCreate = %v, want the first and third on one person and the second apart", fay)
	}

	// Two rows share a TVDB ID, and a kept credit names the newer one.
	older := batch("seeding the older namesake", models.Person{Name: id("Gil"), TvdbID: id("tvdb-gil")})[0]
	newer := batch("seeding the newer namesake", models.Person{Name: id("Gil"), TmdbID: id("tmdb-gil")})[0]
	if _, err := pool.Exec(ctx, `UPDATE people SET tvdb_id = $2 WHERE id = $1`, newer, id("tvdb-gil")); err != nil {
		t.Fatalf("share the TVDB ID: %v", err)
	}
	kept := batch("a kept credit", models.Person{ID: newer, Name: id("Gil"), TvdbID: id("tvdb-gil")})
	if older == newer || !slices.Equal(kept, []int64{newer}) {
		t.Fatalf("BatchFindOrCreate = %v, want the credit's own person %d, not %d", kept, newer, older)
	}

	checkCreditOrder(t, repo, suffix)
	checkLostIDRaces(t, repo, suffix)
	checkLostSharedIDs(t, repo, suffix)
}

// TestPersonBatchConcurrentNameLockedPostgres covers parallel batches creating
// the same people who have no TMDB or IMDb ID, naming them in opposite orders:
// every batch ends on one row per person, with no duplicate and no deadlock.
func TestPersonBatchConcurrentNameLockedPostgres(t *testing.T) {
	config := collectionSortTestPool(t).Config()
	// The lookup must see the preceding lock holder's insert even when the
	// connection default would keep a snapshot taken before the lock wait.
	config.ConnConfig.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	ctx := t.Context()
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	repo := NewPersonRepository(pool)
	suffix := uuid.NewString()
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = pool.Exec(cleanup, `DELETE FROM people WHERE name LIKE '%' || $1`, suffix)
	})

	const rounds, workers = 20, 8
	for round := range rounds {
		first := models.Person{Name: fmt.Sprintf("Crossed A %d %s", round, suffix)}
		second := models.Person{Name: fmt.Sprintf("Crossed B %d %s", round, suffix), TvdbID: fmt.Sprintf("tvdb-%d-%s", round, suffix)}
		start := make(chan struct{})
		ids := make([][]int64, workers)
		errs := make([]error, workers)
		var wg sync.WaitGroup
		for w := range workers {
			wg.Go(func() {
				<-start
				credits := []models.Person{first, second}
				if w%2 == 1 {
					credits = []models.Person{second, first}
				}
				ids[w], errs[w] = repo.BatchFindOrCreate(ctx, credits)
				if w%2 == 1 {
					slices.Reverse(ids[w])
				}
			})
		}
		close(start)
		wg.Wait()
		for w, err := range errs {
			if err != nil {
				t.Fatalf("round %d worker %d: BatchFindOrCreate: %v", round, w, err)
			}
		}
		var rows int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM people WHERE name = ANY($1)`, []string{first.Name, second.Name}).Scan(&rows); err != nil {
			t.Fatalf("count people: %v", err)
		}
		if rows != 2 || slices.ContainsFunc(ids, func(got []int64) bool { return !slices.Equal(got, ids[0]) }) {
			t.Fatalf("round %d: %d people rows, ids %v; want the same two people for every batch", round, rows, ids)
		}
	}

	// A writer holding the name lock gives a TMDB namesake the TVDB ID that a
	// waiting batch carries: the batch decides on the row the lock shows it.
	locked := "Locked " + suffix
	namesake, err := repo.FindOrCreate(ctx, models.Person{Name: locked, TmdbID: "tmdb " + suffix})
	if err != nil {
		t.Fatalf("seed the namesake: %v", err)
	}
	got, err := behindUncommittedWriter(t, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, personNameLockSQL, locked); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE people SET tvdb_id = $2 WHERE id = $1`, namesake, "tvdb "+suffix)
		return err
	}, func() ([]int64, error) {
		return repo.BatchFindOrCreate(ctx, []models.Person{{Name: locked, TvdbID: "tvdb " + suffix}})
	})
	if err != nil || !slices.Equal(got, []int64{namesake}) {
		t.Fatalf("BatchFindOrCreate = %v, %v, want person %d, given the TVDB ID while the batch waited", got, err, namesake)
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
	var holderID int64
	ids, err := behindUncommittedWriter(t, repo.pool, func(holder pgx.Tx) (err error) {
		holderID, err = insertPerson(ctx, holder, other)
		return err
	}, func() ([]int64, error) { return repo.BatchFindOrCreate(ctx, []models.Person{credit}) })
	return holderID, ids, err
}

// behindUncommittedWriter runs save while another transaction holds what write
// did, uncommitted, so save cannot see it and has to wait for it. Once save is
// blocked there, the other transaction commits.
func behindUncommittedWriter(t *testing.T, pool *pgxpool.Pool, write func(pgx.Tx) error, save func() ([]int64, error)) ([]int64, error) {
	t.Helper()
	ctx := t.Context()
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin other writer: %v", err)
	}
	defer func() { _ = holder.Rollback(context.Background()) }()
	var holderPID int
	if err := holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
		t.Fatalf("other writer pid: %v", err)
	}
	if err := write(holder); err != nil {
		t.Fatalf("other writer: %v", err)
	}
	type result struct {
		ids []int64
		err error
	}
	done := make(chan result, 1)
	go func() {
		got, err := save()
		done <- result{got, err}
	}()
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for blocked := false; !blocked; {
		if err := pool.QueryRow(waitCtx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, holderPID).Scan(&blocked); err != nil {
			t.Fatalf("waiting for the write to block on the other writer: %v", err)
		}
		select {
		case r := <-done:
			t.Fatalf("the save finished (%v, %v) before the other writer committed", r.ids, r.err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatalf("commit other writer: %v", err)
	}
	r := <-done
	return r.ids, r.err
}

// checkLostIDRaces covers another writer filling a person's TMDB ID between a
// save's lookup and its write. A credit naming another TMDB ID writes nothing
// to that person and resolves elsewhere; one naming the same ID stays on them.
func checkLostIDRaces(t *testing.T, repo *PersonRepository, suffix string) {
	t.Helper()
	ctx := t.Context()
	saves := map[string]func(models.Person) ([]int64, error){
		"FindOrCreate": func(p models.Person) ([]int64, error) {
			got, err := repo.FindOrCreate(ctx, p)
			return []int64{got}, err
		},
		"BatchFindOrCreate": func(p models.Person) ([]int64, error) {
			return repo.BatchFindOrCreate(ctx, []models.Person{p})
		},
	}
	for how, save := range saves {
		for _, agreed := range []bool{false, true} {
			name := fmt.Sprintf("Race %s %t %s", how, agreed, suffix)
			stored, err := repo.FindOrCreate(ctx, models.Person{Name: name, ImdbID: "nm " + name})
			if err != nil {
				t.Fatalf("seed %s: %v", name, err)
			}
			credit := models.Person{Name: name, TmdbID: "tmdb mine " + name, ImdbID: "nm " + name, Bio: "credit bio"}
			theirs := "tmdb theirs " + name
			if agreed {
				theirs = credit.TmdbID
			}
			got, err := behindUncommittedWriter(t, repo.pool, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `UPDATE people SET tmdb_id = $2 WHERE id = $1`, stored, theirs)
				return err
			}, func() ([]int64, error) { return save(credit) })
			if err != nil || len(got) != 1 {
				t.Fatalf("%s behind another writer = %v, %v", how, got, err)
			}
			if agreed {
				if got[0] != stored {
					t.Errorf("%s: the credit the other writer agreed with = person %d, want %d", how, got[0], stored)
				}
				continue
			}
			if got[0] == stored {
				t.Errorf("%s: the credit with another TMDB ID resolved to person %d", how, stored)
			}
			person, err := repo.Get(ctx, stored)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if person.TmdbID != theirs || person.Bio != "" {
				t.Errorf("%s: person %d = tmdb %q bio %q, want nothing from the losing credit", how, stored, person.TmdbID, person.Bio)
			}
		}
	}
}

// checkCreditOrder covers an actor named by one ID, a director by another and
// a writer by both: they are one person in whichever order they come, both for
// IDs a unique index guards and for the others.
func checkCreditOrder(t *testing.T, repo *PersonRepository, suffix string) {
	t.Helper()
	for i, order := range [][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}} {
		name := fmt.Sprintf("Order %d %s", i, suffix)
		other := "Unindexed " + name
		for _, credits := range [][3]models.Person{
			{{Name: name, TmdbID: "tmdb " + name}, {Name: name, ImdbID: "nm " + name},
				{Name: name, TmdbID: "tmdb " + name, ImdbID: "nm " + name}},
			{{Name: other, TvdbID: "tvdb " + name}, {Name: other, PlexGUID: "plex " + name},
				{Name: other, TvdbID: "tvdb " + name, PlexGUID: "plex " + name}},
		} {
			got, err := repo.BatchFindOrCreate(t.Context(), []models.Person{credits[order[0]], credits[order[1]], credits[order[2]]})
			if err != nil {
				t.Fatalf("BatchFindOrCreate, credit order %v: %v", order, err)
			}
			person, err := repo.Get(t.Context(), got[0])
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			both := credits[2]
			if got[1] != got[0] || got[2] != got[0] || person.TmdbID != both.TmdbID || person.ImdbID != both.ImdbID ||
				person.TvdbID != both.TvdbID || person.PlexGUID != both.PlexGUID {
				t.Errorf("credit order %v = people %v, the first %+v; want one person with both IDs", order, got, person)
			}
		}
	}
}

// checkLostSharedIDs covers a credit that matches a person only on an IMDb ID
// another credit would give them, when they do not get that ID: two people
// claim it, or another writer takes it first. The credit, bio included, must
// not stay with the person who lost the ID.
func checkLostSharedIDs(t *testing.T, repo *PersonRepository, suffix string) {
	t.Helper()
	ctx := t.Context()
	id := func(value string) string { return value + " shared " + suffix }
	create := func(p models.Person) int64 {
		t.Helper()
		got, err := repo.FindOrCreate(ctx, p)
		if err != nil {
			t.Fatalf("seed %s: %v", p.Name, err)
		}
		return got
	}

	older := create(models.Person{Name: id("Kim"), TmdbID: id("tmdb-1"), TvdbID: id("tvdb-1")})
	newer := create(models.Person{Name: id("Kim"), TmdbID: id("tmdb-2"), TvdbID: id("tvdb-2")})
	got, err := repo.BatchFindOrCreate(ctx, []models.Person{
		{Name: id("Kim"), TmdbID: id("tmdb-1"), ImdbID: id("nm-both")},
		{Name: id("Kim"), TmdbID: id("tmdb-2"), ImdbID: id("nm-both")},
		{Name: id("Kim"), TvdbID: id("tvdb-2"), ImdbID: id("nm-both")},
	})
	if err != nil || !slices.Equal(got, []int64{older, newer, newer}) {
		t.Errorf("credits of two stored people naming one IMDb ID = %v, %v; want %v", got, err, []int64{older, newer, newer})
	}

	// The second claim on the IMDb ID comes from a credit matched by name.
	jo := create(models.Person{Name: id("Jo"), TmdbID: id("tmdb-3"), TvdbID: id("tvdb-3")})
	got, err = repo.BatchFindOrCreate(ctx, []models.Person{
		{Name: id("Kim"), TmdbID: id("tmdb-1"), ImdbID: id("nm-late")},
		{Name: id("Jo"), TvdbID: id("tvdb-3"), ImdbID: id("nm-late")},
		{Name: id("Kim"), TvdbID: id("tvdb-2"), ImdbID: id("nm-late")},
	})
	if err != nil || !slices.Equal(got, []int64{older, jo, newer}) {
		t.Errorf("credits naming one IMDb ID, one matched by name = %v, %v; want %v", got, err, []int64{older, jo, newer})
	}

	// Another writer gives the person a different IMDb ID.
	pat := create(models.Person{Name: id("Pat"), TmdbID: id("tmdb-pat")})
	got, err = behindUncommittedWriter(t, repo.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE people SET imdb_id = $2 WHERE id = $1`, pat, id("nm-theirs"))
		return err
	}, func() ([]int64, error) {
		return repo.BatchFindOrCreate(ctx, []models.Person{
			{Name: id("Pat"), TmdbID: id("tmdb-pat"), ImdbID: id("nm-pat")},
			{Name: id("Alias"), ImdbID: id("nm-pat"), Bio: "alias bio"},
		})
	})
	if err != nil || got[0] != pat || got[1] == pat {
		t.Errorf("credits = %v, %v; want the second apart from person %d, who has another IMDb ID", got, err, pat)
	}
	if person, err := repo.Get(ctx, pat); err != nil || person.Bio != "" {
		t.Errorf("person %d = %+v, %v; want no bio from the other credit", pat, person, err)
	}

	// Another writer creates the person from their IMDb ID alone: every credit
	// that names one of their ids still ends on that row.
	var sam int64
	got, err = behindUncommittedWriter(t, repo.pool, func(tx pgx.Tx) (err error) {
		sam, err = insertPerson(ctx, tx, models.Person{Name: id("Sam"), ImdbID: id("nm-sam")})
		return err
	}, func() ([]int64, error) {
		return repo.BatchFindOrCreate(ctx, []models.Person{
			{Name: id("Sam"), TmdbID: id("tmdb-sam"), TvdbID: id("tvdb-sam")},
			{Name: id("Sam"), TmdbID: id("tmdb-sam"), ImdbID: id("nm-sam")},
			{Name: id("Sam"), ImdbID: id("nm-sam")},
		})
	})
	if err != nil || !slices.Equal(got, []int64{sam, sam, sam}) {
		t.Errorf("one person's credits behind a writer who created them = %v, %v; want all on %d", got, err, sam)
	}

	for _, isStored := range []bool{true, false} {
		name := func(value string) string { return fmt.Sprintf("%s %t", id(value), isStored) }
		if isStored {
			create(models.Person{Name: name("Lee"), TmdbID: name("tmdb-lee")})
		}
		var rival int64
		got, err := behindUncommittedWriter(t, repo.pool, func(tx pgx.Tx) (err error) {
			rival, err = insertPerson(ctx, tx, models.Person{Name: name("Max"), TmdbID: name("tmdb-max"), ImdbID: name("nm")})
			return err
		}, func() ([]int64, error) {
			return repo.BatchFindOrCreate(ctx, []models.Person{
				{Name: name("Lee"), TmdbID: name("tmdb-lee"), ImdbID: name("nm")},
				{Name: name("Alias"), ImdbID: name("nm"), Bio: "alias bio"},
			})
		})
		if err != nil || got[0] == rival || got[1] != rival {
			t.Errorf("stored %t: credits = %v, %v; want the second on person %d, who took its IMDb ID", isStored, got, err, rival)
			continue
		}
		person, err := repo.Get(ctx, got[0])
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if person.Bio != "" || person.ImdbID != "" {
			t.Errorf("stored %t: the person who lost the ID = imdb %q bio %q, want neither", isStored, person.ImdbID, person.Bio)
		}
	}
}

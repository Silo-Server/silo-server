package audiobooks

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Renaming an author to another author's name moves their books onto that
// author only when their provider IDs do not conflict; otherwise the author
// is renamed where they are. A rename takes its books before any credit, and
// its lock on an author lets a new credit name them.
func TestABSAuthorRenameMergesOnlyCompatiblePeopleDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	run := time.Now().UnixNano()
	unique := func(value string) string { return fmt.Sprintf("%s %d", value, run) }
	book := fmt.Sprintf("abs-rename-%d", run)
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id = $1`, book)
		_, _ = pool.Exec(bg, `DELETE FROM people WHERE name LIKE '%' || $1`, strconv.FormatInt(run, 10))
	})
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title) VALUES ($1, 'audiobook', 'Renamed Authors')`, book); err != nil {
		t.Fatal(err)
	}
	items, people := catalog.NewItemRepository(pool), catalog.NewPersonRepository(pool)
	editor := &ABSCatalogEditor{Pool: pool, Items: items, People: people}

	// The namesakes with a conflicting ID are older than the compatible one,
	// so taking the first author of a name would merge into them.
	var authors []int64
	var credits []models.ItemPerson
	for i, p := range []models.Person{
		{Name: unique("Renaming"), TmdbID: unique("tmdb-renaming")},
		{Name: unique("Taken"), TmdbID: unique("tmdb-taken")},
		{Name: unique("Shared"), TmdbID: unique("tmdb-shared")},
		{Name: unique("Shared")},
	} {
		id, err := people.FindOrCreate(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		authors = append(authors, id)
		credits = append(credits, models.ItemPerson{Person: models.Person{ID: id}, Kind: models.PersonKindAuthor, SortOrder: i})
	}
	if err := items.ReplacePeople(ctx, book, credits); err != nil {
		t.Fatal(err)
	}
	renaming, compatible := authors[0], authors[3]
	sortName := func() (got string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT sort_name FROM people WHERE id = $1`, renaming).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	before := sortName()
	got, merged, err := editor.RenameAuthor(ctx, strconv.FormatInt(renaming, 10), unique("Taken"))
	if err != nil || merged || got != strconv.FormatInt(renaming, 10) {
		t.Fatalf("rename onto a conflicting namesake = %s, merged %v, %v; want person %d renamed", got, merged, err, renaming)
	}
	if after := sortName(); after != before {
		t.Errorf("sort_name = %q, want it left as %q", after, before)
	}

	got, merged, err = editor.RenameAuthor(ctx, strconv.FormatInt(renaming, 10), unique("Shared"))
	if err != nil || !merged || got != strconv.FormatInt(compatible, 10) {
		t.Fatalf("rename onto two namesakes = %s, merged %v, %v; want a merge into person %d", got, merged, err, compatible)
	}

	// A merge waits for a listed book before it holds a credit, so the writer
	// that has the book can still remove one.
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.Background()) }()
	var holderPID int
	if err := holder.QueryRow(ctx, `SELECT pg_backend_pid() FROM media_items WHERE content_id = $1 FOR UPDATE`, book).Scan(&holderPID); err != nil {
		t.Fatal(err)
	}
	var into string
	renamed := make(chan error, 1)
	go func() {
		var err error
		into, _, err = editor.RenameAuthor(ctx, got, unique("Taken"))
		renamed <- err
	}()
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for blocked := false; !blocked; {
		if err := pool.QueryRow(waitCtx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, holderPID).Scan(&blocked); err != nil {
			t.Fatalf("waiting for the rename to block on the book: %v", err)
		}
		select {
		case err := <-renamed:
			t.Fatalf("the rename finished (%v) while the book was locked", err)
		case <-tick.C:
		}
	}
	_, deleteErr := holder.Exec(ctx, `DELETE FROM item_people WHERE content_id = $1 AND person_id = $2`, book, compatible)
	commitErr := holder.Commit(ctx)
	if renameErr := <-renamed; deleteErr != nil || commitErr != nil || renameErr != nil || into != strconv.FormatInt(authors[1], 10) {
		t.Fatalf("credit removed beside a merge: delete %v, commit %v, rename into %q, %v; want a merge into person %d", deleteErr, commitErr, into, renameErr, authors[1])
	}

	// The merge left the first author uncredited. A rename of them finishes
	// while a new credit that names them is still uncommitted.
	crediting, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = crediting.Rollback(context.Background()) }()
	if _, err := crediting.Exec(ctx, `INSERT INTO item_people (id, content_id, person_id, kind) VALUES ($1, $2, $3, $4)`, run, book, renaming, authorKind); err != nil {
		t.Fatal(err)
	}
	renameCtx, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	if _, _, err := editor.RenameAuthor(renameCtx, strconv.FormatInt(renaming, 10), unique("Unclaimed")); err != nil {
		t.Fatalf("rename beside an uncommitted credit: %v", err)
	}
}

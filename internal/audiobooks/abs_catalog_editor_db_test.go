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
// is renamed where they are.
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
}

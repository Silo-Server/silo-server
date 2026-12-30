package catalog

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// Replacing some credit kinds leaves an item's other kinds as they are, so a
// match that supplies only authors keeps the stored narrators.
func TestReplacePeopleDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := context.Background()
	stamp := time.Now().UnixNano()
	contentID := fmt.Sprintf("credits-replace-%d", stamp)
	batchEquivExec(t, pool, `INSERT INTO media_items(content_id,type,title) VALUES($1,'movie','Synthetic title')`, contentID)
	ids := []int64{stamp % 1e15, stamp%1e15 + 1, stamp%1e15 + 2}
	batchEquivExec(t, pool, `INSERT INTO people(id,name) SELECT id, 'Synthetic Person ' || id FROM unnest($1::bigint[]) id`, ids)
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id = $1`, contentID)
		batchEquivExec(t, pool, `DELETE FROM people WHERE id = ANY($1)`, ids)
	})
	repo := NewItemRepository(pool)
	credit := func(id int64, kind models.PersonKind) models.ItemPerson {
		return models.ItemPerson{Person: models.Person{ID: id}, Kind: kind}
	}
	if err := repo.ReplacePeople(ctx, contentID, []models.ItemPerson{
		credit(ids[0], models.PersonKindActor), credit(ids[1], models.PersonKindDirector),
	}); err != nil {
		t.Fatal(err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := repo.ReplacePeopleKindsTx(ctx, tx, contentID, []models.PersonKind{models.PersonKindActor}, []models.ItemPerson{
		credit(ids[2], models.PersonKindActor),
	}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	people, err := repo.GetPeople(ctx, contentID)
	if err != nil {
		t.Fatal(err)
	}
	var got []int64
	for _, p := range people {
		got = append(got, p.ID)
	}
	slices.Sort(got)
	if want := []int64{ids[1], ids[2]}; !slices.Equal(got, want) {
		t.Fatalf("credits after replacing the actors = %v, want the new actor and the stored director %v", got, want)
	}
}

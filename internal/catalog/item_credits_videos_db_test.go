package catalog

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

func seedCreditsVideosItem(t *testing.T, pool *pgxpool.Pool, prefix string) (string, []int64) {
	t.Helper()
	ctx := context.Background()
	stamp := time.Now().UnixNano()
	contentID := fmt.Sprintf("%s-%d", prefix, stamp)
	if _, err := pool.Exec(ctx, `INSERT INTO media_items(content_id,type,title) VALUES($1,'movie','Synthetic title')`, contentID); err != nil {
		t.Fatal(err)
	}
	personIDs := []int64{stamp % 1e15, stamp%1e15 + 1, stamp%1e15 + 2}
	for i, id := range personIDs {
		if _, err := pool.Exec(ctx, `INSERT INTO people(id,name) VALUES($1,$2)`, id, fmt.Sprintf("Synthetic Person %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, contentID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM people WHERE id = ANY($1)`, personIDs)
	})
	return contentID, personIDs
}

// The one-statement credit replacement keeps the delete-then-insert contract:
// the replaced kinds end up exactly the new set, other kinds stay, duplicates
// collapse, and a credit still named keeps its row.
func TestReplacePeopleDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := context.Background()
	contentID, ids := seedCreditsVideosItem(t, pool, "credits-replace")
	repo := NewItemRepository(pool)

	credit := func(id int64, kind models.PersonKind, character string, order int) models.ItemPerson {
		return models.ItemPerson{Person: models.Person{ID: id}, Kind: kind, Character: character, SortOrder: order}
	}
	type row struct {
		PersonID  int64
		Kind      int
		Character string
		SortOrder int
	}
	list := func() ([]row, map[row]int64) {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT id, person_id, kind, character, sort_order FROM item_people WHERE content_id = $1 ORDER BY kind, sort_order, person_id`, contentID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []row
		rowIDs := map[row]int64{}
		for rows.Next() {
			var r row
			var id int64
			if err := rows.Scan(&id, &r.PersonID, &r.Kind, &r.Character, &r.SortOrder); err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
			rowIDs[r] = id
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out, rowIDs
	}

	if err := repo.ReplacePeople(ctx, contentID, []models.ItemPerson{
		credit(ids[0], models.PersonKindActor, "Hero", 0),
		credit(ids[1], models.PersonKindActor, "Villain", 1),
		credit(ids[1], models.PersonKindActor, "Villain", 1),
		credit(ids[2], models.PersonKindDirector, "", 0),
	}); err != nil {
		t.Fatal(err)
	}
	got, firstIDs := list()
	want := []row{
		{ids[0], int(models.PersonKindActor), "Hero", 0},
		{ids[1], int(models.PersonKindActor), "Villain", 1},
		{ids[2], int(models.PersonKindDirector), "", 0},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("after first replace:\n got %v\nwant %v", got, want)
	}

	// Replace only the actors: Villain moves up, Hero goes, the director stays.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := repo.ReplacePeopleKindsTx(ctx, tx, contentID, []models.PersonKind{models.PersonKindActor}, []models.ItemPerson{
		credit(ids[1], models.PersonKindActor, "Villain", 0),
	}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ = list()
	want = []row{
		{ids[1], int(models.PersonKindActor), "Villain", 0},
		{ids[2], int(models.PersonKindDirector), "", 0},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("after actor replace:\n got %v\nwant %v", got, want)
	}

	// The director, named again, keeps its row.
	if err := repo.ReplacePeople(ctx, contentID, []models.ItemPerson{credit(ids[2], models.PersonKindDirector, "", 0)}); err != nil {
		t.Fatal(err)
	}
	got, rowIDs := list()
	if len(got) != 1 || rowIDs[got[0]] != firstIDs[got[0]] {
		t.Fatalf("director credit was rewritten or others kept: %v", got)
	}

	if err := repo.ReplacePeople(ctx, contentID, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := list(); len(got) != 0 {
		t.Fatalf("empty replace kept %v", got)
	}
}

// The one-statement video replacement stores exactly the new set, numbers it
// after duplicates are dropped, and leaves an unchanged video's row alone.
func TestReplaceVideosDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := context.Background()
	contentID, _ := seedCreditsVideosItem(t, pool, "videos-replace")
	repo := NewVideoRepository(pool)
	published := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	video := func(key, name string) models.ItemVideo {
		return models.ItemVideo{Provider: "tmdb", ProviderKey: key, Kind: "trailer", Site: "youtube", SiteKey: "yt-" + key, Name: name, PublishedAt: &published}
	}
	type row struct {
		Key, Name string
		Order     int
	}
	list := func() []row {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT provider_key, name, sort_order FROM item_videos WHERE content_id = $1 ORDER BY sort_order`, contentID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.Key, &r.Name, &r.Order); err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	updatedAt := func(key string) time.Time {
		t.Helper()
		var ts time.Time
		if err := pool.QueryRow(ctx, `SELECT updated_at FROM item_videos WHERE content_id = $1 AND provider_key = $2`, contentID, key).Scan(&ts); err != nil {
			t.Fatal(err)
		}
		return ts
	}

	if err := repo.ReplaceByContentID(ctx, contentID, []models.ItemVideo{video("a", "A"), video("a", "A again"), video("b", "B")}); err != nil {
		t.Fatal(err)
	}
	if got, want := list(), []row{{"a", "A", 0}, {"b", "B", 1}}; !slices.Equal(got, want) {
		t.Fatalf("after first replace:\n got %v\nwant %v", got, want)
	}

	before := updatedAt("b")
	if err := repo.ReplaceByContentID(ctx, contentID, []models.ItemVideo{video("c", "C"), video("b", "B")}); err != nil {
		t.Fatal(err)
	}
	if got, want := list(), []row{{"c", "C", 0}, {"b", "B", 1}}; !slices.Equal(got, want) {
		t.Fatalf("after second replace:\n got %v\nwant %v", got, want)
	}
	if after := updatedAt("b"); !after.Equal(before) {
		t.Fatalf("unchanged video was rewritten: updated_at %v -> %v", before, after)
	}

	if err := repo.ReplaceByContentID(ctx, contentID, nil); err != nil {
		t.Fatal(err)
	}
	if got := list(); len(got) != 0 {
		t.Fatalf("empty replace kept %v", got)
	}
}

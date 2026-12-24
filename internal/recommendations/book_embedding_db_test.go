package recommendations

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/recommendations/embeddings"
)

// The embedding job builds a book's text in Go and checks it for changes in
// SQL. If the two differ, every run sends every book to the paid embedding API
// again. A linked edition is embedded through its book, not a second time.
func TestBookEmbeddingTextMatchesItsSQLPostgres(t *testing.T) {
	pool := newEngineTestPool(t)
	repo := NewRepo(pool)
	ctx := t.Context()
	tag := fmt.Sprintf("book-embedding-%d", time.Now().UnixNano())
	workID, editionID, model := tag+"-work", tag+"-edition", tag
	author, narrator := time.Now().UnixNano(), time.Now().UnixNano()+1
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, tag+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM people WHERE id = ANY($1)`, []int64{author, narrator})
	})
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items (content_id, type, title, status, year, genres, overview) VALUES
			($1, 'book', 'The Long Road', 'matched', 1999, '{Fantasy}', 'A walk.'), ($2, 'audiobook', 'The Long Road', 'matched', 0, '{}', '')`, []any{workID, editionID}},
		{`INSERT INTO people (id, name, sort_name) VALUES ($1, 'Ada Marsh', ''), ($2, 'Nell Reed', '')`, []any{author, narrator}},
		{`INSERT INTO item_people (id, content_id, person_id, kind) VALUES ($2, $1, $2, 7), ($3, $1, $3, 8)`, []any{workID, author, narrator}},
		{`INSERT INTO book_editions (edition_content_id, work_content_id, link_source) VALUES ($1, $2, 'single')`, []any{editionID, workID}},
	} {
		if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}
	pending := func() []string {
		t.Helper()
		ids, err := repo.ItemsNeedingEmbedding(ctx, model, tag, 2)
		if err != nil {
			t.Fatal(err)
		}
		var mine []string
		for _, id := range ids {
			if id == workID || id == editionID {
				mine = append(mine, id)
			}
		}
		return mine
	}
	if got := pending(); len(got) != 1 || got[0] != workID {
		t.Fatalf("items to embed = %q, want the book and not its edition", got)
	}
	text := embeddings.BuildEmbeddingText(&models.MediaItem{
		Type: "book", Title: "The Long Road", Year: 1999, Genres: []string{"Fantasy"}, Overview: "A walk.",
		People: []models.ItemPerson{
			{Person: models.Person{ID: author, Name: "Ada Marsh"}, Kind: models.PersonKindAuthor},
			{Person: models.Person{ID: narrator, Name: "Nell Reed"}, Kind: models.PersonKindNarrator},
		},
	})
	if want := "Fantasy book about A walk.. The Long Road (1999). Written by Ada Marsh. Narrated by Nell Reed"; text != want {
		t.Fatalf("text = %q, want %q", text, want)
	}
	if err := repo.UpsertEmbedding(ctx, workID, make([]float32, 3072), model, text); err != nil {
		t.Fatal(err)
	}
	stale, err := repo.ListEmbeddingTextCandidates(ctx, "", model, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(stale) != 0 {
		t.Fatalf("the stored text reads as changed: %+v", stale)
	}
}

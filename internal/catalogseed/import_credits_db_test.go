package catalogseed

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestReplayImportCreditsDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	item := fmt.Sprintf("seed-cast-%d", time.Now().UnixNano())
	empty := item + "-empty"
	if _, err := tx.Exec(ctx, `INSERT INTO media_items (content_id, type, title) VALUES ($1,'movie','First'),($2,'movie','Second')`, item, empty); err != nil {
		t.Fatal(err)
	}
	svc := NewService(db, nil, nil)
	replace := func(people ...PersonRecord) {
		t.Helper()
		var result ImportResult
		if err := svc.replacePeople(ctx, tx, people, map[string]bool{item: true, empty: true}, ConflictModeOverwrite, &result); err != nil {
			t.Fatal(err)
		}
		if result.CreditsReplaced != 2 {
			t.Fatalf("replaced %d titles, want 2", result.CreditsReplaced)
		}
	}
	credit := func(owner, role string, position int) PersonRecord {
		return PersonRecord{ContentID: owner, Name: item + "-actor", Kind: 1, Character: role, SortOrder: position}
	}
	lead := credit(item, "lead", 0)
	director := credit(item, "director", 0)
	director.Kind = 2
	first, second := credit(item, "first", 1), credit(item, "second", 1)
	replace(lead, director, first, second, credit(item, "removed", 2), credit(item, "moved", 3), credit(empty, "removed", 0))
	var original string
	if err := tx.QueryRow(ctx, `SELECT ctid::text FROM item_people WHERE content_id = $1 AND character = 'lead'`, item).Scan(&original); err != nil {
		t.Fatal(err)
	}

	// The first occurrence wins. Readers use the credit ID to break ties.
	replace(lead, director, second, first, credit(item, "lead", 9), credit(item, "moved", 2), credit(item, "new", 3))
	var roles []string
	var positions []int
	var kept, onItem bool
	if err := tx.QueryRow(ctx, `SELECT array_agg(character ORDER BY kind, sort_order, id),
		array_agg(sort_order ORDER BY kind, sort_order, id),
		bool_and(content_id = $1), bool_or(ctid::text = $3 AND character = 'lead')
		FROM item_people WHERE content_id IN ($1, $2)`, item, empty, original).Scan(&roles, &positions, &onItem, &kept); err != nil {
		t.Fatal(err)
	}
	if want := []string{"lead", "second", "first", "moved", "new", "director"}; !slices.Equal(roles, want) {
		t.Errorf("got credits %v, want %v", roles, want)
	}
	if want := []int{0, 1, 1, 2, 3, 0}; !slices.Equal(positions, want) {
		t.Errorf("got positions %v, want %v", positions, want)
	}
	if !onItem {
		t.Error("the title with no incoming credits kept a credit")
	}
	if !kept {
		t.Error("the unchanged lead credit was rewritten")
	}
}

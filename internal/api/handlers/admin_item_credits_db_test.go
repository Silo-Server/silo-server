package handlers

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
)

// TestReplaceItemCreditsKeepsOtherKindsDB: replacing an item's narrators
// rewrites only its narrator credits, in the given order, reusing a person
// with the name, and stores the field locks in the same write.
func TestReplaceItemCreditsKeepsOtherKindsDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	suffix := time.Now().UnixNano()
	contentID := fmt.Sprintf("credits-%d", suffix)
	author, narrator, kept := fmt.Sprintf("Author %d", suffix), fmt.Sprintf("Old Reader %d", suffix), fmt.Sprintf("Kept Reader %d", suffix)
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1`, contentID)
		_, _ = pool.Exec(ctx, `DELETE FROM people WHERE name = ANY($1)`, []string{author, narrator, kept, "New Reader " + contentID})
	})
	base := suffix % 1_000_000_000_000
	authorID, narratorID, keptID := base, base+1, base+2
	if _, err := pool.Exec(ctx, `INSERT INTO people (id, name) VALUES ($1, $4), ($2, $5), ($3, $6)`,
		authorID, narratorID, keptID, author, narrator, kept); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'audiobook', 'Book', 'local')`, contentID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO item_people (id, content_id, person_id, kind, sort_order) VALUES
		($2::bigint + 3, $1, $2::bigint, 7, 0), ($2::bigint + 4, $1, $2::bigint + 1, 8, 0), ($2::bigint + 5, $1, $2::bigint + 2, 8, 1)`, contentID, base); err != nil {
		t.Fatal(err)
	}

	h := NewAdminHandler(auth.NewUserRepository(pool), pool, nil)
	if err := h.ReplaceItemCredits(ctx, contentID, models.PersonKindNarrator, []string{kept, "New Reader " + contentID}, []int{0, 5}); err != nil {
		t.Fatalf("ReplaceItemCredits: %v", err)
	}
	var credits []string
	if err := pool.QueryRow(ctx, `
		SELECT array_agg(ip.kind || ':' || p.name ORDER BY ip.kind, ip.sort_order)
		FROM item_people ip JOIN people p ON p.id = ip.person_id WHERE ip.content_id = $1`, contentID).Scan(&credits); err != nil {
		t.Fatal(err)
	}
	if want := []string{"7:" + author, "8:" + kept, "8:New Reader " + contentID}; !slices.Equal(credits, want) {
		t.Errorf("credits = %v, want %v", credits, want)
	}
	var keptRows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM people WHERE name = $1`, kept).Scan(&keptRows); err != nil || keptRows != 1 {
		t.Errorf("people named %q = %d (err %v), want the existing one reused", kept, keptRows, err)
	}
	var locked []int
	if err := pool.QueryRow(ctx, `SELECT locked_fields FROM media_items WHERE content_id = $1`, contentID).Scan(&locked); err != nil || !slices.Equal(locked, []int{0, 5}) {
		t.Errorf("locked_fields = %v (err %v), want [0 5]", locked, err)
	}
	if err := h.ReplaceItemCredits(ctx, "missing-"+contentID, models.PersonKindNarrator, nil, nil); err == nil {
		t.Error("credits of a missing item were written")
	}
}

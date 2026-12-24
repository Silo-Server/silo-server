package audiobooks

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
)

// seedTwoUsers connects to the test database and adds two accounts.
func seedTwoUsers(t *testing.T) (*pgxpool.Pool, string, string) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	ids := make([]int, 2)
	for i := range ids {
		name := fmt.Sprintf("abs-coll-%d-%d", time.Now().UnixNano(), i)
		if err := pool.QueryRow(t.Context(), `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, name).Scan(&ids[i]); err != nil {
			t.Fatalf("seed user: %v", err)
		}
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = ANY($1)`, ids) })
	return pool, strconv.Itoa(ids[0]), strconv.Itoa(ids[1])
}

// TestABSCollectionStoreDB covers the Audiobookshelf collection store: a
// collection keeps its library and book order, appends skip books already
// in it, a reorder puts unnamed books first and moves the update time only
// when the order changes, a private collection stays with its creator, and
// deleting removes the books too.
func TestABSCollectionStoreDB(t *testing.T) {
	pool, ownerID, otherID := seedTwoUsers(t)
	ctx := t.Context()
	colls := &ABSCollectionStore{Pool: pool}
	books := func(id string) []string {
		t.Helper()
		items, err := colls.ListCollectionItems(ctx, id)
		if err != nil {
			t.Fatalf("ListCollectionItems: %v", err)
		}
		var out []string
		for _, it := range items {
			out = append(out, it.LibraryItemID)
		}
		return out
	}
	suffix := time.Now().UnixNano()
	shared := abs.Collection{ID: fmt.Sprintf("c-%d", suffix), UserID: ownerID, LibraryID: 42, Name: "Shared", IsPublic: true, Books: []string{"x", "y"}}
	private := abs.Collection{ID: fmt.Sprintf("p-%d", suffix), UserID: ownerID, Name: "Private"}
	for _, c := range []abs.Collection{shared, private} {
		if err := colls.CreateCollection(ctx, c); err != nil {
			t.Fatalf("CreateCollection: %v", err)
		}
	}
	got, err := colls.GetCollection(ctx, shared.ID)
	if err != nil || got.LibraryID != 42 || !got.IsPublic || !slices.Equal(books(shared.ID), []string{"x", "y"}) {
		t.Fatalf("created collection = %+v %v (err %v)", got, books(shared.ID), err)
	}
	if err := colls.AddCollectionItems(ctx, shared.ID, []string{"y", "z"}); err != nil || !slices.Equal(books(shared.ID), []string{"x", "y", "z"}) {
		t.Errorf("append = %v (err %v), want x, y, z", books(shared.ID), err)
	}
	for _, step := range []struct {
		order   []string
		changed bool
		want    []string
	}{
		{[]string{"z"}, false, []string{"x", "y", "z"}},
		{[]string{"z", "y", "x"}, true, []string{"z", "y", "x"}},
	} {
		if changed, err := colls.ReorderCollectionItems(ctx, shared.ID, step.order); err != nil || changed != step.changed || !slices.Equal(books(shared.ID), step.want) {
			t.Errorf("reorder %v = %v changed=%v (err %v), want %v changed=%v", step.order, books(shared.ID), changed, err, step.want, step.changed)
		}
	}
	if after, _ := colls.GetCollection(ctx, shared.ID); !after.UpdatedAt.After(got.UpdatedAt) {
		t.Errorf("collection reorder left updated_at at %v", after.UpdatedAt)
	}
	if err := colls.RemoveCollectionItems(ctx, shared.ID, []string{"y", "nope"}); err != nil || !slices.Equal(books(shared.ID), []string{"z", "x"}) {
		t.Errorf("remove = %v (err %v), want z, x", books(shared.ID), err)
	}
	for uid, want := range map[string][]string{ownerID: {shared.ID, private.ID}, otherID: {shared.ID}} {
		rows, err := colls.ListVisibleCollections(ctx, uid, "")
		var seen []string
		for _, c := range rows {
			if c.ID == shared.ID || c.ID == private.ID {
				seen = append(seen, c.ID)
			}
		}
		if err != nil || !slices.Equal(seen, want) {
			t.Errorf("user %s sees %v (err %v), want %v", uid, seen, err, want)
		}
	}
	if err := colls.DeleteCollection(ctx, shared.ID); err != nil || len(books(shared.ID)) != 0 {
		t.Errorf("delete left items %v (err %v)", books(shared.ID), err)
	}
	if _, err := colls.GetCollection(ctx, shared.ID); !errors.Is(err, abs.ErrNotFound) {
		t.Errorf("get after delete: err = %v, want ErrNotFound", err)
	}
}

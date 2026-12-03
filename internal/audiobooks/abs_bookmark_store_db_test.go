package audiobooks

import (
	"errors"
	"strconv"
	"testing"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
)

// TestABSBookmarksStayWithTheirProfileDB: a profile's bookmark list holds
// only its own bookmarks, the account's no-profile bookmarks included only
// for the no-profile principal, and updating or deleting a time with no
// bookmark is ErrNotFound. Catches one household member's bookmarks leaking
// into another's user object, and a missing bookmark answering 200.
func TestABSBookmarksStayWithTheirProfileDB(t *testing.T) {
	pool, _, user := absTestAccount(t)
	ctx := t.Context()
	store := &ABSBookmarkStore{Pool: pool}
	uid := strconv.Itoa(user.ID)
	a, b := uuid.NewString(), uuid.NewString()
	for _, p := range []struct{ profile, title string }{{a, "a"}, {b, "b"}, {"", "none"}} {
		if _, err := store.Upsert(ctx, uid, p.profile, "book-1", 12.345, p.title); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []struct{ profile, title string }{{a, "a"}, {b, "b"}, {"", "none"}} {
		rows, err := store.ListForUser(ctx, uid, p.profile)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].Title != p.title || rows[0].Time != 12.345 {
			t.Fatalf("profile %q bookmarks = %+v, want only %q", p.profile, rows, p.title)
		}
	}

	if _, err := store.Update(ctx, uid, a, "book-1", 12.3, "x"); !errors.Is(err, abs.ErrNotFound) {
		t.Fatalf("update of a missing time: %v, want ErrNotFound", err)
	}
	if got, err := store.Update(ctx, uid, a, "book-1", 12.345, "renamed"); err != nil || got.Title != "renamed" {
		t.Fatalf("update = %+v, %v", got, err)
	}
	if _, err := store.Delete(ctx, uid, b, "book-1", 12.345); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := store.Delete(ctx, uid, b, "book-1", 12.345); !errors.Is(err, abs.ErrNotFound) {
		t.Fatalf("second delete: %v, want ErrNotFound", err)
	}
}

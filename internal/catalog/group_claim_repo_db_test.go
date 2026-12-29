package catalog

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// A content group keeps its first owner, so that a second title can't take its
// files. Only a title of the group's own kind takes it from another kind: a show
// can claim the group of a film-like video in its folder, and the film with that
// title must get the group and keep it.
func TestClaimGroupTakesOverOnlyFromAnotherKindDB(t *testing.T) {
	pool := newTestPool(t)
	ctx := t.Context()
	nonce := fmt.Sprint(time.Now().UnixNano())
	show, film, other := "claim-show-"+nonce, "claim-film-"+nonce, "claim-other-"+nonce
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (name, type) VALUES ($1, 'mixed') RETURNING id`, "Claims "+nonce).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status, genres)
		VALUES ($1, 'series', 'Show', 'matched', '{}'), ($2, 'movie', 'Film', 'matched', '{}'), ($3, 'movie', 'Other', 'matched', '{}')`, show, film, other); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folderID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{show, film, other})
	})
	repo := NewGroupClaimRepository(pool)
	for _, step := range []struct{ claimant, want string }{{show, show}, {film, film}, {other, film}, {show, film}} {
		if err := repo.ClaimGroup(ctx, folderID, 1, "v1|movie|film|2001", step.claimant); err != nil {
			t.Fatal(err)
		}
		claim, err := repo.Get(ctx, folderID, 1, "v1|movie|film|2001")
		if err != nil || claim == nil || claim.ContentID != step.want {
			t.Fatalf("after %s claimed the group its owner is %+v (%v), want %s", step.claimant, claim, err, step.want)
		}
	}
}

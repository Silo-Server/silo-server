package catalog

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"
)

// A never-looked-up director is claimed before an uncredited person, however
// much newer the uncredited person's id is.
func TestClaimRefreshCandidatesRanksProminenceBeforeIDDB(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	repo := NewPersonRepository(pool)

	director := seedRefreshPerson(t, pool, "director")
	// Far newer than the director: the gap is larger than any prominence
	// weight an id could be folded into.
	uncredited := director + 1_000_000_000_000
	if _, err := pool.Exec(ctx, `
		INSERT INTO people (id, name, tmdb_id, updated_at)
		VALUES ($1, 'Refresh uncredited', $2, NOW())`, uncredited, fmt.Sprintf("refresh-uncredited-%d", uncredited)); err != nil {
		t.Fatalf("seed uncredited person: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM people WHERE id = $1`, uncredited) })

	contentID := fmt.Sprintf("person-claim-movie-%d", time.Now().UnixNano())
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title) VALUES ($1, 'movie', 'Claim Movie')`, contentID); err != nil {
		t.Fatalf("seed movie: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, contentID)
	})
	if _, err := pool.Exec(ctx, `INSERT INTO item_people (id, content_id, person_id, kind) VALUES ($1, $2, $1, 2)`, director, contentID); err != nil {
		t.Fatalf("credit director: %v", err)
	}

	ids, err := repo.ClaimRefreshCandidates(ctx, 250)
	if err != nil {
		t.Fatalf("ClaimRefreshCandidates: %v", err)
	}
	directorAt, uncreditedAt := slices.Index(ids, director), slices.Index(ids, uncredited)
	if directorAt < 0 || uncreditedAt < 0 {
		t.Fatalf("claimed %d people without both seeded people (director at %d, uncredited at %d)", len(ids), directorAt, uncreditedAt)
	}
	if directorAt > uncreditedAt {
		t.Fatalf("director claimed at %d, after the uncredited person at %d", directorAt, uncreditedAt)
	}
}

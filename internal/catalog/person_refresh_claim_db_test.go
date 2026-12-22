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
	cappedActor := seedRefreshPerson(t, pool, "capped-actor")
	// Far newer than the director and capped actor: the gap is larger than any
	// prominence weight an id could be folded into.
	crew := director + 900_000_000_000
	uncredited := director + 1_000_000_000_000
	for _, seeded := range []struct {
		id    int64
		label string
	}{
		{id: crew, label: "crew"},
		{id: uncredited, label: "uncredited"},
	} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO people (id, name, tmdb_id, updated_at)
			VALUES ($1, $2, $3, NOW())`, seeded.id, "Refresh "+seeded.label, fmt.Sprintf("refresh-%s-%d", seeded.label, seeded.id)); err != nil {
			t.Fatalf("seed %s person: %v", seeded.label, err)
		}
		id := seeded.id
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM people WHERE id = $1`, id) })
	}

	contentID := fmt.Sprintf("person-claim-movie-%d", time.Now().UnixNano())
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title) VALUES ($1, 'movie', 'Claim Movie')`, contentID); err != nil {
		t.Fatalf("seed movie: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, contentID)
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO item_people (id, content_id, person_id, kind, sort_order) VALUES
			($1, $2, $1, 2, 0),
			($3, $2, $3, 1, 97),
			($4, $2, $4, 3, 0)`, director, contentID, cappedActor, crew); err != nil {
		t.Fatalf("seed credits: %v", err)
	}

	ids, err := repo.ClaimRefreshCandidates(ctx, 250)
	if err != nil {
		t.Fatalf("ClaimRefreshCandidates: %v", err)
	}
	directorAt := slices.Index(ids, director)
	cappedActorAt := slices.Index(ids, cappedActor)
	crewAt := slices.Index(ids, crew)
	uncreditedAt := slices.Index(ids, uncredited)
	if directorAt < 0 || cappedActorAt < 0 || crewAt < 0 || uncreditedAt < 0 {
		t.Fatalf("claimed %d people without all seeded people (director=%d cappedActor=%d crew=%d uncredited=%d)",
			len(ids), directorAt, cappedActorAt, crewAt, uncreditedAt)
	}
	if directorAt >= cappedActorAt || cappedActorAt >= crewAt || crewAt >= uncreditedAt {
		t.Fatalf("claim order = director:%d cappedActor(sort_order=97):%d crew:%d uncredited:%d, want director < cappedActor < crew < uncredited",
			directorAt, cappedActorAt, crewAt, uncreditedAt)
	}
}

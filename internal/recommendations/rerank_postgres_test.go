package recommendations

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Among titles about as near the profile's taste, one by a director and about
// a subject the profile keeps coming back to climbs, from last place past
// titles nearer the taste vector.
func TestRelevanceRubricCreditsAndKeywordsLiftAMatchPostgres(t *testing.T) {
	f := newRelevanceFixture(t, "terms")
	ctx := t.Context()
	const axis = 2900
	people := catalog.NewPersonRepository(f.pool)
	credit := func(id, director, keyword string) {
		t.Helper()
		person, err := people.FindOrCreate(ctx, models.Person{Name: f.prefix + director})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM people WHERE id = $1`, person) })
		if _, err := f.pool.Exec(ctx, `
			INSERT INTO item_people(id, content_id, person_id, kind)
			SELECT COALESCE(MAX(id), 0) + 1, $1, $2::bigint, $3::smallint FROM item_people`, id, person, models.PersonKindDirector); err != nil {
			t.Fatal(err)
		}
		if _, err := f.pool.Exec(ctx, `UPDATE media_items SET keywords = $2 WHERE content_id = $1`, id, []string{f.prefix + keyword}); err != nil {
			t.Fatal(err)
		}
	}
	title := func(name string, distance float32) string {
		return f.movie(t, name, []string{"Drama"}, "PG", 8, axisVector(axis, map[int]float32{axis + 1: distance}))
	}
	var liked []string
	for i := range 3 {
		id := title(fmt.Sprintf("liked-%d", i), 0)
		credit(id, "favorite", "heist")
		liked = append(liked, id)
	}
	// The match is the farthest of the candidates.
	for i := range 14 {
		credit(title(fmt.Sprintf("other-%02d", i), 0.2+float32(i)*0.002), fmt.Sprintf("other-%d", i/2), "space")
	}
	match := title("match", 0.23)
	credit(match, "favorite", "heist")

	userID, _ := newTasteTestAccount(t, f.pool, f.prefix+"account-")
	profile := f.profile(t, userID, "Terms", "")
	f.favorite(t, userID, profile, liked...)
	if stored, err := f.engine.refreshTasteProfile(ctx, userID, profile); err != nil || !stored {
		t.Fatalf("refresh = %v, %v; want a stored profile", stored, err)
	}
	f.worker.cacheProfileRows(ctx, f.repo, userID, profile, cacheExpiry(time.Now()))
	row := f.cachedPersonalRows(t, userID, profile)[RecTypeForYouMain+"|"]
	row = slices.DeleteFunc(row, func(id string) bool { return !strings.HasPrefix(id, f.prefix) })
	if place := slices.Index(row, match); len(row) < 15 || place < 0 || place >= 10 {
		t.Fatalf("main row holds the match at %d of %v, want it in the first 10 of 15", place, row)
	}
}

// A new title gains a few places, not the top of a pool whose scores sit
// within a few percent of each other, as some embedding models give.
func TestRecencyBoostIsMeasuredInThePoolsSpread(t *testing.T) {
	now := time.Now()
	var pool []ScoredItem
	for i := range 20 {
		pool = append(pool, ScoredItem{MediaItemID: fmt.Sprintf("%02d", i), Score: 0.82 - float64(i)*0.001})
	}
	// A title that cannot be ranked must not take the others with it.
	pool = append(pool, ScoredItem{MediaItemID: "unranked", Score: math.NaN()})
	ranked := applyMMR(applyRecencyBoost(pool, map[string]time.Time{"15": now}, now), func(string) candidateVector { return candidateVector{} }, 1, 20)
	if place := slices.Index(scoredIDs(ranked), "15"); place < 5 || place >= 15 {
		t.Fatalf("new title moved from 15 to %d, want a few places up", place)
	}
}

// A signal that every title has alike says nothing about them, even against
// the titles it is unknown for, though rounding can give it a tiny spread.
func TestEqualSignalsMoveNothing(t *testing.T) {
	var pool []ScoredItem
	for i := range 40 {
		pool = append(pool, ScoredItem{MediaItemID: fmt.Sprintf("%02d", i), Score: 0.8 - float64(i)*0.001})
	}
	nudges := newSignalNudges(pool, nil)
	nudges.add(voteWeight, maxSignalZ, func(id string) (float64, bool) { return math.Log1p(1), id < "30" })
	if !slices.Equal(nudges.pool, pool) {
		t.Fatalf("scores = %v, want them unchanged", nudges.pool)
	}
}

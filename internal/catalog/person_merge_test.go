package catalog

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
)

// TestPersonUpdateRefusesHeldExternalIDsPostgres covers an admin edit that
// types an ID another person holds: it names the holder and writes nothing,
// even for a namesake with no IDs of their own. A person who already shares a
// TVDB ID stays editable, and a refresh still merges two rows of one person.
func TestPersonUpdateRefusesHeldExternalIDsPostgres(t *testing.T) {
	pool := collectionSortTestPool(t)
	ctx := t.Context()
	repo := NewPersonRepository(pool)
	suffix := uuid.NewString()
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = pool.Exec(cleanup, `DELETE FROM people WHERE name LIKE '%' || $1`, suffix)
	})
	id := func(value string) string { return value + " " + suffix }
	create := func(p models.Person) int64 {
		t.Helper()
		got, err := repo.FindOrCreate(ctx, p)
		if err != nil {
			t.Fatalf("FindOrCreate(%q): %v", p.Name, err)
		}
		return got
	}
	get := func(personID int64) models.Person {
		t.Helper()
		got, err := repo.Get(ctx, personID)
		if err != nil {
			t.Fatalf("Get(%d): %v", personID, err)
		}
		return *got
	}

	holder := create(models.Person{Name: id("Holder"), TmdbID: id("tmdb"), ImdbID: id("nm"), TvdbID: id("tvdb")})
	namesake := create(models.Person{Name: id("Holder")})
	if namesake == holder {
		t.Fatalf("a name-only credit joined person %d, who has IDs", holder)
	}
	for _, tt := range []struct {
		field string
		type_ func(*models.Person)
	}{
		{"tmdb_id", func(p *models.Person) { p.TmdbID = id("tmdb") }},
		{"imdb_id", func(p *models.Person) { p.ImdbID = id("nm") }},
		{"tvdb_id", func(p *models.Person) { p.TvdbID = id("tvdb") }},
	} {
		before, holderBefore := get(namesake), get(holder)
		edit := before
		edit.Bio = "typed bio"
		tt.type_(&edit)
		saved, err := repo.Update(ctx, edit)
		var refusal *PersonExternalIDConflictError
		if !errors.As(err, &refusal) || refusal.Field != tt.field || refusal.HolderID != holder || refusal.HolderName != id("Holder") {
			t.Errorf("Update with a held %s = %+v, %v; want a refusal naming person %d", tt.field, saved, err, holder)
		}
		if after := get(namesake); !reflect.DeepEqual(after, before) {
			t.Errorf("a refused %s edit changed the person: %+v", tt.field, after)
		}
		if after := get(holder); !reflect.DeepEqual(after, holderBefore) {
			t.Errorf("a refused %s edit changed the holder: %+v", tt.field, after)
		}
	}

	// Two people already share a TVDB ID; editing one must not be refused.
	if _, err := pool.Exec(ctx, `UPDATE people SET tvdb_id = $2 WHERE id = $1`, namesake, id("tvdb")); err != nil {
		t.Fatalf("share the TVDB ID: %v", err)
	}
	edit := get(namesake)
	edit.Bio = "kept bio"
	if saved, err := repo.Update(ctx, edit); err != nil || saved.Bio != "kept bio" || saved.TvdbID != id("tvdb") {
		t.Fatalf("Update leaving a shared TVDB ID = %+v, %v; want the edit saved", saved, err)
	}

	partner := create(models.Person{Name: id("Twice"), TmdbID: id("tmdb-twice")})
	survivor := get(create(models.Person{Name: id("Twice"), ImdbID: id("nm-twice")}))
	lookedUp := PersonIdentityOf(survivor)
	survivor.TmdbID = id("tmdb-twice")
	if _, err := repo.UpdateRefreshed(ctx, survivor, lookedUp); err != nil {
		t.Fatalf("UpdateRefreshed: %v", err)
	}
	if got := get(survivor.ID); got.TmdbID != id("tmdb-twice") || got.ImdbID != id("nm-twice") {
		t.Errorf("refreshed person = %+v, want both IDs", got)
	}
	if _, err := repo.Get(ctx, partner); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("Get of the merged row = %v, want pgx.ErrNoRows", err)
	}
}

func TestCanMergePeople(t *testing.T) {
	tests := []struct {
		name string
		a, b models.Person
		want bool
	}{
		{
			name: "same name, compatible ids -> merge",
			a:    models.Person{Name: "Jane Doe", TmdbID: "111"},
			b:    models.Person{Name: "Jane Doe", ImdbID: "nm9"},
			want: true,
		},
		{
			name: "case/space-insensitive name match -> merge",
			a:    models.Person{Name: "  jane doe ", TmdbID: "111"},
			b:    models.Person{Name: "Jane Doe", ImdbID: "nm9"},
			want: true,
		},
		{
			name: "different names, compatible ids -> do not merge",
			a:    models.Person{Name: "Jane Doe", TmdbID: "111"},
			b:    models.Person{Name: "John Smith", ImdbID: "nm9"},
			want: false,
		},
		{
			name: "same name but contradictory ids -> do not merge",
			a:    models.Person{Name: "Jane Doe", TmdbID: "111"},
			b:    models.Person{Name: "Jane Doe", TmdbID: "999"},
			want: false,
		},
		{
			name: "empty name on one side -> do not merge",
			a:    models.Person{Name: "", TmdbID: "111"},
			b:    models.Person{Name: "Jane Doe", ImdbID: "nm9"},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := canMergePeople(tt.a, tt.b); got != tt.want {
				t.Fatalf("canMergePeople = %v, want %v", got, tt.want)
			}
		})
	}
}

package catalog

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// TestPersonIdentityRules covers every state of the four external IDs and the
// name cases of the two identity rules.
func TestPersonIdentityRules(t *testing.T) {
	// A row is a TMDB and IMDb state, a column a TVDB and Plex state, in the
	// order -- -= -x =- == =x x- x= xx. "-" means only a holds the ID, "=" both
	// hold the same one, "x" they hold different ones. In a cell "C" means the
	// IDs conflict, "R" the name lookup may resolve, and "." neither.
	grid := []string{
		".RCRRCCCC", // --
		"RRRRRRRRR", // -=
		"CCCCCCCCC", // -x
		"RRRRRRRRR", // =-
		"RRRRRRRRR", // ==
		"RRRRRRRRR", // =x
		"CCCCCCCCC", // x-
		"CCCCCCCCC", // x=
		"CCCCCCCCC", // xx
	}
	set := func(state byte, a, b *string) {
		*a = "1"
		switch state {
		case '=':
			*b = "1"
		case 'x':
			*b = "2"
		}
	}
	const states = "-=x"
	for row, cells := range grid {
		for column, cell := range cells {
			combo := []byte{states[row/3], states[row%3], states[column/3], states[column%3]}
			a, b := models.Person{Name: "Chris Evans"}, models.Person{Name: "Chris Evans"}
			set(combo[0], &a.TmdbID, &b.TmdbID)
			set(combo[1], &a.ImdbID, &b.ImdbID)
			set(combo[2], &a.TvdbID, &b.TvdbID)
			set(combo[3], &a.PlexGUID, &b.PlexGUID)
			for _, pair := range [][2]models.Person{{a, b}, {b, a}} {
				conflict, resolve := ExternalIDsConflict(pair[0], pair[1]), CanResolvePersonByName(pair[0], pair[1])
				if conflict != (cell == 'C') || resolve != (cell == 'R') {
					t.Errorf("tmdb imdb tvdb plex %s: conflict %v, resolve %v, want cell %q", combo, conflict, resolve, cell)
				}
			}
		}
	}

	for _, tc := range []struct {
		name string
		a, b models.Person
		want bool
	}{
		{"two name-only credits", models.Person{Name: "Chris Evans"}, models.Person{Name: " chris evans "}, true},
		{"different names, no IDs", models.Person{Name: "Chris Evans"}, models.Person{Name: "Chris Pine"}, false},
		{"different names, one TMDB ID", models.Person{Name: "Chris Evans", TmdbID: "1"}, models.Person{Name: "Chris Pine", TmdbID: "1"}, false},
		{"no name", models.Person{}, models.Person{}, false},
		{"IDs against none", models.Person{Name: "Chris Evans", TmdbID: "1"}, models.Person{Name: "Chris Evans"}, false},
		{"unrelated providers", models.Person{Name: "Chris Evans", TmdbID: "1"}, models.Person{Name: "Chris Evans", TvdbID: "9"}, false},
	} {
		if got := CanResolvePersonByName(tc.a, tc.b); got != tc.want {
			t.Errorf("%s: resolve %v, want %v", tc.name, got, tc.want)
		}
	}
}

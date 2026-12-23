package catalog

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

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

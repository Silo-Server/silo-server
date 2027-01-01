package metadata

import (
	"context"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// stubPersonRepo resolves every credit to ids, or fails with err.
type stubPersonRepo struct {
	ids []int64
	err error
}

func (r stubPersonRepo) BatchFindOrCreate(_ context.Context, people []models.Person) ([]int64, error) {
	if r.err != nil {
		return nil, r.err
	}
	return r.ids[:len(people)], nil
}

func (stubPersonRepo) PhotoStates(context.Context, []int64) (map[int64]catalog.PersonPhotoState, error) {
	return nil, nil
}

func (stubPersonRepo) ClaimPhotoSources(context.Context, []catalog.PersonPhotoSourceClaim) ([]int64, error) {
	return nil, nil
}

func actorCredit(name, tmdbID, tvdbID, character, photo string) models.ItemPerson {
	return models.ItemPerson{
		Person:    models.Person{Name: name, TmdbID: tmdbID, TvdbID: tvdbID, PhotoPath: photo},
		Kind:      models.PersonKindActor,
		Character: character,
	}
}

func TestMergePeopleByDistinctPerson(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                 string
		target, source, want []models.ItemPerson
	}{
		{
			name:   "a sole TVDB actor joins the sole TMDB actor on every character",
			target: []models.ItemPerson{actorCredit("Chris Evans", "", "99", "Role 1", ""), actorCredit("Chris Evans", "", "99", "Role 2", "")},
			source: []models.ItemPerson{actorCredit("Chris Evans", "16828", "", "Role 1", "photo")},
			want:   []models.ItemPerson{actorCredit("Chris Evans", "16828", "99", "Role 1", "photo"), actorCredit("Chris Evans", "16828", "99", "Role 2", "photo")},
		},
		{
			name:   "an actor's second character fills the credit that names none",
			target: []models.ItemPerson{actorCredit("Jane Doe", "55", "", "Role 1", ""), actorCredit("Jane Doe", "55", "", "", "")},
			source: []models.ItemPerson{actorCredit("Jane Doe", "55", "", "Role 1", ""), actorCredit("Jane Doe", "55", "", "Role 2", "")},
			want:   []models.ItemPerson{actorCredit("Jane Doe", "55", "", "Role 1", ""), actorCredit("Jane Doe", "55", "", "Role 2", "")},
		},
		{
			name:   "one actor's credits under two spellings take a character each",
			target: []models.ItemPerson{actorCredit("Jane Doe", "55", "", "Role 1", ""), actorCredit("J. Doe", "55", "", "", "")},
			source: []models.ItemPerson{actorCredit("Jane Doe", "55", "", "Role 2", "")},
			want:   []models.ItemPerson{actorCredit("Jane Doe", "55", "", "Role 1", ""), actorCredit("J. Doe", "55", "", "Role 2", "")},
		},
		{
			name:   "two TVDB namesakes stay apart from a TMDB actor",
			target: []models.ItemPerson{actorCredit("Chris Evans", "16828", "", "", "")},
			source: []models.ItemPerson{actorCredit("Chris Evans", "", "1", "", ""), actorCredit("Chris Evans", "", "2", "", "")},
			want:   []models.ItemPerson{actorCredit("Chris Evans", "16828", "", "", ""), actorCredit("Chris Evans", "", "1", "", ""), actorCredit("Chris Evans", "", "2", "", "")},
		},
		{
			name:   "a new ID does not land on an ID-less namesake",
			target: []models.ItemPerson{actorCredit("Chris Evans", "1", "", "", ""), actorCredit("Chris Evans", "", "", "", "")},
			source: []models.ItemPerson{actorCredit("Chris Evans", "2", "", "", "")},
			want:   []models.ItemPerson{actorCredit("Chris Evans", "1", "", "", ""), actorCredit("Chris Evans", "", "", "", ""), actorCredit("Chris Evans", "2", "", "", "")},
		},
		{
			name:   "every credit of a new person is kept",
			target: []models.ItemPerson{actorCredit("Someone Else", "", "5", "", "")},
			source: []models.ItemPerson{actorCredit("Jane Doe", "55", "", "Role 1", ""), actorCredit("Jane Doe", "55", "", "Role 2", "")},
			want:   []models.ItemPerson{actorCredit("Someone Else", "", "5", "", ""), actorCredit("Jane Doe", "55", "", "Role 1", ""), actorCredit("Jane Doe", "55", "", "Role 2", "")},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := slices.Clone(tc.target)
			mergePeople(&got, tc.source, MergeFillEmpty)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("merged credits = %+v, want %+v", got, tc.want)
			}
		})
	}
}

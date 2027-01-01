package metadata

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// peopleItemRepo adds stored credits to the fake item repo.
type peopleItemRepo struct {
	*fakeItemRepo
	people []models.ItemPerson
	err    error
}

func (r *peopleItemRepo) GetPeople(context.Context, string) ([]models.ItemPerson, error) {
	return r.people, r.err
}

func TestEnrichLocalPeopleKeepsStoredCreditDetails(t *testing.T) {
	stored := models.ItemPerson{Person: models.Person{Name: "Jane Doe", TmdbID: "42", PhotoPath: "tmdb/people/42.webp"}, Kind: models.PersonKindActor, Character: "Hero"}
	repo := &peopleItemRepo{fakeItemRepo: newFakeItemRepo(), people: []models.ItemPerson{stored}}
	s := &MetadataService{itemRepo: repo}

	people := []models.ItemPerson{
		{Person: models.Person{Name: "Jane Doe"}, Kind: models.PersonKindActor},
		{Person: models.Person{Name: "New Face"}, Kind: models.PersonKindActor, Character: "Sidekick"},
	}
	if err := s.enrichLocalPeople(context.Background(), "movie-1", people); err != nil {
		t.Fatalf("enrichLocalPeople: %v", err)
	}

	if people[0].TmdbID != "42" || people[0].PhotoPath != "tmdb/people/42.webp" || people[0].Character != "Hero" {
		t.Fatalf("matched credit = %+v, want the stored IDs, photo and character", people[0])
	}
	if people[1].TmdbID != "" || people[1].Character != "Sidekick" {
		t.Fatalf("unmatched credit = %+v, want it unchanged", people[1])
	}
}

func TestEnrichLocalPeopleMatchesByDistinctPerson(t *testing.T) {
	credit := func(name, tmdbID, photo string) models.ItemPerson {
		return models.ItemPerson{Person: models.Person{Name: name, TmdbID: tmdbID, PhotoPath: photo}, Kind: models.PersonKindActor}
	}
	repo := &peopleItemRepo{fakeItemRepo: newFakeItemRepo(), people: []models.ItemPerson{
		credit("Jane Doe", "42", "jane"),
		credit("Chris Evans", "16828", "first"),
		credit("Chris Evans", "123456", "second"),
	}}
	s := &MetadataService{itemRepo: repo}

	people := []models.ItemPerson{credit("J. Doe", "42", ""), credit("Chris Evans", "", "")}
	if err := s.enrichLocalPeople(context.Background(), "movie-1", people); err != nil {
		t.Fatalf("enrichLocalPeople: %v", err)
	}

	if people[0].PhotoPath != "jane" {
		t.Errorf("credit matched by ID = %+v, want the stored photo", people[0])
	}
	if people[1].TmdbID != "" || people[1].PhotoPath != "" {
		t.Errorf("name-only credit of two stored namesakes = %+v, want it unchanged", people[1])
	}
}

func TestEnrichLocalPeopleFailsWhenStoredCreditsCannotLoad(t *testing.T) {
	repo := &peopleItemRepo{fakeItemRepo: newFakeItemRepo(), err: errors.New("database unavailable")}
	s := &MetadataService{itemRepo: repo}
	people := []models.ItemPerson{{Person: models.Person{Name: "Jane Doe"}, Kind: models.PersonKindActor}}
	if err := s.enrichLocalPeople(context.Background(), "movie-1", people); err == nil {
		t.Fatal("enrichLocalPeople succeeded without the stored credits, want an error")
	}
}

// People without an ID share one row per name. Once an NFO names an actor's own
// ID, that row's photo may be another actor's, and it would block the actor's own.
func TestEnrichLocalPeopleLeavesSharedPhotoOfNamesake(t *testing.T) {
	stored := models.ItemPerson{
		Person: models.Person{Name: "Alex", PhotoPath: "people/7.webp", PhotoSourcePath: "file:///media/other/.actors/alex.jpg", PhotoThumbhash: "other"},
		Kind:   models.PersonKindActor, Character: "Hero",
	}
	enrich := func(stored models.ItemPerson) models.ItemPerson {
		t.Helper()
		s := &MetadataService{itemRepo: &peopleItemRepo{fakeItemRepo: newFakeItemRepo(), people: []models.ItemPerson{stored}}}
		people := []models.ItemPerson{{Person: models.Person{Name: "Alex", TmdbID: "42"}, Kind: models.PersonKindActor}}
		if err := s.enrichLocalPeople(t.Context(), "movie-1", people); err != nil {
			t.Fatal(err)
		}
		return people[0]
	}

	if got := enrich(stored); got.PhotoPath != "" || got.PhotoSourcePath != "" || got.PhotoThumbhash != "" || got.Character != "Hero" {
		t.Errorf("newly identified actor = %+v, want the title's role and no shared photo", got)
	}
	// A stored credit with an ID of its own is one person, so the title's only
	// Alex is still them.
	stored.ImdbID = "nm0000042"
	if got := enrich(stored); got.PhotoPath != stored.PhotoPath || got.ImdbID != stored.ImdbID {
		t.Errorf("actor identified by another provider = %+v, want the stored photo and ID", got)
	}
}

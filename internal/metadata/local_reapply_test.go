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

func TestEnrichLocalPeopleFailsWhenStoredCreditsCannotLoad(t *testing.T) {
	repo := &peopleItemRepo{fakeItemRepo: newFakeItemRepo(), err: errors.New("database unavailable")}
	s := &MetadataService{itemRepo: repo}
	people := []models.ItemPerson{{Person: models.Person{Name: "Jane Doe"}, Kind: models.PersonKindActor}}
	if err := s.enrichLocalPeople(context.Background(), "movie-1", people); err == nil {
		t.Fatal("enrichLocalPeople succeeded without the stored credits, want an error")
	}
}

func TestEnrichLocalPeopleMatchesIdentifiedActorsByID(t *testing.T) {
	credit := models.ItemPerson{
		Person: models.Person{Name: "Alex", TmdbID: "42"}, Kind: models.PersonKindActor,
		LocalPhotoSource: "file:///media/.actors/alex.jpg",
	}
	stored := models.ItemPerson{
		Person: models.Person{ID: 7, Name: "Alex", PhotoPath: "people/7.webp", PhotoSourcePath: "file:///media/.actors/other.jpg", PhotoThumbhash: "other"},
		Kind:   models.PersonKindActor,
	}
	repo := &peopleItemRepo{fakeItemRepo: newFakeItemRepo(), people: []models.ItemPerson{stored}}
	s := &MetadataService{itemRepo: repo}
	people := []models.ItemPerson{credit}
	if err := s.enrichLocalPeople(t.Context(), "movie-1", people); err != nil {
		t.Fatal(err)
	}
	if people[0] != credit {
		t.Fatalf("newly identified actor inherited a namesake's details: %+v", people[0])
	}

	// A secondary match cannot override conflicting TMDB IDs.
	repo.people[0].Name = "Alex Smith"
	repo.people[0].TmdbID = "41"
	repo.people[0].TvdbID = "77"
	credit.TvdbID = "77"
	people[0] = credit
	if err := s.enrichLocalPeople(t.Context(), "movie-1", people); err != nil {
		t.Fatal(err)
	}
	if people[0] != credit {
		t.Fatalf("conflicting IDs shared details: %+v", people[0])
	}

	// A matching ID still carries the photo across a spelling change.
	repo.people[0].TmdbID = credit.TmdbID
	if err := s.enrichLocalPeople(t.Context(), "movie-1", people); err != nil {
		t.Fatal(err)
	}
	if people[0].PhotoPath != stored.PhotoPath {
		t.Fatalf("lost the matching actor's photo: %+v", people[0])
	}
}

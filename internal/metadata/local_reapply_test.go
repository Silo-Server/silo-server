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

func TestEnrichLocalPeopleDoesNotTakeNamesakePhoto(t *testing.T) {
	// The stored credit is a name-only namesake that carries another person's
	// photo. The file names a TMDB ID the stored credit does not have, so the
	// photo must not be copied; the file's own photo source is kept.
	stored := models.ItemPerson{Person: models.Person{Name: "Sam Example", PhotoPath: "tmdb/people/namesake.webp", PhotoSourcePath: "tmdb/people/namesake.jpg", PhotoThumbhash: "abc"}, Kind: models.PersonKindActor}
	repo := &peopleItemRepo{fakeItemRepo: newFakeItemRepo(), people: []models.ItemPerson{stored}}
	s := &MetadataService{itemRepo: repo}

	people := []models.ItemPerson{
		{Person: models.Person{Name: "Sam Example", TmdbID: "9900010"}, Kind: models.PersonKindActor, LocalPhotoSource: "file:///movies/Movie B/.actors/Sam_Example.jpg"},
	}
	if err := s.enrichLocalPeople(context.Background(), "movie-2", people); err != nil {
		t.Fatalf("enrichLocalPeople: %v", err)
	}

	got := people[0]
	if got.PhotoPath != "" || got.PhotoSourcePath != "" || got.PhotoThumbhash != "" {
		t.Fatalf("credit = %+v, want the namesake's photo not copied", got)
	}
	if got.TmdbID != "9900010" || got.LocalPhotoSource != "file:///movies/Movie B/.actors/Sam_Example.jpg" {
		t.Fatalf("credit = %+v, want the file's TMDB ID and photo source kept", got)
	}
}

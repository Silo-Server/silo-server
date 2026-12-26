package metadata

import (
	"context"
	"errors"
	"slices"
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

// Cast and crew count as two lists: a changed NFO replaces the ones it lists
// and leaves the other as stored, since a re-apply asks no provider for it.
func TestReapplyLocalItemKeepsTheCreditsTheFileLeavesOut(t *testing.T) {
	const contentID = "series-tvdb-100"
	newActor, newDirector := actor("New Actor", "Hero"), crewMember("New Director", models.PersonKindDirector)
	for _, tc := range []struct {
		name   string
		listed []models.ItemPerson
		want   []string
	}{
		{"actors only", []models.ItemPerson{newActor}, []string{"New Actor", "Stored Creator", "Stored Writer"}},
		{"crew only", []models.ItemPerson{newDirector}, []string{"Stored Actor", "New Director"}},
		{"both", []models.ItemPerson{newActor, newDirector}, []string{"New Actor", "New Director"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, repo := newLocalPipelineHarness()
			h.service.personRepo = stubPersonRepo{ids: []int64{1, 2, 3}}
			item := &models.MediaItem{
				ContentID: contentID, Type: "series", Title: "Show", Status: "matched", DefaultMetadataLanguage: "en",
				Studios: []string{}, Networks: []string{}, Countries: []string{}, Genres: []string{},
			}
			if err := h.itemRepo.Upsert(context.Background(), item); err != nil {
				t.Fatalf("seed item: %v", err)
			}
			repo.people[contentID] = []models.ItemPerson{
				actor("Stored Actor", "Lead"),
				crewMember("Stored Creator", models.PersonKindCreator),
				crewMember("Stored Writer", models.PersonKindWriter),
			}
			file := struct {
				*localHintStubProvider
				LocalSidecarProvider
			}{localHintStubProvider: &localHintStubProvider{metadata: &MetadataResult{HasMetadata: true, Title: "Show", People: tc.listed}}}

			outcome, _, err := h.service.reapplyLocalItem(context.Background(), 1, item, localSources{file},
				MetadataRequest{ContentType: "series", Language: "en"}, ImageRequest{}, nil)
			if err != nil || outcome != localReapplyMerged {
				t.Fatalf("reapplyLocalItem = %v, %v, want merged", outcome, err)
			}
			if got := personNames(h.itemRepo.replacedPeople[contentID]); !slices.Equal(got, tc.want) {
				t.Errorf("stored credits = %v, want %v", got, tc.want)
			}
		})
	}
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

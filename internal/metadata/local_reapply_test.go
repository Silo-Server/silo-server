package metadata

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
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

// Resolving a retained credit with a new namesake can silently move it to
// the wrong person. Exercise the real batch resolver and read the links back.
func TestReapplyLocalItemKeepsUnlistedCreditsDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	items, people := catalog.NewItemRepository(pool), catalog.NewPersonRepository(pool)
	s := newTestHarness().service
	s.itemRepo, s.personRepo = items, people
	suffix := fmt.Sprint(time.Now().UnixNano())
	item := &models.MediaItem{
		ContentID: "series-tvdb-" + suffix, Type: "series", Title: "Show",
		Status: "matched", DefaultMetadataLanguage: "en", Genres: []string{},
	}
	if err := items.Upsert(ctx, item); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DELETE FROM media_items WHERE content_id = $1", item.ContentID)
		_, _ = pool.Exec(context.Background(), "DELETE FROM people WHERE name = ANY($1)", []string{"Alex " + suffix, "Sam " + suffix, "Writer " + suffix})
	})

	storedActor := actor("Sam "+suffix, "Lead")
	storedActor.TvdbID = "1" + suffix
	creator := crewMember("Alex "+suffix, models.PersonKindCreator)
	creator.TvdbID = "2" + suffix
	writer := crewMember("Writer "+suffix, models.PersonKindWriter)
	writer.ImdbID = "nm" + suffix
	for _, p := range []*models.ItemPerson{&storedActor, &creator, &writer} {
		id, err := people.FindOrCreate(ctx, p.Person)
		if err != nil {
			t.Fatal(err)
		}
		p.ID = id
	}
	newActor := actor(creator.Name, "Hero")
	newDirector := crewMember(storedActor.Name, models.PersonKindDirector)
	newDirector.TvdbID = "3" + suffix
	both := []models.ItemPerson{newActor, newDirector}
	for _, tc := range []struct {
		name   string
		listed []models.ItemPerson
		locks  []int
		want   []models.ItemPerson
	}{
		{"actors only", []models.ItemPerson{newActor}, []int{}, []models.ItemPerson{newActor, writer, creator}},
		{"crew only", []models.ItemPerson{newDirector}, []int{}, []models.ItemPerson{storedActor, newDirector}},
		{"both", both, []int{}, both},
		{"cast locked", both, lockFields(FieldCast), []models.ItemPerson{storedActor, newDirector}},
		{"crew locked", both, lockFields(FieldCrew), []models.ItemPerson{newActor, writer, creator}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := items.ReplacePeople(ctx, item.ContentID, []models.ItemPerson{storedActor, creator, writer}); err != nil {
				t.Fatal(err)
			}
			if err := items.UpdateMetadata(ctx, item.ContentID, &catalog.MetadataUpdate{LockedFields: &tc.locks}); err != nil {
				t.Fatal(err)
			}
			file := struct {
				*localHintStubProvider
				LocalSidecarProvider
			}{localHintStubProvider: &localHintStubProvider{metadata: &MetadataResult{HasMetadata: true, Title: "Show", People: slices.Clone(tc.listed)}}}
			outcome, _, err := s.reapplyLocalItem(ctx, 1, item, localSources{file},
				MetadataRequest{ContentType: "series", Language: "en"}, ImageRequest{}, nil)
			if err != nil || outcome != localReapplyMerged {
				t.Fatalf("reapplyLocalItem = %v, %v, want merged", outcome, err)
			}
			got, err := items.GetPeople(ctx, item.ContentID)
			if err != nil || len(got) != len(tc.want) {
				t.Fatalf("stored credits = %v, %v, want %d", got, err, len(tc.want))
			}
			for i, want := range tc.want {
				p := got[i]
				if p.Kind != want.Kind || p.Name != want.Name || p.Character != want.Character ||
					p.TvdbID != want.TvdbID || p.ImdbID != want.ImdbID || (want.ID != 0 && p.ID != want.ID) {
					t.Errorf("credit %d = %s %q, id %d tvdb %q imdb %q role %q, want %s %q, id %d tvdb %q imdb %q role %q",
						i, p.Kind, p.Name, p.ID, p.TvdbID, p.ImdbID, p.Character,
						want.Kind, want.Name, want.ID, want.TvdbID, want.ImdbID, want.Character)
				}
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

package metadata

import (
	"context"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// hookPersonProvider answers after running hook, standing in for whatever
// happens while the lookup is out.
type hookPersonProvider struct {
	hook   func()
	detail *PersonDetailResult
}

func (p hookPersonProvider) Slug() string { return "tmdb" }
func (p hookPersonProvider) Name() string { return "tmdb" }
func (p hookPersonProvider) GetPersonDetail(context.Context, PersonDetailRequest) (*PersonDetailResult, error) {
	p.hook()
	return p.detail, nil
}

// An admin's id correction made during the lookup wins: the answer, about the
// old id, is neither stored nor recorded as an outcome.
func TestPersonRefreshKeepsAnIDCorrectionMadeDuringTheLookup(t *testing.T) {
	repo := newFakePersonRefreshRepo(models.Person{ID: 7, Name: "Person", TmdbID: "7"})
	corrected := models.Person{ID: 7, Name: "Person", TmdbID: "70"}
	provider := hookPersonProvider{
		hook:   func() { repo.persons[7] = corrected },
		detail: &PersonDetailResult{Name: "Person", Bio: "About the old id"},
	}
	service := &PersonRefreshService{repo: repo}

	got, err := service.refreshPersonWithProviders(context.Background(), 7, []Provider{provider})
	if err != nil {
		t.Fatal(err)
	}
	if got.TmdbID != "70" || got.Bio != "" {
		t.Fatalf("returned %+v, want the corrected person unchanged", got)
	}
	if repo.persons[7] != corrected {
		t.Fatalf("stored %+v, want the correction kept", repo.persons[7])
	}
	if len(repo.outcomes) != 0 {
		t.Fatalf("recorded outcomes %v, want none", repo.outcomes)
	}
}

func (s *PersonRefreshService) refreshPersonWithProviders(
	ctx context.Context,
	id int64,
	providers []Provider,
) (*models.Person, error) {
	return s.refreshPerson(ctx, id, func(context.Context) ([]Provider, error) { return providers, nil }, time.Time{})
}

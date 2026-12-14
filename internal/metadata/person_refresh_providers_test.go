package metadata

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

type countingPersonProvider struct {
	slug   string
	detail *PersonDetailResult
	calls  *atomic.Int32
}

func (p countingPersonProvider) Slug() string       { return p.slug }
func (p countingPersonProvider) Name() string       { return p.slug }
func (p countingPersonProvider) ForTypes() []string { return []string{"person"} }

func (p countingPersonProvider) GetPersonDetail(context.Context, PersonDetailRequest) (*PersonDetailResult, error) {
	p.calls.Add(1)
	return p.detail, nil
}

// Every provider is consulted even after one fills the name, biography,
// birth date and photo: a later one may still supply a death date, birthplace,
// homepage or provider ID that the first left empty.
func TestPersonRefreshAsksEveryProviderForFieldsStillEmpty(t *testing.T) {
	repo := newFakePersonRefreshRepo(models.Person{ID: 5, Name: "Person", TmdbID: "5"})
	service := &PersonRefreshService{repo: repo}
	var primaryCalls, secondaryCalls atomic.Int32

	got, err := service.refreshPersonWithProviders(context.Background(), 5, []Provider{
		countingPersonProvider{slug: "tmdb", calls: &primaryCalls, detail: &PersonDetailResult{
			Name: "Person", Bio: "Bio", BirthDate: "1970-01-02", PhotoPath: "tmdb://photo.jpg",
		}},
		countingPersonProvider{slug: "tvdb", calls: &secondaryCalls, detail: &PersonDetailResult{
			BirthDate: "1971-03-04", DeathDate: "2020-05-06", Birthplace: "Somewhere",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if primaryCalls.Load() != 1 || secondaryCalls.Load() != 1 {
		t.Fatalf("provider calls = %d primary, %d secondary, want 1 each", primaryCalls.Load(), secondaryCalls.Load())
	}
	if got.DeathDate == nil || got.Birthplace != "Somewhere" {
		t.Fatalf("secondary provider's fill missing: %+v", got)
	}
	if got.BirthDate == nil || got.BirthDate.Format("2006-01-02") != "1970-01-02" {
		t.Fatalf("birth date = %v, want the first provider's 1970-01-02", got.BirthDate)
	}
}

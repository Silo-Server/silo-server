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

// Once a provider has filled the name, biography, birth date and photo, the
// remaining providers are not asked; a person it left gaps in still consults
// them and takes what they fill.
func TestPersonRefreshStopsAskingProvidersOncePersonIsComplete(t *testing.T) {
	complete := &PersonDetailResult{Name: "Person", Bio: "Bio", BirthDate: "1970-01-02", PhotoPath: "tmdb://photo.jpg"}
	partial := &PersonDetailResult{Name: "Person", Bio: "Bio", PhotoPath: "tmdb://photo.jpg"}
	secondary := &PersonDetailResult{BirthDate: "1971-03-04", Birthplace: "Somewhere"}

	for _, tc := range []struct {
		name          string
		primary       *PersonDetailResult
		wantSecondary int32
		wantBirthdate bool
	}{
		{name: "complete answer", primary: complete, wantSecondary: 0},
		{name: "birth date missing", primary: partial, wantSecondary: 1, wantBirthdate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newFakePersonRefreshRepo(models.Person{ID: 5, Name: "Person", TmdbID: "5"})
			service := &PersonRefreshService{repo: repo}
			var primaryCalls, secondaryCalls atomic.Int32

			got, err := service.refreshPersonWithProviders(context.Background(), 5, []Provider{
				countingPersonProvider{slug: "tmdb", detail: tc.primary, calls: &primaryCalls},
				countingPersonProvider{slug: "tvdb", detail: secondary, calls: &secondaryCalls},
			})
			if err != nil {
				t.Fatal(err)
			}
			if primaryCalls.Load() != 1 || secondaryCalls.Load() != tc.wantSecondary {
				t.Fatalf("provider calls = %d primary, %d secondary, want 1 and %d", primaryCalls.Load(), secondaryCalls.Load(), tc.wantSecondary)
			}
			if got.BirthDate == nil {
				t.Fatalf("birth date missing from %+v", got)
			}
			if tc.wantBirthdate && got.Birthplace != "Somewhere" {
				t.Fatalf("secondary provider's fill missing: %+v", got)
			}
		})
	}
}

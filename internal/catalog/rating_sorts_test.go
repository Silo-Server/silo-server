package catalog

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/ratingsources"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// ratingSettings is the server setting that turns optional rating sources on,
// read as the policy reads it.
type ratingSettings struct {
	value string
	reads int
}

func (s *ratingSettings) Get(context.Context, string) (string, error) {
	s.reads++
	return s.value, nil
}

// ratingPolicyShowing returns a policy whose plugin declares Rotten Tomatoes
// critic ratings and whose administrator turned them on when shown is set.
func ratingPolicyShowing(shown bool) (*ratingsources.Policy, *ratingSettings) {
	settings := &ratingSettings{}
	if shown {
		settings.value = models.RatingSourceRTCritic
	}
	policy := ratingsources.NewPolicy(settings, func(context.Context) ([]ratingsources.DeclaredSource, error) {
		return []ratingsources.DeclaredSource{{
			RatingSourceDefinition: models.RatingSourceDefinition{Source: models.RatingSourceRTCritic, Name: "RT", Label: "Rotten Tomatoes critics", Scale: 100, Percent: true},
			Provider:               "MDBList",
		}}, nil
	})
	return policy, settings
}

// ratingSortFixture holds the sorts and collections the rating-sort checks read.
type ratingSortFixture struct {
	ctx                        context.Context //nolint:containedctx // the fixture's checks share one background context
	critic, title, newestFirst QuerySort
	smartCritic                *models.LibraryCollection
	smartCriticDefaultTitle    *models.LibraryCollection
	smartCriticDefaultCritic   *models.LibraryCollection
}

func newRatingSortFixture() ratingSortFixture {
	smartCritic := &models.LibraryCollection{
		CollectionType:  "smart",
		QueryDefinition: json.RawMessage(`{"media_scope":"movie","sort":{"field":"rating_rt_critic","order":"desc"},"limit":2}`),
	}
	return ratingSortFixture{
		ctx:         context.Background(),
		critic:      QuerySort{Field: querySortRatingRTCritic, Order: "desc"},
		title:       QuerySort{Field: "title", Order: "asc"},
		newestFirst: QuerySort{Field: "added_at", Order: "desc"},
		smartCritic: smartCritic,
		smartCriticDefaultTitle: &models.LibraryCollection{
			CollectionType:  "smart",
			SortConfig:      json.RawMessage(`{"field":"title","order":"asc"}`),
			QueryDefinition: smartCritic.QueryDefinition,
		},
		smartCriticDefaultCritic: &models.LibraryCollection{
			CollectionType:  "smart",
			SortConfig:      json.RawMessage(`{"field":"rating_rt_critic","order":"asc"}`),
			QueryDefinition: json.RawMessage(`{"media_scope":"movie","sort":{"field":"title","order":"asc"}}`),
		},
	}
}

// checkShown asserts the readers apply a critic sort the administrator shows.
func (f ratingSortFixture) checkShown(t *testing.T, r *CatalogResolver, sel ratingsources.Selection) {
	if HiddenRatingSort(sel, querySortRatingRTCritic) || !SortShown(sel, f.critic) {
		t.Error("a shown critic sort is treated as hidden")
	}
	if got, ok := CollectionOwnOrder(sel, f.critic, true); ok {
		t.Errorf("own order of a smart collection sorted by a shown rating = %+v, want the query's own order", got)
	}
	if got, ok := CollectionDefaultOrder(sel, f.critic, true, f.title, true); !ok || got != f.critic {
		t.Errorf("default order = %+v, %v, want the shown sort_config %+v", got, ok, f.critic)
	}
	if got, ok := r.EffectiveCollectionSort(f.ctx, AccessFilter{}, userstore.CollectionKindLibrary, "c", nil, f.critic); ok {
		t.Errorf("effective sort = %+v, want the query's own shown order", got)
	}
	if got, ok := r.EffectiveCollectionSort(f.ctx, AccessFilter{}, userstore.CollectionKindLibrary, "c", f.smartCriticDefaultCritic.SortConfig, f.title); !ok || got != (QuerySort{Field: querySortRatingRTCritic, Order: "asc"}) {
		t.Errorf("effective sort with a shown critic default = %+v, %v", got, ok)
	}
	if got, ok := r.LibraryCollectionHiddenOwnOrder(f.ctx, f.smartCritic); ok {
		t.Errorf("hidden own order of a shown own sort = %+v, want none", got)
	}
	plan, err := planCustomRowQuery(sel, QueryDefinition{Sort: f.critic, Limit: new(2)}, AccessFilter{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if plan.HasSource() || plan.Def.Sort != f.critic {
		t.Errorf("row plan = sort %+v, source %v, want the stored sort with no membership subquery", plan.Def.Sort, plan.HasSource())
	}
}

// checkHidden asserts the readers skip a critic sort the administrator hides.
func (f ratingSortFixture) checkHidden(t *testing.T, r *CatalogResolver, sel ratingsources.Selection) {
	if !HiddenRatingSort(sel, querySortRatingRTCritic) || SortShown(sel, f.critic) {
		t.Error("a hidden critic sort is treated as shown")
	}
	if got, ok := CollectionOwnOrder(sel, f.critic, true); !ok || got != f.newestFirst {
		t.Errorf("own order = %+v, %v, want %+v", got, ok, f.newestFirst)
	}
	if got, ok := CollectionDefaultOrder(sel, f.critic, true, f.title, true); ok {
		t.Errorf("default order = %+v, want the shown own sort's order", got)
	}
	if got, ok := r.EffectiveCollectionSort(f.ctx, AccessFilter{}, userstore.CollectionKindLibrary, "c", nil, f.critic); !ok || got != f.newestFirst {
		t.Errorf("effective sort = %+v, %v, want %+v", got, ok, f.newestFirst)
	}
	if got, ok := r.LibraryCollectionHiddenOwnOrder(f.ctx, f.smartCritic); !ok || got != f.newestFirst {
		t.Errorf("hidden own order = %+v, %v, want %+v", got, ok, f.newestFirst)
	}
	if got, ok := r.LibraryCollectionHiddenOwnOrder(f.ctx, f.smartCriticDefaultTitle); !ok || got != f.title {
		t.Errorf("hidden own order with a shown creator default = %+v, %v, want %+v", got, ok, f.title)
	}
	plan, err := planCustomRowQuery(sel, QueryDefinition{Sort: f.critic, Limit: new(2)}, AccessFilter{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if !plan.HasSource() || plan.Def.Sort != f.newestFirst {
		t.Errorf("row plan = sort %+v, source %v, want date added newest first over the membership subquery", plan.Def.Sort, plan.HasSource())
	}
}

// A sort by a rating the administrator shows applies in every reader that
// picks a collection's or row's order, and one the administrator hides is
// skipped. The policy declares and enables the source, so the selection read
// runs and not only the pure predicates.
func TestShownRatingSortStillApplies(t *testing.T) {
	f := newRatingSortFixture()
	for _, tc := range []struct {
		name  string
		shown bool
		check func(t *testing.T, r *CatalogResolver, sel ratingsources.Selection)
	}{
		{"shown", true, f.checkShown},
		{"hidden", false, f.checkHidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy, settings := ratingPolicyShowing(tc.shown)
			r := (&CatalogResolver{}).WithRatingSources(policy)
			sel := RatingSelection(f.ctx, policy, f.critic)
			if settings.reads != 1 {
				t.Fatalf("rating setting reads = %d, want the selection read to run once", settings.reads)
			}
			if tc.shown != sel.Shows(models.RatingSourceRTCritic) {
				t.Fatalf("selection shows critic = %v, want %v", !tc.shown, tc.shown)
			}
			if got := RatingSelection(f.ctx, policy, f.title); got.Shows(models.RatingSourceRTCritic) {
				t.Error("a selection read for a sort that is no rating sort shows an optional source")
			}
			tc.check(t, r, sel)
		})
	}
}

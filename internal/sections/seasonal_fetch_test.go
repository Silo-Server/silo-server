package sections

import (
	"context"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/sections/recipes"
)

type fixedClock time.Time

func (f fixedClock) Now() time.Time { return time.Time(f) }

type oneEntrySeasonalList struct{}

func (oneEntrySeasonalList) Get(_ context.Context, listURL string) (SeasonalListSnapshot, bool, error) {
	return SeasonalListSnapshot{ListURL: listURL, Entries: []seasonalListEntry{{TMDB: "1", Type: listEntryMovie}}}, true, nil
}

type countingResolver struct {
	fakeResolver
	calls int
}

func (r *countingResolver) GetByExternalIDs(ctx context.Context, batch catalog.ExternalIDBatch, itemType string) (*catalog.ExternalIDLookup, error) {
	r.calls++
	return r.fakeResolver.GetByExternalIDs(ctx, batch, itemType)
}

// TestEmptySeasonalRowIsNotRebuiltOnEveryLoad pins what a seasonal row with
// nothing to show costs a viewer: one external-ID lookup of its list per
// seasonalEmptyRowTTL rather than one per Home load, which on a large catalog
// took seconds. Past the TTL the row is rebuilt, so a title that becomes
// visible still appears.
func TestEmptySeasonalRowIsNotRebuiltOnEveryLoad(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()

	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	resolver := &countingResolver{}
	f := &Fetcher{SeasonalLists: oneEntrySeasonalList{}, SeasonalResolver: resolver, Clock: fixedClock(now)}
	section := ResolvedSection{
		SectionType: SectionSeasonalThemed,
		ItemLimit:   20,
		Config:      mustJSON(t, recipes.SeasonalThemedParams{Theme: recipes.ThemeChristmas, Mode: "pinned"}),
	}
	load := func() {
		t.Helper()
		got, err := f.FetchOne(t.Context(), section, nil, nil, 1, "profile", catalog.AccessFilter{})
		if err != nil || len(got.Items) != 0 {
			t.Fatalf("FetchOne = %d items, %v; want an empty row", len(got.Items), err)
		}
	}

	load()
	perRebuild := resolver.calls
	if perRebuild == 0 {
		t.Fatal("the first load did not resolve the list")
	}
	f.Clock = fixedClock(now.Add(seasonalEmptyRowTTL - time.Second))
	load()
	if resolver.calls != perRebuild {
		t.Fatalf("a second load within %v made %d more lookups, want none", seasonalEmptyRowTTL, resolver.calls-perRebuild)
	}
	f.Clock = fixedClock(now.Add(seasonalEmptyRowTTL))
	load()
	if resolver.calls != 2*perRebuild {
		t.Fatalf("a load %v later made %d more lookups, want a rebuild (%d)", seasonalEmptyRowTTL, resolver.calls-perRebuild, perRebuild)
	}
}

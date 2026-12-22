package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/sections/recipes"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// countingRecipe counts how often an untitled row is resolved: each time, its
// title comes from the recipe's definition.
type countingRecipe struct {
	recipes.Recipe
	resolved int
}

func (r *countingRecipe) Type() string { return "counted" }

func (r *countingRecipe) Definition() recipes.RecipeDefinition {
	r.resolved++
	return recipes.RecipeDefinition{Presets: []recipes.GalleryPreset{{DisplayName: "Counted"}}}
}

// lockedPage is the page now for a profile that changed the item limit of the
// rows in locked while the page had the rows of then.
func lockedPage(then, now []*sections.PageSection, locked ...string) profilePage {
	var saved []userstore.SectionOverride
	for _, id := range locked {
		saved = append(saved, userstore.SectionOverride{ID: "o-" + id, SectionID: id, ItemLimit: new(7)})
	}
	saved = sections.NormalizeOverrides(sections.SelectedPage{Rows: then}, nil, saved, 0)
	return newProfilePage(sections.SelectedPage{Rows: now}, saved)
}

func TestServerVersionsResolveThePageOnce(t *testing.T) {
	recipe := &countingRecipe{}
	registry := recipes.Default
	t.Cleanup(func() { recipes.Default = registry })
	recipes.Default = recipes.NewRegistry()
	recipes.Register(recipe)

	var rows []*sections.PageSection
	var ids []string
	for i := range 50 {
		id := fmt.Sprintf("s%d", i)
		rows = append(rows, &sections.PageSection{ID: id, Scope: "home", SectionType: "counted", Position: i, ItemLimit: 20, Enabled: true})
		ids = append(ids, id)
	}
	page := lockedPage(rows, rows, ids...)

	recipe.resolved = 0
	listed := page.settingsRows(catalog.AccessFilter{})
	once := recipe.resolved
	recipe.resolved = 0
	page.addServerVersions(listed, catalog.AccessFilter{})

	for _, row := range listed {
		if row.ServerVersion == nil || row.ServerVersion.ItemLimit != 20 || row.ItemLimit != 7 {
			t.Fatalf("row %+v, server version %+v; want the locked row and the server's", row, row.ServerVersion)
		}
	}
	if once == 0 || recipe.resolved > once {
		t.Errorf("describing %d locked rows took %d row resolutions, want at most the %d of listing the page", len(rows), recipe.resolved, once)
	}
}

// Unlocking is offered one row at a time, so whether it would make a row the
// hero depends on the other rows as they are, still locked.
func TestServerVersionHeroCountsOtherRowsAsLocked(t *testing.T) {
	rows := func(featured bool) []*sections.PageSection {
		var rows []*sections.PageSection
		for i, id := range []string{"a", "b", "c"} {
			rows = append(rows, &sections.PageSection{ID: id, Scope: "home", SectionType: sections.SectionRecentlyAdded, Title: id,
				Position: i, ItemLimit: 20, Enabled: true, Featured: featured})
		}
		return rows
	}
	// The administrator features every row after the profile locked two.
	page := lockedPage(rows(false), rows(true), "a", "b")

	listed := page.settingsRows(catalog.AccessFilter{})
	page.addServerVersions(listed, catalog.AccessFilter{})
	for _, row := range listed {
		if row.Featured != (row.ID == "c") {
			t.Errorf("%s is the hero: %v, want c alone", row.ID, row.Featured)
		}
		if row.ID != "c" && (row.ServerVersion == nil || !row.ServerVersion.Featured) {
			t.Errorf("unlocking %s gives %+v, want the hero", row.ID, row.ServerVersion)
		}
	}
}

// Of several entries for one row a save keeps the last, so only that one's list
// is fetched.
func TestSaveFetchesOnlyTheListOfTheKeptEntry(t *testing.T) {
	row := &sections.PageSection{ID: "row", Scope: "home", SectionType: sections.SectionTrendingDiscover, Title: "Trending",
		ItemLimit: 20, Enabled: true, Config: json.RawMessage(`{"source":"tmdb","window":"day"}`)}
	week := SectionOverrideWrite{SectionID: "row", Config: json.RawMessage(`{"source":"tmdb","window":"week"}`)}
	hidden := SectionOverrideWrite{SectionID: "row", Hidden: true}
	for name, tc := range map[string]struct {
		writes []SectionOverrideWrite
		want   int
	}{
		"hidden last": {[]SectionOverrideWrite{week, hidden}, 0},
		"shown last":  {[]SectionOverrideWrite{hidden, week}, 1},
	} {
		save := &sectionSave{q: SectionOverridesQuery{Scope: "home"}, writes: tc.writes, live: sections.SelectedPage{Rows: []*sections.PageSection{row}}}
		if _, err := save.apply(t.Context(), userstore.SectionPage{}); err != nil {
			t.Fatal(err)
		}
		if len(save.trendingConfigs) != tc.want {
			t.Errorf("%s: fetches %v, want %d lists", name, save.trendingConfigs, tc.want)
		}
	}
}

// Collection cleanup waits its time and does not run once the server stops.
func TestRunAfterWaitsAndStopsWithTheServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start, ran := time.Now(), time.Duration(0)
		h := NewSectionHandler(nil, nil)
		h.BaseContext = t.Context()
		h.later(func(context.Context) { ran = time.Since(start) })
		time.Sleep(time.Hour) //nolint:forbidigo // synctest fake clock: sleeping advances time; nothing waits on the real clock.
		synctest.Wait()
		// A save may take as long as the HTTP server's write timeout.
		if ran <= 2*time.Minute {
			t.Errorf("ran after %v, want more than two minutes", ran)
		}

		ctx, stop := context.WithCancel(t.Context())
		stopped := true
		go runAfter(ctx, time.Minute, func(context.Context) { stopped = false })
		time.Sleep(time.Second) //nolint:forbidigo // synctest fake clock: sleeping advances time; nothing waits on the real clock.
		stop()
		time.Sleep(2 * time.Minute) //nolint:forbidigo // synctest fake clock: sleeping advances time; nothing waits on the real clock.
		synctest.Wait()
		if !stopped {
			t.Error("ran after the server stopped")
		}
	})
}

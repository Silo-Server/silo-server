package backup

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/sections"
)

func (f *selectiveFixture) restoreRequest(t *testing.T, req RestoreRequest) *SelectiveReport {
	t.Helper()
	payload, _ := json.Marshal(req)
	result, err := f.svc.ExecuteRestore(t.Context(), RestoreRun{Payload: payload, Fenced: (&testFence{pool: f.pool}).run})
	if err != nil {
		t.Fatal(err)
	}
	return result.(*SelectiveReport)
}

// TestTemplateCollectionsAndHomeSectionsDB backs up template-bundle
// collections and admin page sections, loses some, and restores them on the
// same server:
//
//   - a deleted template collection is created from this server's template with
//     the admin's changes;
//   - an existing template collection takes the backup's changes that differ,
//     never a field the admin changed since that the backup left at the
//     template's default;
//   - a deleted home section comes back with its collection reference mapped to
//     the recreated collection, a changed library section is replaced, and a
//     managed section comes back with its collection and items;
//   - restoring again changes nothing.
func TestTemplateCollectionsAndHomeSectionsDB(t *testing.T) {
	f := newSelectiveFixture(t)
	ctx, pool := t.Context(), f.pool
	bundles := handlers.NewLibraryCollectionHandler(catalog.NewLibraryCollectionRepository(pool), nil, nil, nil)
	targets := f.svc.targets
	targets.TemplateTitle = bundles.TemplateTitle
	targets.TemplateCollection = func(bundleID, templateID string, libraryID int, libraryType string) (TemplateDefaults, error) {
		title, input, needsSetup, ok, err := bundles.TemplateCollectionDefaults(bundleID, templateID, libraryID, libraryType)
		if err == nil && !ok {
			err = ErrTemplateNotAvailable
		}
		return TemplateDefaults{Title: title, Input: input, NeedsSetup: needsSetup}, err
	}
	targets.TemplateCollectionCreated = func(context.Context, string) error { return nil }
	targets.CheckSection = (&handlers.SectionHandler{}).CheckRestoredSection
	f.svc.SetRestoreTargets(targets)

	suffix := randomHex(t, 4)
	library := testLibrary(t, pool, "pages-"+suffix)
	items := []string{"bkpg-" + suffix + "-1", "bkpg-" + suffix + "-2"}
	for _, id := range items {
		testMovie(t, pool, id, "Page "+id, "", library)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM page_sections WHERE title LIKE $1`, "%"+suffix)
		_, _ = pool.Exec(context.Background(), `DELETE FROM library_collections WHERE library_id = $1`, library)
	})
	repo := catalog.NewLibraryCollectionRepository(pool)
	collection := func(input catalog.CreateLibraryCollectionInput) string {
		t.Helper()
		created, err := repo.Create(ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		return created.ID
	}
	template := func(id string) catalog.CreateLibraryCollectionInput {
		t.Helper()
		defaults, err := targets.TemplateCollection("core_defaults", id, library, "movies")
		if err != nil {
			t.Fatal(err)
		}
		return defaults.Input
	}
	page := func(scope string, library *int, sectionType, title, config string) string {
		t.Helper()
		created, err := sections.NewRepository(pool).Create(ctx, &sections.PageSection{Scope: scope, LibraryID: library, Position: 900,
			SectionType: sections.SectionType(sectionType), Title: title + suffix, ItemLimit: 12, Config: json.RawMessage(config), Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		return created.ID
	}
	input := template("tmdb_popular_movies")
	input.Title, input.SortOrder, input.Visibility = "My popular "+suffix, 7, "hidden"
	customized := collection(input)
	input = template("tmdb_top_rated_movies")
	input.Description = "Backup description"
	kept := collection(input)
	managedCollection := collection(catalog.CreateLibraryCollectionInput{LibraryID: library, Slug: "managed-" + suffix, Title: "Managed " + suffix,
		ManagementMode: managementSection, ManagementSource: "sections", ManagementKey: "managed-" + suffix})
	for i, id := range items {
		if err := repo.AddItem(ctx, managedCollection, id, i); err != nil {
			t.Fatal(err)
		}
	}
	// A synced collection's episode and season come back with its titles.
	series, season, episode := "bkpg-"+suffix+"-series", "bkpg-"+suffix+"-s1", "bkpg-"+suffix+"-s1e1"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, series)
	})
	dbExec(t, pool, `INSERT INTO media_items (content_id, type, title) VALUES ($1, 'series', 'Show')`, series)
	dbExec(t, pool, `INSERT INTO seasons (content_id, series_id, season_number) VALUES ($1, $2, 1)`, season, series)
	dbExec(t, pool, `INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title) VALUES ($1, $2, $3, 1, 1, 'One')`, episode, series, season)
	dbExec(t, pool, `INSERT INTO library_collection_items (collection_id, episode_id, position) VALUES ($1, $2, 10)`, managedCollection, episode)
	dbExec(t, pool, `INSERT INTO library_collection_items (collection_id, season_id, position) VALUES ($1, $2, 11)`, managedCollection, season)
	members := append(slices.Clone(items), episode, season)
	featured := page("home", nil, "collection", "Featured ", `{"library_collection_id":"`+customized+`"}`)
	managed := page("home", nil, "collection", "Managed ", `{"library_collection_id":"`+managedCollection+`"}`)
	recent := page("library", &library, "recently_added", "Recent ", `{}`)

	source, err := backupUnderLock(t, f.svc, KindManual)
	if err != nil {
		t.Fatal(err)
	}
	dbExec(t, pool, `DELETE FROM page_sections WHERE id = ANY($1)`, []string{featured, managed})
	dbExec(t, pool, `DELETE FROM library_collections WHERE id = ANY($1)`, []string{customized, managedCollection})
	dbExec(t, pool, `UPDATE page_sections SET title = 'Renamed', section_type = 'recently_released' WHERE id = $1`, recent)
	dbExec(t, pool, `UPDATE library_collections SET title = 'Renamed later', description = '' WHERE id = $1`, kept)

	preview, err := f.svc.Preview(ctx, source.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := previewItem(t, preview, SectionHomeSections, homeSectionItemID(featured)); !got.Selectable ||
		!slices.Equal(got.Requires, []string{SectionCollections + ":" + templateCollectionItemID(customized)}) {
		t.Fatalf("section of a lost collection = %+v", got)
	}
	req := RestoreRequest{BackupID: source.ID, Digest: preview.Digest, Selection: map[string][]string{
		SectionCollections:  {templateCollectionItemID(customized), templateCollectionItemID(kept)},
		SectionHomeSections: {homeSectionItemID(featured), homeSectionItemID(managed), homeSectionItemID(recent)},
	}}
	report := f.restoreRequest(t, req)
	for section, ids := range req.Selection {
		for _, id := range ids {
			if got := reportItem(t, report, section, id); got.Outcome != OutcomeRestored {
				t.Fatalf("%s = %+v, want restored", id, got)
			}
		}
	}

	shown := func(section string) (id string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT config->>'library_collection_id' FROM page_sections WHERE id = $1`, section).Scan(&id); err != nil {
			t.Fatalf("restored section %s: %v", section, err)
		}
		return id
	}
	if n := countRows(t, pool, `SELECT count(*) FROM library_collections WHERE id = $1 AND management_key = $2 AND title = $3 AND visibility = 'hidden' AND sort_order = 7`,
		shown(featured), TemplateManagementKey("core_defaults", "tmdb_popular_movies", library), "My popular "+suffix); n != 1 {
		t.Fatalf("home section shows %q, want the recreated template collection with the admin's changes", shown(featured))
	}
	if n := countRows(t, pool, `SELECT count(*) FROM library_collection_items WHERE collection_id = $1 AND member_id = ANY($2)`, shown(managed), members); n != len(members) {
		t.Fatalf("managed section's collection has %d of its members, want %d", n, len(members))
	}
	if n := countRows(t, pool, `SELECT count(*) FROM page_sections WHERE id = $1 AND title = $2 AND section_type = 'recently_added'`, recent, "Recent "+suffix); n != 1 {
		t.Fatal("the changed library section was not replaced")
	}
	var title, description string
	if err := pool.QueryRow(ctx, `SELECT title, description FROM library_collections WHERE id = $1`, kept).Scan(&title, &description); err != nil ||
		title != "Renamed later" || description != "Backup description" {
		t.Fatalf("existing template collection: title %q description %q, %v; want the later title kept", title, description, err)
	}
	checkChangesNothing(t, f.restoreRequest(t, req))
}

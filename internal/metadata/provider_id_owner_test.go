package metadata

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

func TestIdentityProviderIDsContradict(t *testing.T) {
	for _, tc := range []struct {
		name     string
		itemType string
		a, b     map[string]string
		want     bool
	}{
		{"different TMDB, shared TVDB (#2263)", "movie",
			map[string]string{"tmdb": "125249", "imdb": "tt0035665", "tvdb": "66484"},
			map[string]string{"tmdb": "43506", "imdb": "tt0035664", "tvdb": "66484"}, true},
		{"different IMDb, shared TVDB, one TMDB", "movie",
			map[string]string{"imdb": "tt0035665", "tvdb": "66484"},
			map[string]string{"tmdb": "43506", "imdb": "tt0035664", "tvdb": "66484"}, true},
		{"same IMDb, different TVDB", "movie",
			map[string]string{"imdb": "tt1", "tvdb": "7"},
			map[string]string{"imdb": "tt1", "tvdb": "8"}, false},
		{"same TMDB, remapped TVDB", "movie",
			map[string]string{"tmdb": "949", "tvdb": "2002"},
			map[string]string{"tmdb": "949", "tvdb": "1001"}, false},
		{"only TVDB shared and different", "movie",
			map[string]string{"tvdb": "1", "tmdb": "5"},
			map[string]string{"tvdb": "2", "imdb": "tt1"}, true},
		{"only IMDb shared and equal", "movie",
			map[string]string{"tmdb": "1", "imdb": "tt1"},
			map[string]string{"tvdb": "9", "imdb": "tt1"}, false},
		{"TMDB in its slug URL form", "movie",
			map[string]string{"tmdb": "1931", "imdb": "tt1"},
			map[string]string{"tmdb": "1931-disney-s-adventures-of-the-gummi-bears", "imdb": "tt2"}, false},
		{"different TMDB, one in slug form", "movie",
			map[string]string{"tmdb": "19310"},
			map[string]string{"tmdb": "1931-disney-s-adventures-of-the-gummi-bears"}, true},
		{"nothing shared", "movie", map[string]string{"tmdb": "1"}, map[string]string{"tvdb": "2"}, false},
		{"series: same TVDB, remapped TMDB", "series",
			map[string]string{"tvdb": "368611", "tmdb": "92749", "imdb": "tt10234724"},
			map[string]string{"tvdb": "368611", "tmdb": "92750", "imdb": "tt10234724"}, false},
		{"series: different TVDB, shared TMDB", "series",
			map[string]string{"tvdb": "1", "tmdb": "5"},
			map[string]string{"tvdb": "2", "tmdb": "5"}, true},
		{"series: no TVDB on one side, different TMDB", "series",
			map[string]string{"tmdb": "5", "imdb": "tt1"},
			map[string]string{"tvdb": "2", "tmdb": "6", "imdb": "tt1"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := identityProviderIDsContradict(tc.itemType, tc.a, tc.b); got != tc.want {
				t.Fatalf("identityProviderIDsContradict = %v, want %v", got, tc.want)
			}
		})
	}
}

// A series anchors on TVDB, so a copy matched with a corrected TMDB mapping
// still finds the series it shares a TVDB ID with, even one first anchored on
// TMDB. A movie with the same IDs is a different title.
func TestFindExistingByProviderIDsDecidesSeriesOnTVDB(t *testing.T) {
	h := newTestHarness()
	ctx := context.Background()
	providerRepo := newFakeProviderIDRepo()
	for _, item := range []*models.MediaItem{
		{ContentID: "series-tmdb-92749", Type: "series", Title: "Moon Knight", Status: "matched"},
		{ContentID: "movie-tmdb-92749", Type: "movie", Title: "Moon Knight", Status: "matched"},
	} {
		item.Studios, item.Networks, item.Countries, item.Genres = []string{}, []string{}, []string{}, []string{}
		if err := h.itemRepo.Upsert(ctx, item); err != nil {
			t.Fatalf("upsert %s: %v", item.ContentID, err)
		}
		providerRepo.set(item.ContentID,
			&models.MediaItemProviderID{ContentID: item.ContentID, ItemType: item.Type, Provider: "tmdb", ProviderID: "92750"},
			&models.MediaItemProviderID{ContentID: item.ContentID, ItemType: item.Type, Provider: "tvdb", ProviderID: "368611"})
	}
	h.service.providerIDRepo = providerRepo
	ids := map[string]string{"tvdb": "368611", "tmdb": "92749"}

	series, err := h.service.findExistingByProviderIDs(ctx, ids, "series", "")
	if err != nil {
		t.Fatalf("findExistingByProviderIDs series: %v", err)
	}
	if series == nil || series.ContentID != "series-tmdb-92749" {
		t.Fatalf("series owner = %#v, want series-tmdb-92749", series)
	}
	movie, err := h.service.findExistingByProviderIDs(ctx, ids, "movie", "")
	if err != nil {
		t.Fatalf("findExistingByProviderIDs movie: %v", err)
	}
	if movie != nil {
		t.Fatalf("movie owner = %s, want none: its TMDB ID differs", movie.ContentID)
	}
}

// The scanner's tag lookup can hit a different series first (TMDB before
// TVDB) and refuse it. The matched series at the tags' own content ID is then
// linked, not reset to a provisional skeleton.
func TestCreateOrFindSkeleton_RefusedTagHitKeepsMatchedAnchor(t *testing.T) {
	h := newTestHarness()
	ctx := t.Context()
	for _, item := range []*models.MediaItem{
		{ContentID: "series-tvdb-1", Type: "series", Title: "Neighbor Show", Status: "matched", TmdbID: "5", TvdbID: "1"},
		{ContentID: "series-tvdb-2", Type: "series", Title: "Example Show", Status: "matched", TmdbID: "6"},
	} {
		item.Studios, item.Networks, item.Countries, item.Genres = []string{}, []string{}, []string{}, []string{}
		if err := h.itemRepo.Upsert(ctx, item); err != nil {
			t.Fatalf("upsert %s: %v", item.ContentID, err)
		}
	}
	root := "/tv/Example Show [tmdbid-5][tvdbid-2]"
	file := &models.MediaFile{
		ID: 1, MediaFolderID: 10, FilePath: root + "/Season 01/Example Show - S01E01.mkv",
		BaseTitle: "Example Show", BaseType: "series", ObservedRootPath: root, CanonicalRootPath: root,
	}

	skeleton, err := h.service.createOrFindSkeleton(ctx, file, 10, "/tv")
	if err != nil {
		t.Fatal(err)
	}
	if skeleton.ContentID != "series-tvdb-2" || skeleton.IsNew {
		t.Fatalf("skeleton = %s (new %v), want the existing series-tvdb-2", skeleton.ContentID, skeleton.IsNew)
	}
	item, err := h.itemRepo.GetByID(ctx, "series-tvdb-2")
	if err != nil {
		t.Fatal(err)
	}
	if item.Status != "matched" || item.Title != "Example Show" {
		t.Fatalf("series-tvdb-2 is %q %q, want the matched Example Show", item.Status, item.Title)
	}
}

// lookupStubProvider describes a title only to a request that carries its ID.
type lookupStubProvider struct {
	remoteStubProvider
	key, id string
}

func (p *lookupStubProvider) GetMetadata(ctx context.Context, req MetadataRequest) (*MetadataResult, error) {
	if req.ProviderIDs[p.key] != p.id {
		return nil, nil
	}
	return p.remoteStubProvider.GetMetadata(ctx, req)
}

// A refresh can try to rebind a matched item with no stored IDs, rename
// a local one, or hit the provider ID constraint when it saves the item.
// Each case needs two real library memberships and a provider refresh. A later
// provider must not be asked about the other title through the shared ID.
func TestRefreshKeepsMatchedItemsSeparateDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(pool)
	for _, tc := range []struct {
		name, kind, prefix string
		mode               RefreshMode
	}{
		{"local series", "series", "local-", ModeScheduledRefresh},
		{"previously renamed series", "series", "series-imdb-tt", ModeManualRefresh},
		{"movie without stored IDs", "movie", "local-", ModeScheduledRefresh},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			n := fmt.Sprintf("%09d", time.Now().UnixNano()%1_000_000_000)
			owner, source, imdb := tc.kind+"-tmdb-"+n, tc.prefix+n, "tt"+n
			ownerIDs := map[string]string{"imdb": imdb, "tmdb": n}
			sourceIDs := map[string]string{}
			offered := map[string]string{"imdb": imdb}
			if tc.kind == "series" {
				owner = "series-tvdb-" + n
				ownerIDs["tvdb"] = n
				sourceIDs["youtube"] = "channel-" + n
				offered["other"] = "other-" + n
			}
			first := f.seedMatchedTitle(t, tc.kind, owner, ownerIDs)
			second := f.seedMatchedTitle(t, tc.kind, source, sourceIDs)
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), "DELETE FROM media_items WHERE content_id = ANY($1)", []string{owner, source, tc.kind + "-imdb-" + imdb})
			})

			remote := &remoteStubProvider{slug: "youtube", metadata: &MetadataResult{
				HasMetadata: true, Title: "Updated", Overview: "Fresh details", ProviderIDs: offered,
			}}
			other := &lookupStubProvider{key: "imdb", id: imdb, remoteStubProvider: remoteStubProvider{slug: "other-title", metadata: &MetadataResult{
				HasMetadata: true, Tagline: "The other title",
			}}}
			result, err := f.service.ProcessWithProviders(ctx, ProcessRequest{
				ContentID: source, Language: "en", Mode: tc.mode,
			}, []Provider{remote, other})
			if err != nil {
				t.Fatalf("refresh: %v", err)
			}
			if result.ContentID != source {
				t.Fatalf("refresh wrote %s, want %s", result.ContentID, source)
			}
			if tc.kind == "series" {
				sourceIDs["other"] = offered["other"]
			}
			if tc.mode == ModeManualRefresh {
				// A Complete Refresh can then rebind the folder onto the IMDb
				// owner. Neither it, its fallback after a provider outage, nor the
				// scheduled retry may save the channel's metadata on that owner,
				// also when another provider repeats the channel's IDs.
				offered["youtube"] = sourceIDs["youtube"]
				repeats := &remoteStubProvider{slug: "ratings", metadata: &MetadataResult{HasMetadata: true, ProviderIDs: offered}}
				f.service.SetStaticProviders("en", remote, repeats, transientRemote{slug: "unavailable"})
				if err := f.service.RebuildItemForLibrary(ctx, owner, second); err == nil {
					t.Fatal("the rebuild accepted the channel's metadata on the IMDb owner")
				}
				if err := f.service.refreshTarget(ctx, RefreshTargetItem, owner, second, ModeScheduledRefresh, false, false); err == nil {
					t.Fatal("the scheduled retry accepted the channel's metadata on the IMDb owner")
				}
			}
			check := func(id string, folder int, overview string, want map[string]string) {
				t.Helper()
				item, err := f.items.GetByID(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				if item.ImdbID != want["imdb"] || item.Overview != overview || item.Tagline != "" {
					t.Errorf("%s has IMDb %q, overview %q and tagline %q", id, item.ImdbID, item.Overview, item.Tagline)
				}
				if got, err := f.service.loadDurableProviderIDs(ctx, id); err != nil || !maps.Equal(got, want) {
					t.Errorf("%s IDs = %v, %v, want %v", id, got, err, want)
				}
				if got, err := f.service.libraryRepo.GetFolderIDsForItem(ctx, id); err != nil || !slices.Equal(got, []int{folder}) {
					t.Errorf("%s libraries = %v, %v, want [%d]", id, got, err, folder)
				}
			}
			check(source, second, "Fresh details", sourceIDs)
			check(owner, first, "", ownerIDs)
		})
	}
}

// seedMatchedTitle stores a matched item that holds ids and belongs to a new
// library, whose folder ID it returns.
func (f *identifyLockFixture) seedMatchedTitle(t *testing.T, kind, id string, ids map[string]string) int {
	t.Helper()
	folderType := "movies"
	if kind == "series" {
		folderType = "series"
	}
	folder := insertTestFolder(t, f.pool, folderType)
	if err := f.items.Upsert(t.Context(), &models.MediaItem{
		ContentID: id, Type: kind, Status: "matched", Title: id, Year: 2001, DefaultMetadataLanguage: "en",
		ImdbID: ids["imdb"], TmdbID: ids["tmdb"], TvdbID: ids["tvdb"],
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.providerIDs.ReplaceByContentID(t.Context(), id, ids); err != nil {
		t.Fatal(err)
	}
	if err := f.service.libraryRepo.Upsert(t.Context(), id, folder, time.Now()); err != nil {
		t.Fatal(err)
	}
	return folder
}

// Keeping matched titles apart must not undo what an admin chose, in an NFO or
// the metadata editor, or leave a title's second copy, identified for the first
// time, in the catalog on its own.
func TestRefreshKeepsNamedSharedIDsDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(pool)
	for _, tc := range []struct {
		name     string
		offered  []string // the IDs the provider finds
		searches bool     // TVDB and TMDB each find the show; only TMDB's ID is held
		nfo      bool     // the local files name the IMDb ID
		edit     bool     // an admin types the IMDb ID of an item with a plugin ID
	}{
		{name: "second copy identified for the first time", offered: []string{"tmdb", "imdb"}},
		{name: "second copy found by two searches", searches: true},
		{name: "ID named by an NFO", offered: []string{"imdb"}, nfo: true},
		{name: "ID typed by an admin", offered: []string{"imdb"}, edit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			// A TMDB ID has no leading zero.
			n := fmt.Sprint(100_000_000 + time.Now().UnixNano()%900_000_000)
			ids := map[string]string{"imdb": "tt" + n, "tmdb": n}
			// The owner matched on its IMDb ID and gained the TMDB ID later.
			owner, source := "movie-imdb-tt"+n, "local-"+n
			var stored map[string]string
			if tc.edit {
				source, stored = n, map[string]string{"youtube": "video-" + n}
			}
			kind := "movie"
			if tc.searches {
				kind, owner, ids = "series", "series-tmdb-"+n, map[string]string{"tmdb": n}
			}
			f.seedMatchedTitle(t, kind, owner, ids)
			f.seedMatchedTitle(t, kind, source, stored)
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), "DELETE FROM media_items WHERE content_id = ANY($1)", []string{owner, source, "series-tvdb-" + n})
			})
			if tc.edit {
				imdb := ids["imdb"]
				if err := f.items.UpdateMetadata(ctx, source, &catalog.MetadataUpdate{ImdbID: &imdb}); err != nil {
					t.Fatal(err)
				}
			}
			offered := map[string]string{}
			for _, key := range tc.offered {
				offered[key] = ids[key]
			}
			chain := []Provider{&remoteStubProvider{slug: "remote", metadata: &MetadataResult{
				HasMetadata: true, Title: "Updated", ProviderIDs: offered,
			}}}
			if tc.searches {
				chain = nil
				for _, slug := range []string{"tvdb", "tmdb"} {
					found := map[string]string{slug: n}
					chain = append(chain, &lookupStubProvider{key: slug, id: n, remoteStubProvider: remoteStubProvider{
						slug:          slug,
						searchResults: []SearchResult{{Provider: slug, Name: source, Year: 2001, ProviderIDs: found}},
						metadata:      &MetadataResult{HasMetadata: true, Title: source, ProviderIDs: found},
					}})
				}
			}
			if tc.nfo {
				chain = append([]Provider{&localHintStubProvider{hints: map[string]string{"imdb": ids["imdb"]}}}, chain...)
			}
			result, err := f.service.ProcessWithProviders(ctx, ProcessRequest{
				ContentID: source, Language: "en", Mode: ModeScheduledRefresh,
			}, chain)
			if !tc.edit {
				if err != nil || result.ContentID != owner {
					t.Fatalf("refresh = %+v, %v, want the copy merged into %s", result, err, owner)
				}
				return
			}
			if err == nil {
				t.Error("the refresh succeeded without the ID the admin typed")
			}
			item, err := f.items.GetByID(ctx, source)
			if err != nil {
				t.Fatal(err)
			}
			if item.ImdbID != ids["imdb"] {
				t.Errorf("IMDb ID = %q, want the admin's %q", item.ImdbID, ids["imdb"])
			}
		})
	}
}

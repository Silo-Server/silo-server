package metadata

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

func TestProviderOwnerRequestEligibility(t *testing.T) {
	request := providerOwnerRequest{itemType: "movie", ids: map[string]string{"tmdb": "603", "tvdb": "7"}}
	column := request
	column.columnFallback = true
	movie := models.MediaItem{Type: "movie", Status: "matched", TmdbID: "603"}
	for _, tc := range []struct {
		name    string
		request providerOwnerRequest
		item    models.MediaItem
		stored  map[string]string
		want    bool
	}{
		{"matched durable owner", request, movie, map[string]string{"tvdb": "7"}, true},
		{"no longer matched", request, models.MediaItem{Type: "movie", Status: "pending"}, map[string]string{"tmdb": "603"}, false},
		{"wrong type", request, models.MediaItem{Type: "series", Status: "matched"}, map[string]string{"tmdb": "603"}, false},
		{"durable claim lost despite matching column", request, movie, nil, false},
		{"shared TVDB but different durable TMDB", request, movie, map[string]string{"tvdb": "7", "tmdb": "604"}, false},
		{"column fallback", column, movie, nil, true},
		{"matching column with equivalent durable slug", column, movie, map[string]string{"tmdb": "603-the-matrix"}, true},
		{"equivalent slug is not the requested durable claim", request, movie, map[string]string{"tmdb": "603-the-matrix"}, false},
		{"equivalent slug without a matching column", column, models.MediaItem{Type: "movie", Status: "matched"}, map[string]string{"tmdb": "603-the-matrix"}, false},
		{"matching TVDB column superseded despite equivalent TMDB", column, models.MediaItem{Type: "movie", Status: "matched", TvdbID: "7"},
			map[string]string{"tmdb": "603-the-matrix", "tvdb": "8"}, false},
		{"column no longer holds requested ID", column, models.MediaItem{Type: "movie", Status: "matched"}, nil, false},
		{"durable row overrides column", column, movie, map[string]string{"tmdb": "604"}, false},
		{"canonical ISBN", providerOwnerRequest{itemType: "ebook", ids: map[string]string{"isbn": "0-306-40615-2"}},
			models.MediaItem{Type: "ebook", Status: "matched"}, map[string]string{"isbn": "9780306406157"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.request.eligible(&tc.item, tc.stored); got != tc.want {
				t.Fatalf("eligible = %v, want %v", got, tc.want)
			}
		})
	}
}

// Each matched item holds just one requested ID, so both qualify. Only
// recovery ranks the merge targets by the content type's anchor precedence.
func TestProviderOwnerRecoveryPrefersAnchor(t *testing.T) {
	for _, tc := range []struct {
		kind, preferred, other string
	}{
		{"series", "tvdb", "tmdb"},
		{"movie", "imdb", "tvdb"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			h := newTestHarness()
			ids := map[string]string{tc.preferred: "123", tc.other: "456"}
			for key, id := range ids {
				item := &models.MediaItem{ContentID: key, Type: tc.kind, Status: "matched"}
				seedProviderIdentity(t, h, item, []string{key, id}, nil)
			}
			var conflicts providerIDConflicts
			got, err := h.service.findProviderIDOwner(t.Context(), ids, tc.kind, "", &conflicts)
			if err != nil || got == nil || got.ContentID != tc.preferred {
				t.Fatalf("recovery owner = %v, %v, want %s", got, err, tc.preferred)
			}
			if other := conflicts.otherOwners[tc.other]; other == nil || other.ContentID != tc.other {
				t.Fatalf("missing secondary owner for %s", tc.other)
			}
			got, err = h.service.findExistingByProviderIDs(t.Context(), ids, tc.kind, "")
			if err != nil || got == nil || got.ContentID != tc.other {
				t.Fatalf("ordinary lookup = %v, %v, want %s", got, err, tc.other)
			}
		})
	}
}

func TestProviderOwnerRecoverySkipsProvisionalColumn(t *testing.T) {
	h := newTestHarness()
	seedProviderIdentity(t, h, &models.MediaItem{
		ContentID: "pending", Type: "movie", Status: "unmatched", TmdbID: "603",
	}, nil, nil)
	seedProviderIdentity(t, h, &models.MediaItem{
		ContentID: "confirmed", Type: "movie", Status: "matched", ImdbID: "tt0133093",
	}, nil, nil)

	ids := map[string]string{"tmdb": "603", "imdb": "tt0133093"}
	var conflicts providerIDConflicts
	got, err := h.service.findProviderIDOwner(t.Context(), ids, "movie", "", &conflicts)
	if err != nil || got == nil || got.ContentID != "confirmed" || !conflicts.columnFallback {
		t.Fatalf("recovery owner = %v, %v, column fallback = %t, want confirmed via column", got, err, conflicts.columnFallback)
	}
}

func TestProviderOwnerRecoveryRejectsSupersededColumn(t *testing.T) {
	h := newTestHarness()
	item := &models.MediaItem{ContentID: "movie-603", Type: "movie", Status: "matched", TvdbID: "7"}
	seedProviderIdentity(t, h, item, []string{"tmdb", "603-the-matrix", "tvdb", "8"}, nil)
	ids := map[string]string{"tmdb": "603", "tvdb": "7"}

	// The TMDB slug agrees on the title, but the only exact column hit
	// has been superseded by the movie's durable TVDB ID.
	got, err := h.service.findProviderIDOwner(t.Context(), ids, "movie", "", &providerIDConflicts{})
	if err != nil || got != nil {
		t.Fatalf("recovery lookup = %v, %v, want no owner", got, err)
	}
	got, err = h.service.findExistingByProviderIDs(t.Context(), ids, "movie", "")
	if err != nil || got == nil || got.ContentID != item.ContentID {
		t.Fatalf("ordinary lookup = %v, %v, want %s", got, err, item.ContentID)
	}
}

func TestProviderRetryRequiresUnchangedIdentity(t *testing.T) {
	before := providerIdentitySnapshot{stored: map[string]string{"tmdb": "603", "tvdb": "7"}}
	before.row.contentID, before.row.tmdb = "movie-603", "603"
	current := before
	current.stored = map[string]string{"tvdb": "7", "tmdb": "603"}
	if !before.matches(current) {
		t.Fatal("unchanged survivor rejected")
	}
	current.stored["tvdb"] = "8"
	if before.matches(current) {
		t.Fatal("retry accepted a different secondary ID despite a shared TMDB ID")
	}
	current = before
	current.row.imdb = "tt0133093"
	if before.matches(current) {
		t.Fatal("retry accepted a changed column with unchanged durable IDs")
	}
}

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

package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// recordingPreviewFetcher records who a preview fetched for.
type recordingPreviewFetcher struct {
	calls     int
	resolved  sections.ResolvedSection
	userID    int
	profileID string
	filter    catalog.AccessFilter
	// libraryIDs is the library_ids scope the last fetch got.
	libraryIDs []int
}

func (f *recordingPreviewFetcher) FetchOne(_ context.Context, resolved sections.ResolvedSection, _ *int, libraryIDs []int, userID int, profileID string, filter catalog.AccessFilter) (sections.SectionWithItems, error) {
	f.calls++
	f.resolved, f.userID, f.profileID, f.filter, f.libraryIDs = resolved, userID, profileID, filter, libraryIDs
	return sections.SectionWithItems{ResolvedSection: resolved}, nil
}

func createPersonalCollection(t *testing.T, store userstore.UserStore, creator string, shared bool) string {
	t.Helper()
	c, err := store.CreateCollection(context.Background(), userstore.CreateCollectionInput{CreatorProfileID: creator, Name: "Picks of " + creator, CollectionType: "manual", IsShared: shared})
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}
	return c.ID
}

// The administrator previews a row as the addressed profile: the fetcher gets
// the profile's account, id and library access, not the administrator's, and
// the row may name the profile's own or a shared personal collection but not
// another profile's unshared one or another account's. It catches a preview
// that fetches for the caller, and one that lets a row show a collection the
// profile could never open.
func TestPreviewAccountProfileSectionFetchesAsTheProfile(t *testing.T) {
	family := newAccountProfileStore(t, "family", "p-main", "p-kid")
	other := newAccountProfileStore(t, "other", "p-other")
	own := createPersonalCollection(t, family, "p-kid", false)
	shared := createPersonalCollection(t, family, "p-main", true)
	private := createPersonalCollection(t, family, "p-main", false)
	elsewhere := createPersonalCollection(t, other, "p-other", true)

	fetcher := &recordingPreviewFetcher{}
	h := &SectionHandler{StoreProvider: accountStores{7: family, 8: other}, previewFetcher: fetcher}
	// The administrator's own request scope is unrestricted; the profile's is not.
	ctx := access.SetScope(adminContext(), access.Scope{UserID: 1, ProfileID: "p-admin"})
	viewer := access.Scope{UserID: 7, ProfileID: "p-kid", LibrariesRestricted: true, AllowedLibraryIDs: []int{5}}
	q := SectionOverridesQuery{UserID: 7, ProfileID: "p-kid"}
	preview := func(collectionID string) error {
		_, err := h.PreviewAccountProfileSection(ctx, q, viewer, AdminSectionPreviewRequest{
			SectionType: string(sections.SectionCollection),
			Config:      json.RawMessage(`{"user_collection_id":"` + collectionID + `"}`),
		})
		return err
	}

	for _, id := range []string{own, shared} {
		if err := preview(id); err != nil {
			t.Fatalf("preview of a collection the profile sees: %v", err)
		}
	}
	if fetcher.userID != 7 || fetcher.profileID != "p-kid" || !slices.Equal(fetcher.filter.AllowedLibraryIDs, []int{5}) {
		t.Errorf("fetched for user %d profile %q libraries %v, want 7, p-kid, [5]", fetcher.userID, fetcher.profileID, fetcher.filter.AllowedLibraryIDs)
	}
	if !fetcher.resolved.IsCustom {
		t.Error("preview fetched as an admin row; a row of collections would drop the profile's personal collections")
	}

	calls := fetcher.calls
	for name, id := range map[string]string{"another profile's unshared": private, "another account's": elsewhere, "a missing": "c-missing"} {
		err := preview(id)
		if refErr, ok := errors.AsType[*SectionCollectionRefError](err); !ok || refErr.Member != "config.user_collection_id" {
			t.Errorf("preview naming %s collection = %v, want a SectionCollectionRefError at config.user_collection_id", name, err)
		}
	}
	if fetcher.calls != calls {
		t.Errorf("a preview naming a collection the profile can't see reached the fetcher")
	}
	// library_ids keeps only libraries the profile may open, empty but
	// non-nil when it may open none of them.
	for _, tc := range []struct{ sent, want []int }{{[]int{3, 5}, []int{5}}, {[]int{3}, []int{}}} {
		if _, err := h.PreviewAccountProfileSection(ctx, q, viewer, AdminSectionPreviewRequest{SectionType: string(sections.SectionRecentlyAdded), LibraryIDs: tc.sent}); err != nil {
			t.Fatal(err)
		}
		if fetcher.libraryIDs == nil || !slices.Equal(fetcher.libraryIDs, tc.want) {
			t.Errorf("library_ids %v fetched as %#v, want %v", tc.sent, fetcher.libraryIDs, tc.want)
		}
	}
	calls = fetcher.calls

	// A library page the profile cannot open answers 404, as its baseline does.
	_, err := h.PreviewAccountProfileSection(ctx, q, viewer, AdminSectionPreviewRequest{SectionType: string(sections.SectionRecentlyAdded), LibraryID: new(6)})
	if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.Status != http.StatusNotFound {
		t.Errorf("preview of a library page the profile cannot open = %v, want 404", err)
	}
	if fetcher.calls != calls {
		t.Errorf("a refused preview reached the fetcher")
	}
}

// The baseline of another account's profile follows that profile's scope,
// not the request's. It catches a baseline that still reads the caller's
// scope from ctx, which would list rows the profile cannot see.
func TestAccountProfileBaselineUsesTheProfilesScope(t *testing.T) {
	family := newAccountProfileStore(t, "family", "p-kid")
	h := &SectionHandler{
		StoreProvider: accountStores{7: family},
		sectionLister: &stubSectionScopeLister{all: []*sections.PageSection{
			{ID: "s-home", Scope: "home", SectionType: sections.SectionContinueWatching, Title: "Continue Watching", Enabled: true},
			{ID: "s-kids", Scope: "home", Position: 1, SectionType: sections.SectionRecentlyAdded, Title: "Kids", Config: json.RawMessage(`{"library_ids":[2]}`), Enabled: true},
		}},
	}
	ctx := access.SetScope(adminContext(), access.Scope{UserID: 1, ProfileID: "p-admin"})
	viewer := access.Scope{UserID: 7, ProfileID: "p-kid", LibrariesRestricted: true, AllowedLibraryIDs: []int{1}}

	got, err := h.GetAccountProfileSectionBaseline(ctx, SectionOverridesQuery{UserID: 7, ProfileID: "p-kid", Scope: "home"}, nil, viewer)
	if err != nil {
		t.Fatalf("GetAccountProfileSectionBaseline: %v", err)
	}
	if !slices.Equal(got.SectionIDs, []string{"s-home"}) || len(got.VisibleSections) != 1 || got.VisibleSections[0].ID != "s-home" {
		t.Errorf("baseline = %v / %+v, want only s-home", got.SectionIDs, got.VisibleSections)
	}
}

// A Home preview of another account's profile leaves out the titles that
// profile has played when it hides watched items on Home, as its own Home
// does; a library page, and a profile that keeps them, show every title. It
// catches a preview that lists rows the profile's Home would cut, and one
// that reads the administrator's preference or watch state.
func TestPreviewAccountProfileSectionHidesWatchedOnHome(t *testing.T) {
	family := newAccountProfileStore(t, "family", "p-kid")
	if err := family.MarkWatched(t.Context(), "p-kid", "m-seen", 100); err != nil {
		t.Fatal(err)
	}
	h := &SectionHandler{
		StoreProvider:  accountStores{7: family},
		previewFetcher: itemPreviewFetcher{{ContentID: "m-seen", Type: "movie"}, {ContentID: "m-new", Type: "movie"}},
	}
	q := SectionOverridesQuery{UserID: 7, ProfileID: "p-kid"}
	// The administrator's own scope keeps watched titles.
	ctx := access.SetScope(adminContext(), access.Scope{UserID: 1, ProfileID: "p-admin", NextUpMode: "separate"})
	shown := func(hides bool, library *int) []string {
		t.Helper()
		viewer := access.Scope{UserID: 7, ProfileID: "p-kid", NextUpMode: "separate", HideWatchedItemsOnHome: hides}
		got, err := h.PreviewAccountProfileSection(ctx, q, viewer, AdminSectionPreviewRequest{SectionType: string(sections.SectionRecentlyAdded), LibraryID: library})
		if err != nil {
			t.Fatal(err)
		}
		ids := make([]string, 0, len(got.Items))
		for _, item := range got.Items {
			ids = append(ids, item.ContentID)
		}
		return ids
	}

	if got := shown(true, nil); !slices.Equal(got, []string{"m-new"}) {
		t.Errorf("Home preview for a profile hiding watched titles = %v, want [m-new]", got)
	}
	if got := shown(true, new(5)); !slices.Equal(got, []string{"m-seen", "m-new"}) {
		t.Errorf("library page preview = %v, want both titles", got)
	}
	if got := shown(false, nil); !slices.Equal(got, []string{"m-seen", "m-new"}) {
		t.Errorf("Home preview for a profile keeping watched titles = %v, want both titles", got)
	}
}

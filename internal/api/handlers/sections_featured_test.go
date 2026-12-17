package handlers

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

func TestSaveProfileOverridesClearsThePreviousHero(t *testing.T) {
	store := newAccountProfileStore(t, "family", "p-kid")
	admin := []*sections.PageSection{
		{ID: "a", Scope: "home", Position: 0, SectionType: sections.SectionRecentlyAdded, Title: "A", Featured: true, Enabled: true, Config: json.RawMessage(`{}`)},
		{ID: "b", Scope: "home", Position: 1, SectionType: sections.SectionRecentlyAdded, Title: "B", Enabled: true, Config: json.RawMessage(`{}`)},
	}
	h := &SectionHandler{
		StoreProvider: accountStores{1: store},
		sectionReader: stubSectionReader{"a": admin[0], "b": admin[1]},
		sectionLister: &stubSectionScopeLister{all: admin},
	}
	q := SectionOverridesQuery{UserID: 1, ProfileID: "p-kid", Scope: "home"}
	writes := []SectionOverrideWrite{{ID: "o-b", SectionID: "b", Featured: new(true)}}
	if err := h.SaveAccountProfileOverrides(adminContext(), q, access.Scope{}, nil, writes); err != nil {
		t.Fatalf("save: %v", err)
	}

	saved, err := store.ListSectionOverrides(t.Context(), "p-kid", "home", "")
	if err != nil {
		t.Fatal(err)
	}
	bySection := map[string]*bool{}
	for _, o := range saved {
		bySection[o.SectionID] = o.Featured
	}
	if bySection["a"] == nil || *bySection["a"] {
		t.Fatalf("admin hero a override = %v, want false", bySection["a"])
	}
	if bySection["b"] == nil || !*bySection["b"] {
		t.Fatalf("new hero b override = %v, want true", bySection["b"])
	}

	resolved, err := h.ResolveAccountProfileSectionSettings(adminContext(), q, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(resolved) != 2 || resolved[0].Featured || !resolved[1].Featured {
		t.Fatalf("resolved settings = %+v, want only b featured", resolved)
	}
}

func TestSaveProfileOverridesClearsAKeptHeroOverrideOnAnotherRow(t *testing.T) {
	store := newAccountProfileStore(t, "family", "p-kid")
	admin := []*sections.PageSection{
		{ID: "a", Scope: "home", Position: 0, SectionType: sections.SectionRecentlyAdded, Title: "A", Enabled: true, Config: json.RawMessage(`{}`)},
		{ID: "b", Scope: "home", Position: 1, SectionType: sections.SectionRecentlyAdded, Title: "B", Enabled: true, Config: json.RawMessage(`{}`)},
	}
	owned := userstore.SectionOverride{ID: "hero-row", ProfileID: "p-kid", Scope: "home", IsUserAdded: true, SectionType: string(sections.SectionRecentlyAdded), UserSectionType: string(sections.SectionRecentlyAdded), UserTitle: "Mine", Featured: new(true), Position: new(2), UserConfig: `{}`}
	if err := store.SaveSectionOverrides(t.Context(), "p-kid", "home", "", nil, []userstore.SectionOverride{owned}); err != nil {
		t.Fatal(err)
	}
	h := &SectionHandler{
		StoreProvider: accountStores{1: store},
		sectionReader: stubSectionReader{"a": admin[0], "b": admin[1]},
		sectionLister: &stubSectionScopeLister{all: admin},
	}
	q := SectionOverridesQuery{UserID: 1, ProfileID: "p-kid", Scope: "home"}
	// The editor listed the page rows; the profile's own row was not named in a
	// write and is kept by listed_ids, but it is no longer the hero.
	writes := []SectionOverrideWrite{{ID: "o-b", SectionID: "b", Featured: new(true)}}
	listed := []string{"a", "b"}
	if err := h.SaveAccountProfileOverrides(adminContext(), q, access.Scope{}, listed, writes); err != nil {
		t.Fatalf("save: %v", err)
	}
	saved, err := store.ListSectionOverrides(t.Context(), "p-kid", "home", "")
	if err != nil {
		t.Fatal(err)
	}
	foundKept := false
	for _, o := range saved {
		if o.ID == "hero-row" {
			foundKept = true
			if o.Featured == nil || *o.Featured {
				t.Fatalf("kept hero row = %+v, want featured false", o)
			}
		}
		if o.SectionID == "b" && (o.Featured == nil || !*o.Featured) {
			t.Fatalf("new hero b = %+v, want featured true", o)
		}
	}
	if !foundKept {
		t.Fatalf("kept hero row missing from %+v", saved)
	}
}

func TestSaveProfileOverridesPrefersTheNewHeroOverAnEchoedOldHero(t *testing.T) {
	store := newAccountProfileStore(t, "family", "p-kid")
	admin := []*sections.PageSection{
		{ID: "a", Scope: "home", Position: 0, SectionType: sections.SectionRecentlyAdded, Title: "A", Featured: true, Enabled: true, Config: json.RawMessage(`{}`)},
		{ID: "b", Scope: "home", Position: 1, SectionType: sections.SectionRecentlyAdded, Title: "B", Enabled: true, Config: json.RawMessage(`{}`)},
	}
	h := &SectionHandler{
		StoreProvider: accountStores{1: store},
		sectionReader: stubSectionReader{"a": admin[0], "b": admin[1]},
		sectionLister: &stubSectionScopeLister{all: admin},
	}
	q := SectionOverridesQuery{UserID: 1, ProfileID: "p-kid", Scope: "home"}
	// A stale whole-page save still carries the old hero A after the new hero B.
	writes := []SectionOverrideWrite{
		{ID: "o-b", SectionID: "b", Featured: new(true)},
		{ID: "o-a", SectionID: "a", Featured: new(true)},
	}
	if err := h.SaveAccountProfileOverrides(adminContext(), q, access.Scope{}, nil, writes); err != nil {
		t.Fatalf("save: %v", err)
	}
	saved, err := store.ListSectionOverrides(t.Context(), "p-kid", "home", "")
	if err != nil {
		t.Fatal(err)
	}
	bySection := map[string]*bool{}
	for _, o := range saved {
		bySection[o.SectionID] = o.Featured
	}
	if bySection["a"] == nil || *bySection["a"] {
		t.Fatalf("old hero a = %v, want false", bySection["a"])
	}
	if bySection["b"] == nil || !*bySection["b"] {
		t.Fatalf("new hero b = %v, want true", bySection["b"])
	}
}

func TestSaveProfileOverridesTurningOffHeroClearsAnotherStoredHero(t *testing.T) {
	store := newAccountProfileStore(t, "family", "p-kid")
	admin := []*sections.PageSection{
		{ID: "a", Scope: "home", Position: 0, SectionType: sections.SectionRecentlyAdded, Title: "A", Featured: true, Enabled: true, Config: json.RawMessage(`{}`)},
		{ID: "b", Scope: "home", Position: 1, SectionType: sections.SectionRecentlyAdded, Title: "B", Enabled: true, Config: json.RawMessage(`{}`)},
	}
	// The profile's saved hero b wins over the admin's hero a, and a legacy
	// admin hero still carries its stored flag.
	if err := store.SaveSectionOverrides(t.Context(), "p-kid", "home", "", nil, []userstore.SectionOverride{
		{ID: "o-b", ProfileID: "p-kid", Scope: "home", SectionID: "b", Position: new(1), Featured: new(true)},
	}); err != nil {
		t.Fatal(err)
	}
	h := &SectionHandler{
		StoreProvider: accountStores{1: store},
		sectionReader: stubSectionReader{"a": admin[0], "b": admin[1]},
		sectionLister: &stubSectionScopeLister{all: admin},
	}
	q := SectionOverridesQuery{UserID: 1, ProfileID: "p-kid", Scope: "home"}
	writes := []SectionOverrideWrite{
		{ID: "o-b", SectionID: "b", Position: new(1), Featured: new(false)},
	}
	if err := h.SaveAccountProfileOverrides(adminContext(), q, access.Scope{}, []string{}, writes); err != nil {
		t.Fatalf("save: %v", err)
	}
	saved, err := store.ListSectionOverrides(t.Context(), "p-kid", "home", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range saved {
		if o.Featured != nil && *o.Featured {
			t.Fatalf("override for %s stayed featured after turning off b: %+v", o.SectionID, o)
		}
	}
	resolved, err := h.ResolveAccountProfileSectionSettings(adminContext(), q, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, section := range resolved {
		if section.Featured {
			t.Fatalf("%s stayed featured in settings: %+v", section.ID, resolved)
		}
	}
}

func TestSaveProfileOverridesIgnoresAStaleHeroRow(t *testing.T) {
	store := newAccountProfileStore(t, "family", "p-kid")
	admin := []*sections.PageSection{
		{ID: "a", Scope: "home", Position: 0, SectionType: sections.SectionRecentlyAdded, Title: "A", Featured: true, Enabled: true, Config: json.RawMessage(`{}`)},
	}
	h := &SectionHandler{
		StoreProvider: accountStores{1: store},
		sectionReader: stubSectionReader{"a": admin[0]},
		sectionLister: &stubSectionScopeLister{all: admin},
	}
	q := SectionOverridesQuery{UserID: 1, ProfileID: "p-kid", Scope: "home"}
	writes := []SectionOverrideWrite{{ID: "o-old", SectionID: "deleted-row", Featured: new(true)}}
	if err := h.SaveAccountProfileOverrides(adminContext(), q, access.Scope{}, nil, writes); err != nil {
		t.Fatalf("save: %v", err)
	}
	resolved, err := h.ResolveAccountProfileSectionSettings(adminContext(), q, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(resolved) != 1 || !resolved[0].Featured {
		t.Fatalf("resolved settings = %+v, want the active hero a featured", resolved)
	}
}

func TestSaveProfileOverridesKeepsAnUnlistedAdminHeroOverrideFields(t *testing.T) {
	store := newAccountProfileStore(t, "family", "p-kid")
	admin := []*sections.PageSection{
		{ID: "a", Scope: "home", Position: 0, SectionType: sections.SectionRecentlyAdded, Title: "A", Featured: true, Enabled: true, Config: json.RawMessage(`{}`)},
		{ID: "b", Scope: "home", Position: 1, SectionType: sections.SectionRecentlyAdded, Title: "B", Enabled: true, Config: json.RawMessage(`{}`)},
	}
	if err := store.SaveSectionOverrides(t.Context(), "p-kid", "home", "", nil, []userstore.SectionOverride{
		{ID: "o-a", ProfileID: "p-kid", Scope: "home", SectionID: "a", Position: new(0), Title: "My A", Featured: new(false)},
	}); err != nil {
		t.Fatal(err)
	}
	h := &SectionHandler{
		StoreProvider: accountStores{1: store},
		sectionReader: stubSectionReader{"a": admin[0], "b": admin[1]},
		sectionLister: &stubSectionScopeLister{all: admin},
	}
	q := SectionOverridesQuery{UserID: 1, ProfileID: "p-kid", Scope: "home"}
	writes := []SectionOverrideWrite{{ID: "o-b", SectionID: "b", Position: new(1), Featured: new(true)}}
	if err := h.SaveAccountProfileOverrides(adminContext(), q, access.Scope{}, []string{}, writes); err != nil {
		t.Fatalf("save: %v", err)
	}
	saved, err := store.ListSectionOverrides(t.Context(), "p-kid", "home", "")
	if err != nil {
		t.Fatal(err)
	}
	foundA := false
	for _, o := range saved {
		if o.SectionID != "a" {
			continue
		}
		foundA = true
		if o.ID != "o-a" || o.Title != "My A" || o.Position == nil || *o.Position != 0 || o.Featured == nil || *o.Featured {
			t.Fatalf("kept admin override a = %+v, want original fields with featured false", o)
		}
	}
	if !foundA {
		t.Fatalf("kept admin override a missing from %+v", saved)
	}
	for _, o := range saved {
		if o.SectionID == "b" && (o.Featured == nil || !*o.Featured) {
			t.Fatalf("hero b = %+v, want featured true", o)
		}
	}
}

func TestSaveProfileOverridesSelectsADemotedLegacyHero(t *testing.T) {
	store := newAccountProfileStore(t, "family", "p-kid")
	admin := []*sections.PageSection{
		{ID: "a", Scope: "home", Position: 0, SectionType: sections.SectionRecentlyAdded, Title: "A", Featured: true, Enabled: true, Config: json.RawMessage(`{}`)},
		{ID: "b", Scope: "home", Position: 1, SectionType: sections.SectionRecentlyAdded, Title: "B", Enabled: true, Config: json.RawMessage(`{}`)},
	}
	// Legacy profile overrides have b featured even though settings show a as hero.
	if err := store.SaveSectionOverrides(t.Context(), "p-kid", "home", "", nil, []userstore.SectionOverride{
		{ID: "o-b", ProfileID: "p-kid", Scope: "home", SectionID: "b", Position: new(1), Featured: new(true)},
	}); err != nil {
		t.Fatal(err)
	}
	h := &SectionHandler{
		StoreProvider: accountStores{1: store},
		sectionReader: stubSectionReader{"a": admin[0], "b": admin[1]},
		sectionLister: &stubSectionScopeLister{all: admin},
	}
	q := SectionOverridesQuery{UserID: 1, ProfileID: "p-kid", Scope: "home"}
	// Settings showed a as the only hero; choosing b sends b true and a false.
	writes := []SectionOverrideWrite{
		{ID: "o-b", SectionID: "b", Position: new(1), Featured: new(true)},
		{ID: "o-a", SectionID: "a", Position: new(0), Featured: new(false)},
	}
	if err := h.SaveAccountProfileOverrides(adminContext(), q, access.Scope{}, []string{"a", "b"}, writes); err != nil {
		t.Fatalf("save: %v", err)
	}
	resolved, err := h.ResolveAccountProfileSectionSettings(adminContext(), q, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(resolved) != 2 || resolved[0].Featured || !resolved[1].Featured {
		t.Fatalf("resolved settings = %+v, want only b featured", resolved)
	}
}

func TestChooseFeaturedWriteIgnoresAnAccessFilteredRow(t *testing.T) {
	loadBase := func(id string) (*sections.PageSection, bool, error) {
		if id == "hidden" {
			return &sections.PageSection{ID: "hidden", Enabled: true, SectionType: sections.SectionRecentlyAdded}, true, nil
		}
		return nil, false, nil
	}
	hiddenConfig := json.RawMessage(`{"filter_library_ids":[9]}`)
	visibleConfig := json.RawMessage(`{"filter_library_ids":[1]}`)
	writes := []userstore.SectionOverride{
		{ID: "o-hidden", ProfileID: "p", Scope: "home", SectionID: "hidden", Featured: new(true)},
		{ID: "o-shown", ProfileID: "p", Scope: "home", SectionID: "shown", Config: string(visibleConfig), Featured: new(true)},
		{ID: "o-demoted", ProfileID: "p", Scope: "home", SectionID: "demoted", Config: string(hiddenConfig), Featured: new(true)},
	}
	active := []*sections.PageSection{
		{ID: "hidden", Enabled: true, SectionType: sections.SectionRecentlyAdded, Config: hiddenConfig},
		{ID: "shown", Enabled: true, SectionType: sections.SectionRecentlyAdded, Config: hiddenConfig},
		{ID: "demoted", Enabled: true, SectionType: sections.SectionRecentlyAdded, Config: visibleConfig},
	}
	filter := catalog.AccessFilter{AllowedLibraryIDs: []int{1}}
	chosen, changed, err := chooseFeaturedWrite(writes, nil, nil, true, "", filter, loadBase)
	if err != nil {
		t.Fatal(err)
	}
	if chosen != -1 || changed {
		t.Fatalf("chosen = %d, changed = %v; want rows outside active set rejected", chosen, changed)
	}
	chosen, changed, err = chooseFeaturedWrite(writes, nil, active, true, "", filter, loadBase)
	if err != nil {
		t.Fatal(err)
	}
	if chosen != 1 || !changed {
		t.Fatalf("chosen = %d, changed = %v; want shown row chosen by its effective override config", chosen, changed)
	}
}

func TestSaveProfileOverridesSelectsARowItsOverrideMakesAccessible(t *testing.T) {
	store := newAccountProfileStore(t, "family", "p-kid")
	adminConfig := json.RawMessage(`{"filter_library_ids":[9]}`)
	visibleConfig := json.RawMessage(`{"filter_library_ids":[1]}`)
	admin := []*sections.PageSection{
		{ID: "a", Scope: "home", Position: 0, SectionType: sections.SectionRecentlyAdded, Title: "A", Featured: true, Enabled: true, Config: json.RawMessage(`{}`)},
		{ID: "b", Scope: "home", Position: 1, SectionType: sections.SectionRecentlyAdded, Title: "B", Enabled: true, Config: adminConfig},
	}
	// The profile points b at a library it may see even though the admin row
	// names one it may not.
	if err := store.SaveSectionOverrides(t.Context(), "p-kid", "home", "", nil, []userstore.SectionOverride{
		{ID: "o-b", ProfileID: "p-kid", Scope: "home", SectionID: "b", Position: new(1), Config: string(visibleConfig)},
	}); err != nil {
		t.Fatal(err)
	}
	h := &SectionHandler{
		StoreProvider: accountStores{1: store},
		sectionReader: stubSectionReader{"a": admin[0], "b": admin[1]},
		sectionLister: &stubSectionScopeLister{all: admin},
	}
	q := SectionOverridesQuery{UserID: 1, ProfileID: "p-kid", Scope: "home"}
	ctx := access.SetScope(adminContext(), access.Scope{AllowedLibraryIDs: []int{1}})
	writes := []SectionOverrideWrite{
		{ID: "o-b", SectionID: "b", Position: new(1), Config: visibleConfig, Featured: new(true)},
		{ID: "o-a", SectionID: "a", Position: new(0), Featured: new(false)},
	}
	if err := h.SaveProfileOverrides(ctx, q, []string{"a", "b"}, writes); err != nil {
		t.Fatalf("save: %v", err)
	}
	resolved, err := h.ResolveProfileSectionSettings(ctx, 1, "p-kid", "home", nil, catalog.AccessFilter{AllowedLibraryIDs: []int{1}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resolved) != 2 || resolved[0].Featured || !resolved[1].Featured {
		t.Fatalf("resolved settings = %+v, want only b featured", resolved)
	}
}

// racingOverrideStore runs mutate after the handler reads the existing
// overrides and before it calls the store save, standing in for another
// session saving the same profile page concurrently.
type racingOverrideStore struct {
	userstore.UserStore
	mutate func()
}

func (s *racingOverrideStore) ListSectionOverrides(ctx context.Context, profileID, scope, libraryID string) ([]userstore.SectionOverride, error) {
	rows, err := s.UserStore.ListSectionOverrides(ctx, profileID, scope, libraryID)
	if err == nil && s.mutate != nil {
		mutate := s.mutate
		s.mutate = nil
		mutate()
	}
	return rows, err
}

func TestSaveProfileOverridesDemotesAConcurrentKeptOverrideInPlace(t *testing.T) {
	store := newAccountProfileStore(t, "family", "p-kid")
	admin := []*sections.PageSection{
		{ID: "a", Scope: "home", Position: 0, SectionType: sections.SectionRecentlyAdded, Title: "A", Featured: true, Enabled: true, Config: json.RawMessage(`{}`)},
		{ID: "b", Scope: "home", Position: 1, SectionType: sections.SectionRecentlyAdded, Title: "B", Enabled: true, Config: json.RawMessage(`{}`)},
	}
	existing := userstore.SectionOverride{
		ID: "o-a", ProfileID: "p-kid", Scope: "home", SectionID: "a",
		Position: new(0), Title: "Old", Featured: new(true),
	}
	if err := store.SaveSectionOverrides(t.Context(), "p-kid", "home", "", nil, []userstore.SectionOverride{existing}); err != nil {
		t.Fatal(err)
	}
	racing := &racingOverrideStore{UserStore: store}
	racing.mutate = func() {
		updated := existing
		updated.Title = "New"
		if err := store.SaveSectionOverrides(context.Background(), "p-kid", "home", "", nil, []userstore.SectionOverride{updated}); err != nil {
			t.Errorf("concurrent override edit: %v", err)
		}
	}
	h := &SectionHandler{
		StoreProvider: accountStores{1: racing},
		sectionReader: stubSectionReader{"a": admin[0], "b": admin[1]},
		sectionLister: &stubSectionScopeLister{all: admin},
	}
	q := SectionOverridesQuery{UserID: 1, ProfileID: "p-kid", Scope: "home"}
	writes := []SectionOverrideWrite{
		{ID: "o-b", SectionID: "b", Position: new(1), Featured: new(true)},
	}
	if err := h.SaveAccountProfileOverrides(adminContext(), q, access.Scope{}, []string{"b"}, writes); err != nil {
		t.Fatalf("save: %v", err)
	}
	saved, err := store.ListSectionOverrides(t.Context(), "p-kid", "home", "")
	if err != nil {
		t.Fatal(err)
	}
	var kept userstore.SectionOverride
	var found bool
	for _, o := range saved {
		if o.SectionID == "a" {
			kept, found = o, true
		}
	}
	if !found {
		t.Fatalf("kept override a missing from %+v", saved)
	}
	if kept.Title != "New" || kept.Featured == nil || *kept.Featured {
		t.Fatalf("kept override a = %+v, want concurrent title New with featured false", kept)
	}
}

func TestSaveProfileOverridesClearsAConcurrentCompetingHero(t *testing.T) {
	store := newAccountProfileStore(t, "family", "p-kid")
	admin := []*sections.PageSection{
		{ID: "a", Scope: "home", Position: 0, SectionType: sections.SectionRecentlyAdded, Title: "A", Featured: true, Enabled: true, Config: json.RawMessage(`{}`)},
		{ID: "b", Scope: "home", Position: 1, SectionType: sections.SectionRecentlyAdded, Title: "B", Enabled: true, Config: json.RawMessage(`{}`)},
		{ID: "c", Scope: "home", Position: 2, SectionType: sections.SectionRecentlyAdded, Title: "C", Enabled: true, Config: json.RawMessage(`{}`)},
	}
	existing := userstore.SectionOverride{
		ID: "o-a", ProfileID: "p-kid", Scope: "home", SectionID: "a",
		Position: new(0), Title: "Old", Featured: new(true),
	}
	if err := store.SaveSectionOverrides(t.Context(), "p-kid", "home", "", nil, []userstore.SectionOverride{existing}); err != nil {
		t.Fatal(err)
	}
	racing := &racingOverrideStore{UserStore: store}
	racing.mutate = func() {
		// Another session selects B while this save still holds the A snapshot.
		concurrent := []userstore.SectionOverride{
			{ID: "o-a", ProfileID: "p-kid", Scope: "home", SectionID: "a", Position: new(0), Title: "New A", Featured: new(false)},
			{ID: "o-b", ProfileID: "p-kid", Scope: "home", SectionID: "b", Position: new(1), Title: "B saved", Featured: new(true)},
		}
		if err := store.SaveSectionOverrides(context.Background(), "p-kid", "home", "", nil, concurrent); err != nil {
			t.Errorf("concurrent hero save: %v", err)
		}
	}
	h := &SectionHandler{
		StoreProvider: accountStores{1: racing},
		sectionReader: stubSectionReader{"a": admin[0], "b": admin[1], "c": admin[2]},
		sectionLister: &stubSectionScopeLister{all: admin},
	}
	q := SectionOverridesQuery{UserID: 1, ProfileID: "p-kid", Scope: "home"}
	writes := []SectionOverrideWrite{
		{ID: "o-c", SectionID: "c", Position: new(2), Featured: new(true)},
	}
	if err := h.SaveAccountProfileOverrides(adminContext(), q, access.Scope{}, []string{"c"}, writes); err != nil {
		t.Fatalf("save: %v", err)
	}
	saved, err := store.ListSectionOverrides(t.Context(), "p-kid", "home", "")
	if err != nil {
		t.Fatal(err)
	}
	bySection := map[string]userstore.SectionOverride{}
	for _, o := range saved {
		bySection[o.SectionID] = o
	}
	b, ok := bySection["b"]
	if !ok || b.Title != "B saved" || b.Featured == nil || *b.Featured {
		t.Fatalf("competing hero b = %+v (found %v), want its saved fields with featured false", b, ok)
	}
	c, ok := bySection["c"]
	if !ok || c.Featured == nil || !*c.Featured {
		t.Fatalf("selected hero c = %+v (found %v), want featured true", c, ok)
	}
	a, ok := bySection["a"]
	if !ok || a.Title != "New A" || a.Featured == nil || *a.Featured {
		t.Fatalf("concurrent kept override a = %+v (found %v), want title New A with featured false", a, ok)
	}
}

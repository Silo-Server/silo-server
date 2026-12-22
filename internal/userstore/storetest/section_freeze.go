package storetest

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// RunSectionPage checks the page state section updates rest on: a lock is
// stored with its override, an update sees the freeze and leaves everything as
// it was when it fails, and a freeze belongs to one existing profile, never
// shows among the account's settings, and goes with its profile.
func RunSectionPage(t *testing.T, newStore func(*testing.T) userstore.UserStore) {
	ctx := t.Context()
	store := newStore(t)
	const frozen, other, record = "sp-frozen", "sp-other", "record"
	for _, id := range []string{frozen, other} {
		if err := store.CreateProfile(ctx, userstore.Profile{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	freeze := func(profile, value string) {
		t.Helper()
		if err := store.UpdateSectionFreeze(ctx, profile, func(string) (string, error) { return value, nil }); err != nil {
			t.Fatal(err)
		}
	}
	read := func(profile, library string) userstore.SectionPage {
		t.Helper()
		scope := "home"
		if library != "" {
			scope = "library"
		}
		page, err := store.ReadSectionPage(ctx, profile, scope, library)
		if err != nil {
			t.Fatal(err)
		}
		return page
	}

	locks := map[string]*userstore.SectionLock{
		"older":  nil,
		"moved":  {Version: 1},
		"locked": {Version: 1, Base: &userstore.SectionDefinition{SectionType: "recently_added", Title: "Base", ItemLimit: 20, Config: []byte(`{"a":1}`)}},
	}
	var rows []userstore.SectionOverride
	for id, lock := range locks {
		rows = append(rows, userstore.SectionOverride{ID: id, SectionID: "row-" + id, Title: "Mine", Lock: lock})
	}
	freeze(frozen, record)
	if err := store.UpdateSectionOverrides(ctx, frozen, "home", "", func(page userstore.SectionPage) ([]userstore.SectionOverride, error) {
		if page.Freeze != record || len(page.Overrides) != 0 {
			t.Errorf("update saw %+v, want the freeze and no overrides", page)
		}
		return rows, nil
	}); err != nil {
		t.Fatal(err)
	}
	saved := read(frozen, "")
	if len(saved.Overrides) != len(locks) || saved.Freeze != record {
		t.Fatalf("read back %+v", saved)
	}
	for _, o := range saved.Overrides {
		if !reflect.DeepEqual(o.Lock, locks[o.ID]) {
			t.Errorf("lock of %s = %+v, want %+v", o.ID, o.Lock, locks[o.ID])
		}
	}
	if page := read(frozen, "7"); page.Freeze != record || len(page.Overrides) != 0 {
		t.Errorf("another page of the profile = %+v, want the freeze alone", page)
	}
	if page := read(other, ""); page.Freeze != "" || len(page.Overrides) != 0 {
		t.Errorf("another profile's page = %+v, want nothing", page)
	}

	refused := errors.New("refused")
	if err := store.UpdateSectionOverrides(ctx, frozen, "home", "", func(userstore.SectionPage) ([]userstore.SectionOverride, error) { return nil, refused }); !errors.Is(err, refused) {
		t.Errorf("refused update = %v", err)
	}
	if err := store.UpdateSectionFreeze(ctx, frozen, func(string) (string, error) { return "", refused }); !errors.Is(err, refused) {
		t.Errorf("refused freeze = %v", err)
	}
	if after := read(frozen, ""); !reflect.DeepEqual(after, saved) {
		t.Errorf("a refused update left %+v, want %+v", after, saved)
	}

	freeze(other, "other record")
	checkSectionFreezes(t, store, map[string]string{frozen: record, other: "other record"})
	if _, err := store.DeleteProfile(ctx, frozen); err != nil {
		t.Fatal(err)
	}
	// A switch that waited for the delete must not leave a record behind.
	freeze(frozen, "late")
	if err := store.CreateProfile(ctx, userstore.Profile{ID: frozen, Name: "Again"}); err != nil {
		t.Fatal(err)
	}
	if page := read(frozen, ""); page.Freeze != "" || len(page.Overrides) != 0 {
		t.Errorf("a recreated profile starts with %+v", page)
	}
	if page := read(other, ""); page.Freeze != "other record" {
		t.Errorf("deleting one profile left the other's freeze %q", page.Freeze)
	}
	freeze(other, "")
	if page := read(other, ""); page.Freeze != "" {
		t.Errorf("a removed freeze still reads %q", page.Freeze)
	}
}

// checkSectionFreezes checks the account's freeze records, which only their
// own reads show.
func checkSectionFreezes(t *testing.T, store userstore.UserStore, want map[string]string) {
	t.Helper()
	enumerator, ok := store.(userstore.SectionOverrideEnumerator)
	if !ok {
		t.Fatal("the store does not list its account's section state")
	}
	if freezes, err := enumerator.ListSectionFreezes(t.Context()); err != nil || !reflect.DeepEqual(freezes, want) {
		t.Errorf("freezes = %v, %v; want %v", freezes, err, want)
	}
	settings, err := store.ListSettings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range settings {
		if strings.HasPrefix(s.Key, userstore.SectionFreezePrefix) {
			t.Errorf("the settings list shows %s", s.Key)
		}
	}
}

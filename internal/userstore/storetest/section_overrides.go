package storetest

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// SaveSectionOverrides stores a profile's overrides for one page the way an
// API save merges them (see userstore.MergeSectionOverrides), without
// comparing them with the server's rows.
func SaveSectionOverrides(ctx context.Context, store userstore.UserStore, profileID, scope, libraryID string, listed []string, overrides []userstore.SectionOverride) error {
	return store.UpdateSectionOverrides(ctx, profileID, scope, libraryID, func(saved userstore.SectionPage) ([]userstore.SectionOverride, error) {
		return userstore.MergeSectionOverrides(saved.Overrides, listed, overrides)
	})
}

// Stamps the scoped section-override test writes over both stored entries, so a
// save that rewrote a kept entry's stamps to the current time is visible.
const (
	scopedOverrideCreatedAt = "2020-01-02T03:04:05Z"
	scopedOverrideUpdatedAt = "2020-01-03T03:04:05Z"
)

// scopedOverrideSectionID is the admin section E1 customizes and the scoped
// saves list and write.
const scopedOverrideSectionID = "sec-1"

// SectionOverrideBackdater sets both stamps of the stored entries ids, which
// belong to profileID on one page. The store has no way to save a stamp, so
// each backend rewrites its own storage.
type SectionOverrideBackdater func(t *testing.T, profileID, scope, libraryID string, ids []string, createdAt, updatedAt string)

// RunScopedSectionOverrideSave checks a save that lists rows (listed non-nil)
// on one store: the entry it neither lists nor names comes back with every
// field and both stamps unchanged, and a save the merge refuses leaves the
// stored set as it was. newStore returns a fresh store; backdate rewrites
// that store's stamps. It catches a scoped save that deletes or rewrites rows
// outside its scope, and a refusal that writes anyway.
func RunScopedSectionOverrideSave(t *testing.T, newStore func(*testing.T) userstore.UserStore, backdate SectionOverrideBackdater) {
	const profileID, scope, libraryID = "p-scoped", "home", ""
	ctx := t.Context()
	store := newStore(t)

	// E1 customizes an admin section; E2 is a profile-built row.
	position := 3
	e1 := userstore.SectionOverride{ID: "e1", SectionID: scopedOverrideSectionID, Hidden: true, Title: "Mine"}
	e2 := userstore.SectionOverride{
		ID: "e2", Position: &position, Title: "Gems", IsUserAdded: true,
		UserSectionType: "hidden_gems", UserConfig: `{"library_ids":[3]}`, UserTitle: "Gems",
	}
	if err := SaveSectionOverrides(ctx, store, profileID, scope, libraryID, nil, []userstore.SectionOverride{e1, e2}); err != nil {
		t.Fatalf("seed whole-page save: %v", err)
	}
	backdate(t, profileID, scope, libraryID, []string{"e1", "e2"}, scopedOverrideCreatedAt, scopedOverrideUpdatedAt)

	seeded := listPage(t, store, profileID, scope, libraryID)
	stored2, ok := findOverride(seeded, "e2")
	if !ok || len(seeded) != 2 {
		t.Fatalf("seeded page = %+v, want e1 and e2", seeded)
	}
	if stored2.CreatedAt != scopedOverrideCreatedAt || stored2.UpdatedAt != scopedOverrideUpdatedAt {
		t.Fatalf("backdated e2 stamps = %q, %q; the backdater did not take effect", stored2.CreatedAt, stored2.UpdatedAt)
	}

	// Listing sec-1 and writing a replacement for it keeps e2 untouched.
	replacement := userstore.SectionOverride{ID: "e1-new", SectionID: scopedOverrideSectionID, Title: "Renamed"}
	if err := SaveSectionOverrides(ctx, store, profileID, scope, libraryID, []string{scopedOverrideSectionID}, []userstore.SectionOverride{replacement}); err != nil {
		t.Fatalf("scoped save: %v", err)
	}
	got := listPage(t, store, profileID, scope, libraryID)
	if len(got) != 2 {
		t.Errorf("page after the scoped save has %d entries, want e2 and the replacement: %+v", len(got), got)
	}
	if kept, ok := findOverride(got, "e2"); !ok || !reflect.DeepEqual(kept, stored2) {
		t.Errorf("kept entry e2 = %+v (found %v), want it unchanged: %+v", kept, ok, stored2)
	}
	if _, ok := findOverride(got, "e1"); ok {
		t.Errorf("the listed entry e1 is still stored after its replacement was written")
	}
	if written, ok := findOverride(got, "e1-new"); !ok || written.Title != "Renamed" {
		t.Errorf("replacement = %+v (found %v), want title Renamed", written, ok)
	}

	// A write that reuses the id of an entry the save keeps is refused, and
	// nothing changes, kept stamps included.
	before := listPage(t, store, profileID, scope, libraryID)
	err := SaveSectionOverrides(ctx, store, profileID, scope, libraryID, []string{}, []userstore.SectionOverride{{ID: "e2", SectionID: "sec-2"}})
	if !errors.Is(err, userstore.ErrSectionOverrideIDInUse) {
		t.Fatalf("scoped save reusing a kept id = %v, want ErrSectionOverrideIDInUse", err)
	}
	if after := listPage(t, store, profileID, scope, libraryID); !reflect.DeepEqual(after, before) {
		t.Errorf("page after the refused save = %+v, want it unchanged: %+v", after, before)
	}
}

func listPage(t *testing.T, store userstore.UserStore, profileID, scope, libraryID string) []userstore.SectionOverride {
	t.Helper()
	rows, err := store.ListSectionOverrides(t.Context(), profileID, scope, libraryID)
	if err != nil {
		t.Fatalf("ListSectionOverrides: %v", err)
	}
	return rows
}

func findOverride(rows []userstore.SectionOverride, id string) (userstore.SectionOverride, bool) {
	for _, row := range rows {
		if row.ID == id {
			return row, true
		}
	}
	return userstore.SectionOverride{}, false
}

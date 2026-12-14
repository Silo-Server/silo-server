package storetest

import (
	"context"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// RunAdminSettingValuePages checks the administrator's filtered pages of an
// account's stored values: walking a filter one row at a time yields exactly
// the unfiltered walk's matching rows, in the same order.
func RunAdminSettingValuePages(t *testing.T, store userstore.UserStore) {
	ctx := context.Background()
	pager, ok := store.(userstore.AdminSettingValuePager)
	if !ok {
		t.Fatal("store does not implement AdminSettingValuePager")
	}
	seedSettingProfiles(t, ctx, store, "p1", "p2")
	for _, id := range []userstore.SettingIdentity{
		accountID(audioKey),
		profileID(audioKey, "p1"),
		profileID(subtitleKey, "p1"),
		profileID(otherKey, "p1"),
		profileID(audioKey, "p2"),
		deviceID(audioKey, "p1", deviceApple),
	} {
		mustUpsert(t, ctx, store, id, `"x"`)
	}

	walk := func(filter userstore.AdminSettingValueFilter) []userstore.SettingIdentity {
		t.Helper()
		var got []userstore.SettingIdentity
		var after userstore.SettingIdentity
		for range 10 {
			rows, more, err := pager.ListAdminSettingValuesPage(ctx, filter, after, 1)
			if err != nil {
				t.Fatalf("ListAdminSettingValuesPage(%+v): %v", filter, err)
			}
			for _, row := range rows {
				got = append(got, row.SettingIdentity)
			}
			if !more {
				return got
			}
			after = rows[len(rows)-1].SettingIdentity
		}
		t.Fatalf("paging %+v did not end", filter)
		return nil
	}

	all := walk(userstore.AdminSettingValueFilter{})
	if len(all) != 6 {
		t.Fatalf("unfiltered walk = %+v, want 6 rows", all)
	}
	for _, filter := range []userstore.AdminSettingValueFilter{
		{Scope: settingscontract.ScopeProfile},
		{ProfileID: "p1"},
		{Keys: []string{audioKey, otherKey}},
		{Scope: settingscontract.ScopeProfile, ProfileID: "p1", Keys: []string{audioKey, subtitleKey}},
	} {
		var want []userstore.SettingIdentity
		for _, id := range all {
			if (filter.Scope == "" || id.Scope == filter.Scope) &&
				(filter.ProfileID == "" || id.ProfileID == filter.ProfileID) &&
				(len(filter.Keys) == 0 || slices.Contains(filter.Keys, id.Key)) {
				want = append(want, id)
			}
		}
		if got := walk(filter); !slices.Equal(got, want) {
			t.Fatalf("filtered walk %+v = %+v, want %+v", filter, got, want)
		}
	}
}

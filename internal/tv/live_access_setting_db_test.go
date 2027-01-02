package tv

import (
	"testing"
)

// TestASettingThatFollowsChangesWithItsGroupDB keeps a copy of a group's
// channels from being saved for an account once the group has others, or the
// account has another group.
func TestASettingThatFollowsChangesWithItsGroupDB(t *testing.T) {
	f := newLiveAccessFixture(t)
	account := AccessSubject{Kind: AccessSubjectUser, UserID: f.child.UserID}
	group := func(name string) (id int64) {
		t.Helper()
		if err := f.repo.db.QueryRow(t.Context(), `INSERT INTO access_groups (name, live_access) VALUES ($1, 'all') RETURNING id`, t.Name()+name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.exec(t, `DELETE FROM access_groups WHERE id = $1`, id) })
		return id
	}
	first, second := group("a"), group("b")
	version := func(change string, args ...any) string {
		t.Helper()
		f.exec(t, change, args...)
		setting, err := f.repo.LiveAccessSetting(t.Context(), account)
		if err != nil {
			t.Fatal(err)
		}
		return setting.Version()
	}
	start := version(`UPDATE users SET access_group_id = $2, live_access = NULL WHERE id = $1`, account.UserID, first)
	moved := version(`UPDATE users SET access_group_id = $2 WHERE id = $1`, account.UserID, second)
	emptied := version(`UPDATE access_groups SET live_access = 'none' WHERE id = $1`, second)
	if start == moved || moved == emptied {
		t.Errorf("versions %s, in another group %s, after the group changed %s", start, moved, emptied)
	}
	// A setting of its own doesn't depend on the group.
	own := version(`UPDATE users SET live_access = 'all' WHERE id = $1`, account.UserID)
	if other := version(`UPDATE users SET access_group_id = $2 WHERE id = $1`, account.UserID, first); own != other {
		t.Error("an account's own setting changed with its group")
	}
}

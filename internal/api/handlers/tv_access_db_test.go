package handlers

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/auditmutation/audittest"
	"github.com/Silo-Server/silo-server/internal/database/dbtest"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/serversettings"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestTVAccessEventsReachOnlyTheProfilesItChangesDB pins who is told when
// Live TV access changes, end to end: real sockets,
// hub, projection and database. A change of the mode or of a group's
// allowances is a cue every connection checks against its own lineup, and
// only a profile whose lineup moved is sent a frame; an account's
// allowances reach its profiles only, a profile's that profile only, and a
// write that changes nothing sends nothing. No frame names what changed.
func TestTVAccessEventsReachOnlyTheProfilesItChangesDB(t *testing.T) {
	s := newTVEventSockets(t)
	f, ctx := s.f, t.Context()
	first, second := f.channel("first"), f.channel("second")
	one, two := f.collection("one", first.ID), f.collection("two", second.ID)
	var group int64
	if err := f.pool.QueryRow(ctx, `INSERT INTO access_groups (name) VALUES ($1) RETURNING id`, f.prefix+"group").Scan(&group); err != nil {
		t.Fatal(err)
	}
	household, elsewhere := f.account(), f.account()
	f.exec(`UPDATE users SET access_group_id = $1 WHERE id = $2`, group, household)
	parent, sibling, stranger := f.profile(household, "parent", false), f.profile(household, "sibling", false), f.profile(elsewhere, "stranger", false)
	secrets := []string{first.ID, second.ID, one.ID, two.ID, f.prefix}
	phone, tablet, other := s.open("parent-phone", models.RoleUser, parent), s.open("sibling-tablet", models.RoleUser, sibling), s.open("stranger", models.RoleUser, stranger)
	all := []*tvEventSocket{phone, tablet, other}
	guide := func(names ...string) map[string][]string {
		want := map[string][]string{}
		for _, name := range names {
			want[name] = []string{tv.EventGuideChanged}
		}
		return want
	}
	mode := func(m tv.AccessMode) func() {
		return func() {
			f.exec(`INSERT INTO server_settings (key, value) VALUES ($1, $2) ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`,
				tv.SettingAccessMode, string(m))
			s.events.AccessChanged(ctx)
		}
	}
	allow := func(subject tv.AccessSubject, targets ...tv.AccessTarget) func() {
		return func() {
			if _, err := f.h.ReplaceAdminTVAllowances(ctx, subject, targets, household, nil); err != nil {
				t.Fatalf("allow: %v", err)
			}
		}
	}
	collection := func(id string) tv.AccessTarget {
		return tv.AccessTarget{Kind: tv.AccessTargetCollection, CollectionID: id}
	}
	groupSubject := tv.AccessSubject{Kind: tv.AccessSubjectGroup, GroupID: group}
	for _, step := range []struct {
		name   string
		change func()
		want   map[string][]string
	}{
		{"restricted with no allowance", mode(tv.AccessRestricted), guide("parent-phone", "sibling-tablet", "stranger")},
		{"the group allowed the first collection", allow(groupSubject, collection(one.ID)), guide("parent-phone", "sibling-tablet")},
		{"the group's allowance again", allow(groupSubject, collection(one.ID)), map[string][]string{}},
		{"the stranger's account allowed the second", allow(tv.AccessSubject{Kind: tv.AccessSubjectUser, UserID: elsewhere}, collection(two.ID)), guide("stranger")},
		{"the parent allowed the second", allow(tv.AccessSubject{Kind: tv.AccessSubjectProfile, UserID: household, ProfileID: parent.ProfileID}, collection(two.ID)), guide("parent-phone")},
		{"the household left the group", func() {
			f.exec(`UPDATE users SET access_group_id = NULL WHERE id = $1`, household)
			f.h.AccountAccessChanged(ctx, household)
		}, guide("parent-phone", "sibling-tablet")},
		// The parent sees the second channel through its own allowance, and
		// every channel the database has once access is open again: its
		// lineup moves, as the others' do.
		{"everyone again", mode(tv.AccessEveryone), guide("parent-phone", "sibling-tablet", "stranger")},
		{"a group's allowances in everyone mode", allow(groupSubject), map[string][]string{}},
	} {
		got := s.after(step.change, secrets, all...)
		if fmt.Sprint(got) != fmt.Sprint(step.want) {
			t.Errorf("%s: sent %v; want %v", step.name, got, step.want)
		}
	}
}

// TestAnAllowanceWriteWaitsBehindAnOwnershipTransferDB: an administrator
// edits the allowances of an account with a lower id while ownership moves
// between the two. A transfer locks both accounts in id order, and so must
// the write: it waits, holding nothing the transfer still needs.
func TestAnAllowanceWriteWaitsBehindAnOwnershipTransferDB(t *testing.T) {
	f := newTVAdminFixtureAt(t, dbtest.Own(t))
	account, actor := f.account(), f.account()
	profile := f.profile(account, "main", false)
	locks := &switchWriteFixture{pool: f.pool}
	for _, subject := range []tv.AccessSubject{
		{Kind: tv.AccessSubjectUser, UserID: account},
		{Kind: tv.AccessSubjectProfile, UserID: account, ProfileID: profile.ProfileID},
	} {
		ctx, _ := audittest.Context(t, f.pool, audittest.Request{Method: http.MethodPut, Pattern: "/api/v2/admin/tv/access/users/{user_id}",
			Path: "/api/v2/admin/tv/access/users/1", UserID: &actor})
		transfer, err := f.pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = transfer.Rollback(context.Background()) })
		var holder uint32
		if err := transfer.QueryRow(t.Context(), `SELECT pg_backend_pid() FROM users WHERE id = $1 FOR UPDATE`, account).Scan(&holder); err != nil {
			t.Fatal(err)
		}
		written := make(chan error, 1)
		go func() {
			_, err := f.h.ReplaceAdminTVAllowances(ctx, subject, []tv.AccessTarget{{Kind: tv.AccessTargetAll}}, actor, nil)
			written <- err
		}()
		locks.blockedBy(t, holder, written)
		if _, err := transfer.Exec(t.Context(), `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, actor); err != nil {
			t.Errorf("%s: the transfer: %v", subject.Kind, err)
		}
		_ = transfer.Rollback(t.Context())
		if err := <-written; err != nil {
			t.Errorf("%s: the allowance write: %v", subject.Kind, err)
		}
	}
}

// TestTVAccessWritesAreAuditedDB pins the audit rows of an allowance write,
// recorded against its subject, and of a change of the access mode; a write
// that changes nothing records nothing.
func TestTVAccessWritesAreAuditedDB(t *testing.T) {
	f := newTVAdminFixtureAt(t, dbtest.Own(t))
	admin, family := f.account(), f.account()
	kid := f.profile(family, "kid", true)
	collection := f.collection("audited")
	ctx, _ := audittest.Context(t, f.pool, audittest.Request{Method: http.MethodPut, Pattern: "/api/v2/admin/tv/access/users/{user_id}/profiles/{profile_id}",
		Path: "/api/v2/admin/tv/access/users/1/profiles/x", UserID: &admin})
	subject := tv.AccessSubject{Kind: tv.AccessSubjectProfile, UserID: family, ProfileID: kid.ProfileID}
	targets := []tv.AccessTarget{{Kind: tv.AccessTargetAll}, {Kind: tv.AccessTargetCollection, CollectionID: collection.ID}}
	if _, err := f.h.ReplaceAdminTVAllowances(ctx, subject, targets, admin, nil); err != nil {
		t.Fatal(err)
	}
	row := audittest.One(t, f.pool, auditmutation.ActionTVAccessReplaced, auditmutation.TargetTVAccess, subject.ID())
	change := row.Change(t, tvAuditFieldAllowances)
	if audittest.Value(change.Before) != `[]` || audittest.Value(change.After) != fmt.Sprintf(`[["all"],["collection",%q]]`, collection.ID) {
		t.Errorf("allowance row = %s", row.Raw)
	}
	// The same set again changes nothing and records nothing.
	if _, err := f.h.ReplaceAdminTVAllowances(ctx, subject, targets, admin, nil); err != nil {
		t.Fatal(err)
	}
	audittest.One(t, f.pool, auditmutation.ActionTVAccessReplaced, auditmutation.TargetTVAccess, subject.ID())
	// The collection allowance is the kid's grant.
	grants, err := f.repo.ListCollectionGrants(ctx, family, kid.ProfileID)
	if err != nil || len(grants) != 1 || grants[0].CollectionID != collection.ID {
		t.Errorf("grants after the allowance write: %+v, %v", grants, err)
	}

	settings := NewTVSettingsHandler(serversettings.NewServerSettingsRepo(f.pool))
	settingsCtx, _ := audittest.Context(t, f.pool, audittest.Request{Method: http.MethodPatch, Pattern: "/api/v2/admin/tv/settings",
		Path: "/api/v2/admin/tv/settings", UserID: &admin})
	restricted := tv.AccessRestricted
	updated, err := settings.UpdateAdminTVSettings(settingsCtx, tv.SettingsPatch{AccessMode: &restricted}, nil)
	if err != nil || updated.AccessMode != tv.AccessRestricted {
		t.Fatalf("switch to restricted: %+v, %v", updated, err)
	}
	modeRow := audittest.One(t, f.pool, auditmutation.ActionTVAccessModeChanged, auditmutation.TargetTVAccess, auditmutation.TVAccessModeTarget)
	if c := modeRow.Change(t, "access_mode"); audittest.Value(c.Before) != `"everyone"` || audittest.Value(c.After) != `"restricted"` {
		t.Errorf("mode row = %s", modeRow.Raw)
	}
	if _, err := settings.UpdateAdminTVSettings(settingsCtx, tv.SettingsPatch{AccessMode: &restricted}, nil); err != nil {
		t.Fatal(err)
	}
	audittest.One(t, f.pool, auditmutation.ActionTVAccessModeChanged, auditmutation.TargetTVAccess, auditmutation.TVAccessModeTarget)
	read, err := settings.ReadAdminTVSettings(ctx)
	if err != nil || read.AccessMode != tv.AccessRestricted {
		t.Errorf("settings read back: %+v, %v", read, err)
	}
	// A failed count for the response must leave the settings and audit
	// alone. The database belongs to this test.
	settings.SetAccessRepository(tv.NewRepository(f.pool))
	if read, err := settings.ReadAdminTVSettings(ctx); err != nil || read.GuideRatedLiveChannels == nil || *read.GuideRatedLiveChannels != 0 {
		t.Errorf("the settings with no guide: %+v, %v; want no live channel its guide rates", read, err)
	}
	f.exec(`ALTER TABLE tv_access_allowances RENAME TO unreachable_allowances`)
	everyone := tv.AccessEveryone
	if _, err := settings.UpdateAdminTVSettings(settingsCtx, tv.SettingsPatch{AccessMode: &everyone}, nil); err == nil {
		t.Error("saved despite an unavailable access preview")
	}
	var mode string
	if err := f.pool.QueryRow(ctx, "SELECT value FROM server_settings WHERE key = $1", tv.SettingAccessMode).Scan(&mode); err != nil || mode != string(restricted) {
		t.Errorf("failed update changed access to %q (%v)", mode, err)
	}
	audittest.One(t, f.pool, auditmutation.ActionTVAccessModeChanged, auditmutation.TargetTVAccess, auditmutation.TVAccessModeTarget)

}

// recordingTVAccess records what TVAccessNotifier is told.
type recordingTVAccess struct {
	accounts []int
	groups   int
}

func (r *recordingTVAccess) AccountAccessChanged(_ context.Context, userID int) {
	r.accounts = append(r.accounts, userID)
}
func (r *recordingTVAccess) GroupAccessChanged(context.Context) { r.groups++ }

// deletingGroupStore is an access group store that only deletes.
type deletingGroupStore struct {
	AccessGroupStore
	guardedAccessGroupStore
}

func (deletingGroupStore) DeleteConditional(context.Context, int64, access.GroupPrecondition) error {
	return nil
}

// TestDeletingAnAccessGroupTellsLiveTV: a group deleted moves its members
// to the default group, whose allowances they then hold.
func TestDeletingAnAccessGroupTellsLiveTV(t *testing.T) {
	n := &recordingTVAccess{}
	h := NewAccessGroupHandler(deletingGroupStore{})
	h.TVAccess = n
	if err := h.DeleteAdminAccessGroup(t.Context(), 3, access.GroupPrecondition{Any: true}); err != nil {
		t.Fatal(err)
	}
	if n.groups != 1 {
		t.Errorf("told %d times, want once", n.groups)
	}
}

// TestAccountWritesThatChangeLiveTVAccess: an account's access group and its
// role decide its allowances; its libraries do not.
func TestAccountWritesThatChangeLiveTVAccess(t *testing.T) {
	role := models.RoleAdmin
	for _, c := range []struct {
		name  string
		input models.UpdateUserInput
		want  bool
	}{
		{"the group", models.UpdateUserInput{AccessGroupID: models.Optional[int64]{Set: true}}, true},
		{"the role", models.UpdateUserInput{Role: &role}, true},
		{"the libraries", models.UpdateUserInput{LibraryIDs: models.Optional[[]int]{Set: true}}, false},
	} {
		if got := accountTVAccessChanged(c.input); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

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
	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/tv/liveaccess"
)

// TestTVAccessEventsReachOnlyTheProfilesItChangesDB pins who is told when
// live TV access changes, end to end: real sockets, hub, projection and
// database. A change of a group is a cue every connection checks against its
// own lineup, and only a profile whose lineup moved is sent a frame; an
// account's reaches its profiles only, a limited profile's that profile only,
// and a write that changes nothing sends nothing. No frame names what changed.
func TestTVAccessEventsReachOnlyTheProfilesItChangesDB(t *testing.T) {
	s := newTVEventSockets(t)
	f, ctx := s.f, t.Context()
	first, second := f.channel("first"), f.channel("second")
	one, two := f.collection("one", first.ID), f.collection("two", second.ID)
	var group int64
	if err := f.pool.QueryRow(ctx, `INSERT INTO access_groups (name, live_access) VALUES ($1, 'none') RETURNING id`, f.prefix+"group").Scan(&group); err != nil {
		t.Fatal(err)
	}
	household, elsewhere := f.account(), f.account()
	f.exec(`UPDATE users SET access_group_id = $1, live_access = NULL WHERE id = ANY ($2)`, group, []int{household, elsewhere})
	parent, child, stranger := f.profile(household, "parent", false), f.profile(household, "child", true), f.profile(elsewhere, "stranger", false)
	secrets := []string{first.ID, second.ID, one.ID, two.ID, f.prefix}
	phone, tablet, other := s.open("parent-phone", models.RoleUser, parent), s.open("child-tablet", models.RoleUser, child), s.open("stranger", models.RoleUser, stranger)
	all := []*tvEventSocket{phone, tablet, other}
	guide := func(names ...string) map[string][]string {
		want := map[string][]string{}
		for _, name := range names {
			want[name] = []string{tv.EventGuideChanged}
		}
		return want
	}
	allow := func(subject tv.AccessSubject, collections ...string) func() {
		return func() {
			if err := f.setAccess(subject, household, collectionTargets(collections...)...); err != nil {
				t.Fatalf("set access: %v", err)
			}
		}
	}
	groupSubject := tv.AccessSubject{Kind: tv.AccessSubjectGroup, GroupID: group}
	for _, step := range []struct {
		name   string
		change func()
		want   map[string][]string
	}{
		// The child's limit shuts it: the channel has no rating.
		{"the group given the first collection", allow(groupSubject, one.ID), guide("parent-phone", "stranger")},
		{"the same again", allow(groupSubject, one.ID), map[string][]string{}},
		{"the stranger's account given the second instead", allow(tv.AccessSubject{Kind: tv.AccessSubjectUser, UserID: elsewhere}, two.ID), guide("stranger")},
		{"the first added to the child", allow(profileSubject(household, child.ProfileID), one.ID), guide("child-tablet")},
		{"the group given both", allow(groupSubject, one.ID, two.ID), guide("parent-phone")},
		{"the household left the group", func() {
			f.exec(`UPDATE users SET access_group_id = NULL WHERE id = $1`, household)
			f.h.AccountAccessChanged(ctx, household)
		}, guide("parent-phone", "child-tablet")},
		{"the group given nothing", allow(groupSubject), map[string][]string{}},
	} {
		got := s.after(step.change, secrets, all...)
		if fmt.Sprint(got) != fmt.Sprint(step.want) {
			t.Errorf("%s: sent %v; want %v", step.name, got, step.want)
		}
	}
}

// TestAnAccessWriteWaitsBehindAnOwnershipTransferDB: an administrator
// sets the live access of an account with a lower id while ownership moves
// between the two. A transfer locks both accounts in id order, and so must
// the write: it waits, holding nothing the transfer still needs.
func TestAnAccessWriteWaitsBehindAnOwnershipTransferDB(t *testing.T) {
	f := newTVAdminFixtureAt(t, dbtest.Own(t))
	account, actor := f.account(), f.account()
	profile, collection := f.profile(account, "main", true), f.collection("picks")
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
			in := tv.AccessSettingWrite{Mode: liveaccess.ModeNone}
			if subject.Kind == tv.AccessSubjectProfile {
				in = tv.AccessSettingWrite{Targets: collectionTargets(collection.ID)}
			}
			_, _, err := f.h.ReplaceAdminTVLiveAccessSetting(ctx, subject, in, actor, nil)
			written <- err
		}()
		locks.blockedBy(t, holder, written)
		if _, err := transfer.Exec(t.Context(), `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, actor); err != nil {
			t.Errorf("%s: the transfer: %v", subject.Kind, err)
		}
		_ = transfer.Rollback(t.Context())
		if err := <-written; err != nil {
			t.Errorf("%s: the access write: %v", subject.Kind, err)
		}
	}
}

// TestTVAccessWritesAreAuditedDB pins the audit row of a write of live access,
// recorded against its subject; one that changes nothing records nothing.
func TestTVAccessWritesAreAuditedDB(t *testing.T) {
	f := newTVAdminFixtureAt(t, dbtest.Own(t))
	admin, family := f.account(), f.account()
	collection := f.collection("audited")
	ctx, _ := audittest.Context(t, f.pool, audittest.Request{Method: http.MethodPut, Pattern: "/api/v2/admin/tv/live-access/users/{user_id}",
		Path: "/api/v2/admin/tv/live-access/users/1", UserID: &admin})
	subject := tv.AccessSubject{Kind: tv.AccessSubjectUser, UserID: family}
	in := tv.AccessSettingWrite{Mode: liveaccess.ModeChosen, Targets: collectionTargets(collection.ID)}
	for range 2 {
		if _, _, err := f.h.ReplaceAdminTVLiveAccessSetting(ctx, subject, in, admin, nil); err != nil {
			t.Fatal(err)
		}
	}
	row := audittest.One(t, f.pool, auditmutation.ActionTVAccessReplaced, auditmutation.TargetTVAccess, subject.ID())
	mode, targets := row.Change(t, "mode"), row.Change(t, "targets")
	if audittest.Value(mode.Before) != `"all"` || audittest.Value(mode.After) != `"chosen"` || audittest.Value(targets.Before) != `[]` ||
		audittest.Value(targets.After) != fmt.Sprintf(`[{"collection_id":%q,"kind":"collection"}]`, collection.ID) {
		t.Errorf("row = %s", row.Raw)
	}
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
// to the default group, whose live access they then have.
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
// role decide its live access; its libraries do not.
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

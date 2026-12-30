package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/profileedits"
	"github.com/Silo-Server/silo-server/internal/settingskeys"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// editsFixture is a profile set fixture with an administrator and contexts
// that act as the account, as the administrator on an admin route, and as
// the administrator signed in as the account.
type editsFixture struct {
	*profileSetDBFixture
	adminID int
}

func newEditsFixture(t *testing.T) *editsFixture {
	t.Helper()
	f := &editsFixture{profileSetDBFixture: newProfileSetDBFixture(t, 6)}
	name := fmt.Sprintf("edits-admin-%d", time.Now().UnixNano())
	if err := f.pool.QueryRow(t.Context(), `INSERT INTO users (username, email, password_hash, role) VALUES ($1, $2, 'x', 'admin') RETURNING id`,
		name, name+"@example.invalid").Scan(&f.adminID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = f.pool.Exec(bg, `DELETE FROM profile_set_edits WHERE user_id = $1`, f.userID)
		_, _ = f.pool.Exec(bg, `DELETE FROM users WHERE id = $1`, f.adminID)
	})
	return f
}

// actingAs is a request context whose auth named userID, acting as an
// administrator or not, with impersonator the administrator signed in as it
// (nil for none).
func actingAs(userID int, admin bool, impersonator *int) context.Context {
	role := models.RoleUser
	if admin {
		role = models.RoleAdmin
	}
	ctx, req := profileedits.WithRequest(apimw.SetClaims(context.Background(), &auth.Claims{
		UserID: userID, Role: role, TokenType: auth.TokenTypeAccess, ImpersonatorUserID: impersonator,
	}))
	req.SetActor(userID, admin, impersonator)
	return ctx
}

func (f *editsFixture) account() context.Context { return actingAs(f.userID, false, nil) }
func (f *editsFixture) admin() context.Context   { return actingAs(f.adminID, true, nil) }

// update saves a profile through the profile service: as the account's main
// profile, or through the admin route.
func (f *editsFixture) update(t *testing.T, ctx context.Context, profileID string, req ProfileUpdateRequest, admin bool) {
	t.Helper()
	cmd := ProfileUpdateCommand{UserID: f.userID, ProfileID: profileID, Request: req, AccountAdmin: admin}
	if !admin {
		cmd.ActiveProfileID, cmd.VerifyProfile = f.primary, noProfileVerification
	}
	if _, err := f.handler.UpdateProfile(ctx, cmd); err != nil {
		t.Fatalf("update profile: %v", err)
	}
}

func (f *editsFixture) held(t *testing.T) ProfileSetHeld {
	t.Helper()
	held, err := f.handler.HeldProfileSet(t.Context(), f.userID)
	if err != nil {
		t.Fatal(err)
	}
	return held
}

func (f *editsFixture) edits(t *testing.T) []profileedits.Edit {
	t.Helper()
	rows, err := profileedits.List(t.Context(), f.pool, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// applySeen sends a signed set carrying edits_seen.
func (f *editsFixture) applySeen(t *testing.T, set json.RawMessage, seen string) (ProfileSetResult, error) {
	t.Helper()
	return f.handler.ApplyProfileSet(t.Context(), ProfileSetCommand{UserID: f.userID, Set: set, PersonKeyID: f.keyID, EditsSeen: seen})
}

func changedFields(held ProfileSetHeld, syncID string) []string {
	for _, item := range held.Items {
		if item.SyncID == syncID {
			var out []string
			for _, c := range item.ChangedHere {
				out = append(out, c.By+":"+c.Field)
			}
			return out
		}
	}
	return nil
}

// TestProfileSetEditsTokenDB: a set must carry the token of the person's
// edits on this server. It catches a set overwriting an edit its sender
// never saw, marks that never clear, and an edit undone by another edit on
// the server going unnoticed.
func TestProfileSetEditsTokenDB(t *testing.T) {
	f := newEditsFixture(t)
	main, kid := newSetItem("Parent"), newSetItem("Kid")
	f.mustApply(t, setDoc(t, 1, main, kid))
	kidID := f.profileBySyncID(t, kid.syncID()).ID
	f.update(t, f.account(), kidID, ProfileUpdateRequest{Name: new("Kiddo")}, false)

	held := f.held(t)
	if got := changedFields(held, kid.syncID()); !slices.Equal(got, []string{"account:name"}) || held.EditsToken == "" {
		t.Fatalf("after an edit: changed_here = %v, token %q", got, held.EditsToken)
	}
	before := f.state(t)
	t.Run("a newer set with the old token is stale and the edit survives", func(t *testing.T) {
		if _, err := f.applySeen(t, setDoc(t, 2, main, kid), ""); !isStale(err) {
			t.Fatalf("err = %v, want profile_set_stale", err)
		}
		if f.state(t) != before || f.profileBySyncID(t, kid.syncID()).Name != "Kiddo" || len(f.edits(t)) != 1 {
			t.Fatal("a stale set wrote, or the edit is gone")
		}
	})
	t.Run("the same set with the token GET answered is accepted and settles the mark", func(t *testing.T) {
		if _, err := f.applySeen(t, setDoc(t, 2, main, kid), held.EditsToken); err != nil {
			t.Fatal(err)
		}
		after := f.held(t)
		if len(changedFields(after, kid.syncID())) != 0 || after.EditsToken != "" || len(f.edits(t)) != 0 {
			t.Fatalf("after the set: %+v", after)
		}
	})
	t.Run("an edit and its undo each move the token", func(t *testing.T) {
		mainID := f.profileBySyncID(t, main.syncID()).ID
		if _, err := f.store.UpsertSettingValue(f.account(), userstore.SettingIdentity{
			Key: settingskeys.PlaybackAudioLanguage, Scope: "profile", ProfileID: mainID,
		}, json.RawMessage(`"fr"`)); err != nil {
			t.Fatal(err)
		}
		t0 := f.held(t).EditsToken
		f.update(t, f.account(), kidID, ProfileUpdateRequest{Name: new("Kiddo 2")}, false)
		t1 := f.held(t).EditsToken
		f.update(t, f.account(), kidID, ProfileUpdateRequest{Name: new("Kid")}, false)
		t2 := f.held(t).EditsToken
		if t0 == "" || t0 == t1 || t1 == t2 || t0 == t2 {
			t.Fatalf("tokens: before %q, after the edit %q, after the undo %q", t0, t1, t2)
		}
	})
}

// TestProfileSetOwnerOverridesDB: the owner's edits on this server outlast
// the person's sets until the person edits the field here. It catches owner
// choices undone by the person's other server, a profile the owner removed coming back, and an ended
// override leaving no record of who ended it.
func TestProfileSetOwnerOverridesDB(t *testing.T) {
	f := newEditsFixture(t)
	main := newSetItem("Parent")
	kid := newSetItem("Kid").with("max_content_rating", "PG").with("pin", map[string]any{"set": "1111"}).
		with("settings", map[string]any{settingskeys.PlaybackAudioLanguage: "en"})
	guest := newSetItem("Guest")
	f.mustApply(t, setDoc(t, 1, main, kid, guest))
	kidID := f.profileBySyncID(t, kid.syncID()).ID
	f.update(t, f.admin(), kidID, ProfileUpdateRequest{MaxContentRating: new("G")}, true)
	if _, err := f.store.UpsertSettingValue(f.admin(), userstore.SettingIdentity{
		Key: settingskeys.PlaybackAudioLanguage, Scope: "profile", ProfileID: kidID,
	}, json.RawMessage(`"fr"`)); err != nil {
		t.Fatal(err)
	}

	t.Run("a repeat of the held version keeps owner limits", func(t *testing.T) {
		if _, err := f.apply(t, setDoc(t, 1, main, kid, guest)); err != nil {
			t.Fatalf("repeat: %v", err)
		}
	})
	t.Run("a newer set leaves the owner's values and reports them", func(t *testing.T) {
		res := f.mustApply(t, setDoc(t, 2, main, kid.with("max_content_rating", "R").
			with("settings", map[string]any{settingskeys.PlaybackAudioLanguage: "de"}), guest))
		p := f.profileBySyncID(t, kid.syncID())
		if p.MaxContentRating != "G" || !pinMatches(p.PINHash, "1111") {
			t.Fatalf("profile after the set = %+v", p)
		}
		want := []ProfileSetOverride{
			{SyncID: kid.syncID(), Field: "max_content_rating", Value: json.RawMessage(`"G"`)},
			{SyncID: kid.syncID(), Field: "settings." + settingskeys.PlaybackAudioLanguage, Value: json.RawMessage(`"fr"`)},
		}
		if !sameOverrides(res.Overrides, want) || !sameOverrides(f.held(t).Overrides, want) {
			t.Fatalf("overrides: PUT %+v, GET %+v", res.Overrides, f.held(t).Overrides)
		}
	})
	t.Run("a profile the owner removed stays removed and is reported", func(t *testing.T) {
		guestID := f.profileBySyncID(t, guest.syncID()).ID
		if err := f.handler.DeleteProfile(f.admin(), ProfileDeleteCommand{UserID: f.userID, ProfileID: guestID, AccountAdmin: true}); err != nil {
			t.Fatal(err)
		}
		res := f.mustApply(t, setDoc(t, 3, main, kid, guest))
		if f.profileBySyncID(t, guest.syncID()) != nil || !slices.Equal(res.HiddenByOwner, []string{guest.syncID()}) ||
			len(res.LeftOff) != 0 || !slices.Equal(f.held(t).HiddenByOwner, []string{guest.syncID()}) {
			t.Fatalf("hidden: %+v, GET %v", res, f.held(t).HiddenByOwner)
		}
	})
	t.Run("the person's edit of an overridden field ends the override and is kept as history", func(t *testing.T) {
		f.update(t, f.account(), kidID, ProfileUpdateRequest{MaxContentRating: new("PG-13")}, false)
		if got := changedFields(f.held(t), kid.syncID()); !slices.Contains(got, "account:max_content_rating") {
			t.Fatalf("changed_here = %v", got)
		}
		if _, err := f.applySeen(t, setDoc(t, 4, main, kid, guest), f.held(t).EditsToken); err != nil {
			t.Fatal(err)
		}
		var kept *profileedits.Edit
		for _, e := range f.edits(t) {
			if e.Field == "max_content_rating" {
				kept = &e
			}
		}
		held := f.held(t)
		if kept == nil || !kept.ReplacedOwner || kept.SettledAt == nil || kept.ActorUserID != f.userID || kept.At.IsZero() ||
			slices.Contains(changedFields(held, kid.syncID()), "account:max_content_rating") || held.EditsToken != "" {
			t.Fatalf("settled row %+v, held %+v", kept, held)
		}
		if p := f.profileBySyncID(t, kid.syncID()); p.MaxContentRating != "PG" {
			t.Fatalf("the set did not apply the field the person took back: %q", p.MaxContentRating)
		}
	})
}

// TestProfileSetOwnerEditsFollowTheProfileDB: an owner's edits hold however
// a set names the profile. It catches overrides shed by giving the main
// profile a new sync_id, a hidden profile un-hidden by the main profile
// taking its sync_id, and two profiles left with one name because the owner
// renamed one.
func TestProfileSetOwnerEditsFollowTheProfileDB(t *testing.T) {
	f := newEditsFixture(t)
	main, kid, guest := newSetItem("Parent"), newSetItem("Kid"), newSetItem("Guest")
	f.mustApply(t, setDoc(t, 1, main, kid, guest))
	kidID := f.profileBySyncID(t, kid.syncID()).ID
	if err := f.handler.DeleteProfile(f.admin(), ProfileDeleteCommand{UserID: f.userID,
		ProfileID: f.profileBySyncID(t, guest.syncID()).ID, AccountAdmin: true}); err != nil {
		t.Fatal(err)
	}

	t.Run("a name the owner gave one profile refuses another item with that name", func(t *testing.T) {
		f.update(t, f.admin(), kidID, ProfileUpdateRequest{Name: new("Buddy")}, true)
		before := f.state(t)
		_, err := f.applySeen(t, setDoc(t, 2, main, kid, guest, newSetItem("Buddy")), f.held(t).EditsToken)
		var field *ProfileSetFieldError
		if !errors.As(err, &field) || field.Location != "set.selected[3].name" || field.Code != "name_conflict" {
			t.Fatalf("err = %v, want name_conflict at set.selected[3].name", err)
		}
		if f.state(t) != before {
			t.Fatal("a refused set wrote")
		}
		// An earlier item taking that name is the one to rename: the owner's
		// name stays on the later item whatever the set calls it.
		buddy := maps.Clone(main)
		buddy["name"] = "Buddy"
		_, err = f.applySeen(t, setDoc(t, 2, buddy, kid, guest), f.held(t).EditsToken)
		if !errors.As(err, &field) || field.Location != "set.selected[0].name" || field.Code != "name_conflict" {
			t.Fatalf("err = %v, want name_conflict at set.selected[0].name", err)
		}
	})
	t.Run("a set cannot reassign the main profile or drop its limits", func(t *testing.T) {
		f.update(t, f.admin(), f.primary, ProfileUpdateRequest{MaxContentRating: new("PG")}, true)
		before := f.state(t)
		_, err := f.applySeen(t, setDoc(t, 2, main.with("sync_id", uuid.NewString()), kid, guest), f.held(t).EditsToken)
		assertSetField(t, err, "set.selected[0].sync_id")
		if f.state(t) != before || f.profileBySyncID(t, main.syncID()).MaxContentRating != "PG" {
			t.Fatal("reassigned the primary or lost its local rating limit")
		}
	})
	t.Run("the main profile can't take a sync_id the owner removed", func(t *testing.T) {
		before := f.state(t)
		_, err := f.applySeen(t, setDoc(t, 2, main.with("sync_id", guest.syncID()), kid), f.held(t).EditsToken)
		assertSetField(t, err, "set.selected[0].sync_id")
		if f.state(t) != before || !slices.Equal(f.held(t).HiddenByOwner, []string{guest.syncID()}) {
			t.Fatal("the refused set wrote, or the profile is no longer hidden")
		}
	})
}

func pinMatches(hash, pin string) bool {
	return hash != "" && bcrypt.CompareHashAndPassword([]byte(hash), []byte(pin)) == nil
}

func sameOverrides(got, want []ProfileSetOverride) bool {
	return slices.EqualFunc(got, want, func(a, b ProfileSetOverride) bool {
		return a.SyncID == b.SyncID && a.Field == b.Field && string(a.Value) == string(b.Value)
	})
}

// TestProfileSetLockedTokenRecheckDB: an edit that commits after a set's
// first read and before its locked read makes the set stale, and the edit
// and its mark survive. The set is held between the two reads by the
// account lock it waits on. It catches a set that trusts the token its
// first read saw, restores the old name and settles a mark it never saw.
func TestProfileSetLockedTokenRecheckDB(t *testing.T) {
	f := newEditsFixture(t)
	main, kid := newSetItem("Parent"), newSetItem("Kid")
	f.mustApply(t, setDoc(t, 1, main, kid))
	kidID := f.profileBySyncID(t, kid.syncID()).ID
	err := f.applyWhileLocked(t, setDoc(t, 2, main, kid), func(ctx context.Context, editing pgx.Tx) {
		// The person's rename, recorded, commits before the set's locked read.
		if _, err := editing.Exec(ctx, `UPDATE user_profiles SET name = 'Renamed' WHERE user_id = $1 AND id = $2`, f.userID, kidID); err != nil {
			t.Fatal(err)
		}
		if err := profileedits.RecordFields(f.account(), editing, f.userID, kidID, []string{profileedits.FieldName}); err != nil {
			t.Fatal(err)
		}
	})
	if !isStale(err) {
		t.Fatalf("err = %v, want profile_set_stale", err)
	}
	if p := f.profileBySyncID(t, kid.syncID()); p.Name != "Renamed" {
		t.Fatalf("name = %q, want the rename kept", p.Name)
	}
	if got := changedFields(f.held(t), kid.syncID()); !slices.Equal(got, []string{"account:name"}) {
		t.Fatalf("changed_here = %v, want the rename's mark", got)
	}
}

// applyWhileLocked commits a competing change between the set's snapshot
// and the transaction that rechecks it under the account lock.
func (f *editsFixture) applyWhileLocked(t *testing.T, set json.RawMessage, change func(context.Context, pgx.Tx)) error {
	t.Helper()
	ctx := t.Context()

	editing, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = editing.Rollback(context.Background()) }()
	if err := pgstore.LockAccountForImport(ctx, editing, f.userID); err != nil {
		t.Fatal(err)
	}
	var editingPID int
	if err := editing.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&editingPID); err != nil {
		t.Fatal(err)
	}

	applied := make(chan error, 1)
	go func() {
		_, err := f.applySeen(t, set, "")
		applied <- err
	}()
	// The set has read no edits and waits for the account lock.
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.After(10 * time.Second)
	for waiting := false; !waiting; {
		select {
		case err := <-applied:
			t.Fatalf("the set finished (%v) while the account was locked", err)
		case <-deadline:
			t.Fatal("the set never waited for the account lock")
		case <-ticker.C:
			if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
				WHERE datname = current_database() AND $1 = ANY(pg_blocking_pids(pid)))`, editingPID).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
		}
	}
	change(ctx, editing)
	if err := editing.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return <-applied
}

// A limit the server's owner set belongs to the local profile. It holds while
// the profile is outside the person's shared set, and when the profile is
// matched into a set again the set's looser value doesn't replace it.
func TestProfileSetDetachedOverridesDB(t *testing.T) {
	f := newEditsFixture(t)
	main, kid := newSetItem("Parent"), newSetItem("Kid").with("max_content_rating", "PG")
	f.mustApply(t, setDoc(t, 1, main, kid))
	kidID := f.profileBySyncID(t, kid.syncID()).ID
	f.update(t, f.admin(), kidID, ProfileUpdateRequest{MaxContentRating: new("G"), RequestsBlocked: new(true)}, true)

	f.mustApply(t, setDoc(t, 2, main))
	if p, err := f.store.GetProfile(t.Context(), kidID); err != nil || p == nil || p.MaxContentRating != "G" || !p.RequestsBlocked {
		t.Fatalf("profile outside the set = %+v, %v; want the owner's limits kept", p, err)
	}

	pairs, _ := json.Marshal([]map[string]string{{"sync_id": kid.syncID(), "local_id": kidID}})
	if _, err := f.handler.ApplyProfileSet(t.Context(), ProfileSetCommand{UserID: f.userID, PersonKeyID: f.keyID,
		Set: selectedSet(t, "update", 2, 3, []setItem{main, kid}), Pairs: pairs}); err != nil {
		t.Fatal(err)
	}
	if p := f.profileBySyncID(t, kid.syncID()); p.ID != kidID || p.MaxContentRating != "G" || !p.RequestsBlocked {
		t.Fatalf("rematch lost the owner's rating or request controls: %s, %t", p.MaxContentRating, p.RequestsBlocked)
	}
}

// A profile set can't create more profiles than the account's limit, read
// under the account lock: a limit lowered after the set was planned holds.
func TestProfileSetLockedLimitRecheckDB(t *testing.T) {
	f := newEditsFixture(t)
	main := newSetItem("Parent")
	f.mustApply(t, setDoc(t, 1, main))
	err := f.applyWhileLocked(t, setDoc(t, 2, main, newSetItem("Extra")), func(ctx context.Context, editing pgx.Tx) {
		if _, err := editing.Exec(ctx, `UPDATE users SET max_profiles=1 WHERE id=$1`, f.userID); err != nil {
			t.Fatal(err)
		}
	})
	var field *ProfileSetFieldError
	if !errors.As(err, &field) || field.Code != "profile_limit" {
		t.Fatalf("changed limit: %v", err)
	}
	held := f.held(t)
	if held.MaxProfiles != 1 || held.Version != 1 || len(held.Items) != 1 {
		t.Fatal("selection used an outdated limit")
	}
}

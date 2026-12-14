package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/settingskeys"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

func selectedSet(t *testing.T, intent string, base, version int, items []setItem, deleted ...string) json.RawMessage {
	t.Helper()
	doc := map[string]any{"version": version, "base_version": base, "intent": intent, "selected": items}
	if len(deleted) != 0 {
		doc["delete_ids"] = deleted
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestProfileSetConsentDB(t *testing.T) {
	f := newEditsFixture(t)
	ctx := t.Context()
	main, other := newSetItem("Parent"), newSetItem("Other").with("pin", map[string]any{"set": "1234"}).
		with("is_child", true).with("max_content_rating", "PG").with("max_advisory_age", 10).
		with("require_advisory_age", true).with("requests_blocked", true).
		with("settings", map[string]any{settingskeys.PlaybackAudioLanguage: "fr"})
	legacy, _ := json.Marshal(map[string]any{"version": 8, "items": []setItem{main}})
	if _, err := f.apply(t, legacy); err == nil {
		t.Fatal("legacy writer joined without consent")
	}
	if _, err := f.apply(t, selectedSet(t, "update", 0, 1, []setItem{main})); !isStale(err) {
		t.Fatalf("update before join: %v", err)
	}
	join := selectedSet(t, "join", 0, 1, []setItem{main, other})
	f.mustApply(t, join)
	joined := f.state(t)
	f.mustApply(t, join)
	if joined != f.state(t) {
		t.Fatal("repeated join wrote again")
	}
	local := f.profileBySyncID(t, other.syncID())
	if err := f.store.SetProgress(ctx, local.ID, "movie:x", 60, 600, userstore.ProgressThresholds{}); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []json.RawMessage{legacy,
		selectedSet(t, "join", 1, 2, []setItem{main}),
		selectedSet(t, "update", 0, 2, []setItem{main}),
		selectedSet(t, "update", 1, 2, []setItem{newSetItem("Parent")}),
		selectedSet(t, "update", 1, 2, []setItem{main}, main.syncID()),
		selectedSet(t, "update", 1, 2, []setItem{main}, uuid.NewString()),
		selectedSet(t, "update", 1, 2, []setItem{main, other}, other.syncID()),
		selectedSet(t, "update", 1, 2, []setItem{main}, other.syncID(), other.syncID()),
		selectedSet(t, "detach", 1, 2, []setItem{}, other.syncID()),
	} {
		if _, err := f.apply(t, raw); err == nil || joined != f.state(t) {
			t.Fatalf("invalid selection accepted or wrote: %v", err)
		}
	}
	f.mustApply(t, selectedSet(t, "update", 1, 2, []setItem{main}))
	retained, err := f.store.GetProfile(ctx, local.ID)
	if err != nil || retained == nil || retained.SyncID != "" || retained.PINHash != local.PINHash || retained.PINRevision != local.PINRevision {
		t.Fatalf("deselected profile lost state: %v", err)
	}
	if _, err := f.apply(t, selectedSet(t, "update", 2, 3, []setItem{main}, other.syncID())); err == nil {
		t.Fatal("deleted a detached profile")
	}
	leave := selectedSet(t, "detach", 2, 3, []setItem{})
	f.mustApply(t, leave)
	detached := f.state(t)
	f.mustApply(t, leave)
	if _, err := f.apply(t, selectedSet(t, "update", 3, 8, []setItem{main})); !isStale(err) {
		t.Fatalf("delayed update after detach: %v", err)
	}
	if _, err := f.apply(t, selectedSet(t, "join", 1, 8, []setItem{main})); !isStale(err) {
		t.Fatalf("old consent after detach: %v", err)
	}
	if _, err := f.apply(t, legacy); err == nil {
		t.Fatal("legacy writer rejoined")
	}
	requireDetachedHousehold(t, f, local.ID, detached)
	pairs, _ := json.Marshal([]map[string]string{{"sync_id": other.syncID(), "local_id": local.ID}})
	_, err = f.handler.ApplyProfileSet(ctx, ProfileSetCommand{UserID: f.userID, PersonKeyID: f.keyID, Set: selectedSet(t, "join", 3, 8, []setItem{main, other}), Pairs: pairs})
	if err != nil || f.profileBySyncID(t, other.syncID()).ID != local.ID {
		t.Fatalf("rejoin: %v", err)
	}
	var progress int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM user_watch_progress WHERE user_id=$1 AND profile_id=$2`, f.userID, local.ID).Scan(&progress); err != nil || progress != 1 {
		t.Fatalf("retained progress rows = %d, err %v", progress, err)
	}
}

func requireDetachedHousehold(t *testing.T, f *editsFixture, childID, detached string) {
	t.Helper()
	got := f.held(t)
	if got.Participating || len(got.LocalOnly) != 2 || len(got.Items) != 0 || got.Version != 3 || detached != f.state(t) {
		t.Fatalf("detach left %d local profiles and %d shared at version %d, participating %t", len(got.LocalOnly), len(got.Items), got.Version, got.Participating)
	}
	for _, profile := range got.LocalOnly {
		if profile.ID == childID {
			if !profile.HasPIN || !profile.IsChild || profile.MaxContentRating != "PG" || profile.MaxAdvisoryAge != 10 || !profile.RequireAdvisoryAge || !profile.RequestsBlocked || string(profile.Settings[settingskeys.PlaybackAudioLanguage]) != `"fr"` {
				t.Fatalf("local import lost restrictions or preferences: %+v", profile)
			}
		}
		if profile.IsPrimary != (profile.ID == f.primary) || (profile.ID != f.primary && profile.ID != childID) {
			t.Fatal("detachment changed the main profile or local identity")
		}
	}
}

func TestProfileSetSharedPINDB(t *testing.T) {
	f := newEditsFixture(t)
	kid := newSetItem("Kid").with("pin", map[string]any{"set": "1234"})
	f.mustApply(t, setDoc(t, 1, newSetItem("Parent"), kid))
	before := f.state(t)
	id := f.profileBySyncID(t, kid.syncID()).ID
	for _, admin := range []bool{true, false} {
		var ctx context.Context
		if admin {
			ctx = f.admin()
		} else {
			ctx = actingAs(f.userID, false, &f.adminID)
		}
		for _, pin := range []string{"", "2222"} {
			_, err := f.handler.UpdateProfile(ctx, ProfileUpdateCommand{UserID: f.userID, ProfileID: id, ActiveProfileID: f.primary, VerifyProfile: noProfileVerification, AccountAdmin: admin, Request: ProfileUpdateRequest{PIN: &pin}})
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden || f.state(t) != before {
				t.Fatalf("owner PIN edit: %v", err)
			}
		}
	}
	// A direct store write checks membership again after locking the row.
	if err := f.store.UpdateProfile(f.admin(), id, userstore.UpdateProfileInput{PINHash: new("")}); !errors.Is(err, userstore.ErrSharedProfilePIN) {
		t.Fatalf("owner PIN clear through the store: %v", err)
	}
	f.update(t, f.account(), id, ProfileUpdateRequest{PIN: new("4321")}, false)
	if got := changedFields(f.held(t), kid.syncID()); len(got) != 1 || got[0] != "account:pin" {
		t.Fatalf("changed_here = %v", got)
	}
}

// An owner change belongs to the local profile. Detaching it neither
// releases that change nor transfers it to a different match for the same ID.
func TestProfileSetDetachedOverridesDB(t *testing.T) {
	f := newEditsFixture(t)
	ctx := t.Context()
	main, kid, other := newSetItem("Parent"), newSetItem("Kid").with("max_content_rating", "PG"), newSetItem("Other")
	f.mustApply(t, setDoc(t, 1, main, kid, other))
	kidID := f.profileBySyncID(t, kid.syncID()).ID
	otherID := f.profileBySyncID(t, other.syncID()).ID
	f.update(t, f.admin(), kidID, ProfileUpdateRequest{MaxContentRating: new("G"), RequestsBlocked: new(true)}, true)
	f.update(t, f.admin(), f.primary, ProfileUpdateRequest{RequestsBlocked: new(true)}, true)
	pair := func(version int, intent string, item setItem, localID string) {
		t.Helper()
		pairs, _ := json.Marshal([]map[string]string{{"sync_id": item.syncID(), "local_id": localID}})
		_, err := f.handler.ApplyProfileSet(ctx, ProfileSetCommand{UserID: f.userID, PersonKeyID: f.keyID, Set: selectedSet(t, intent, version-1, version, []setItem{main, item}), Pairs: pairs})
		if err != nil {
			t.Fatal(err)
		}
	}
	f.mustApply(t, setDoc(t, 2, main))
	pair(3, "update", kid, kidID)
	if p := f.profileBySyncID(t, kid.syncID()); p.ID != kidID || p.MaxContentRating != "G" || !p.RequestsBlocked {
		t.Errorf("rematch lost owner's rating or request controls: %s, %t", p.MaxContentRating, p.RequestsBlocked)
	}
	f.mustApply(t, selectedSet(t, "detach", 3, 4, []setItem{}))
	if len(f.held(t).Overrides) != 0 {
		t.Fatal("detached overrides leaked into the shared set")
	}
	records, err := f.handler.ListProfileSetEdits(ctx, f.userID)
	if err != nil || len(records) != 3 {
		t.Fatalf("owner cannot review retained fields: %v, %v", records, err)
	}
	cleared, err := f.handler.ClearProfileSetOverride(f.admin(), ProfileSetClearCommand{UserID: f.userID, ProfileID: kidID, Field: "requests_blocked"})
	if err != nil || cleared.Applied {
		t.Fatalf("clear while detached: %+v, %v", cleared, err)
	}
	pair(5, "join", kid.with("name", "Other"), otherID)
	if p := f.profileBySyncID(t, kid.syncID()); p.ID != otherID || p.MaxContentRating != "PG" || p.RequestsBlocked || len(overriddenFields(f.held(t), kid.syncID())) != 0 {
		t.Fatal("another local profile inherited the original child's overrides")
	}
	if !f.profileBySyncID(t, main.syncID()).RequestsBlocked {
		t.Fatal("opt-out lost the owner's change to the main profile")
	}
	f.update(t, f.admin(), otherID, ProfileUpdateRequest{RequestsBlocked: new(true), MaxContentRating: new("G")}, true)
	f.mustApply(t, setDoc(t, 6, main))
	// Local edits replace only the touched override, even while disconnected.
	f.update(t, f.account(), otherID, ProfileUpdateRequest{MaxContentRating: new("PG-13")}, false)
	retained := 0
	for _, e := range f.edits(t) {
		if e.DetachedID == otherID {
			retained++
			if e.Field != "requests_blocked" {
				t.Fatalf("retained a replaced field: %s", e.Field)
			}
		}
	}
	if retained != 1 {
		t.Fatalf("retained %d overrides after a local edit, want 1", retained)
	}
	if err := f.handler.DeleteProfile(f.admin(), ProfileDeleteCommand{UserID: f.userID, ProfileID: otherID, AccountAdmin: true}); err != nil {
		t.Fatal(err)
	}
	for _, e := range f.edits(t) {
		if e.DetachedID == otherID {
			t.Fatal("deleting a retained local profile left its owner field")
		}
	}

	rematch := kid.with("sync_id", uuid.NewString())
	pair(7, "update", rematch, kidID)
	if p := f.profileBySyncID(t, rematch.syncID()); p.MaxContentRating != "G" || p.RequestsBlocked {
		t.Fatal("new shared ID did not retain exactly the uncleared owner field")
	}
	cleared, err = f.handler.ClearProfileSetOverride(f.admin(), ProfileSetClearCommand{UserID: f.userID, ProfileID: kidID, Field: "max_content_rating"})
	if err != nil || !cleared.Applied || f.profileBySyncID(t, rematch.syncID()).MaxContentRating != "PG" {
		t.Fatalf("clear after rematching: %+v, %v", cleared, err)
	}
	f.update(t, f.admin(), kidID, ProfileUpdateRequest{RequestsBlocked: new(true)}, true)
	f.mustApply(t, selectedSet(t, "update", 7, 8, []setItem{main}, rematch.syncID()))
	for _, e := range f.edits(t) {
		if e.SyncID == rematch.syncID() {
			t.Fatal("explicit deletion retained an owner field")
		}
	}
}

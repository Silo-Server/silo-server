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
	got := f.held(t)
	if got.Participating || len(got.LocalOnly) != 2 || len(got.Items) != 0 || got.Version != 3 || detached != f.state(t) {
		t.Fatalf("detach left %d local profiles and %d shared at version %d, participating %t", len(got.LocalOnly), len(got.Items), got.Version, got.Participating)
	}
	for _, profile := range got.LocalOnly {
		if profile.ID == local.ID {
			if !profile.HasPIN || !profile.IsChild || profile.MaxContentRating != "PG" || profile.MaxAdvisoryAge != 10 || !profile.RequireAdvisoryAge || !profile.RequestsBlocked || string(profile.Settings[settingskeys.PlaybackAudioLanguage]) != `"fr"` {
				t.Fatalf("local import lost restrictions or preferences: %+v", profile)
			}
		}
		if profile.IsPrimary != (profile.ID == f.primary) || (profile.ID != f.primary && profile.ID != local.ID) {
			t.Fatal("detachment changed the main profile or local identity")
		}
	}
	pairs, _ := json.Marshal([]map[string]string{{"sync_id": other.syncID(), "local_id": local.ID}})
	_, err = f.handler.ApplyProfileSet(ctx, ProfileSetCommand{UserID: f.userID, Signed: true, Set: selectedSet(t, "join", 3, 8, []setItem{main, other}), Pairs: pairs})
	if err != nil || f.profileBySyncID(t, other.syncID()).ID != local.ID {
		t.Fatalf("rejoin: %v", err)
	}
	var progress int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM user_watch_progress WHERE user_id=$1 AND profile_id=$2`, f.userID, local.ID).Scan(&progress); err != nil || progress != 1 {
		t.Fatalf("retained progress rows = %d, err %v", progress, err)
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

package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

func TestBatchSettingValuesSelfServiceAuthorizationAndAtomicity(t *testing.T) {
	ctx := t.Context()
	handler, store := newValuesTestHandler(t)
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "profile-child", Name: "Child", IsChild: true}); err != nil {
		t.Fatalf("CreateProfile child: %v", err)
	}

	// Non-primary profile trying to write primary profile's setting must fail with 403 before writing anything.
	_, err := handler.BatchSettingValues(ctx, 1, []UserSettingBatchEntry{
		{
			Identity: SettingIdentityRequest{Key: "ui.theme", Scope: "profile", ActiveProfileID: "profile-child"},
			Value:    json.RawMessage(`"midnight-cinema"`),
		},
		{
			Identity: SettingIdentityRequest{Key: "ui.theme", Scope: "profile", ActiveProfileID: "profile-child", ProfileID: "profile-1"},
			Value:    json.RawMessage(`"cinema-light"`),
		},
	})
	var entryErr *SettingBatchEntryError
	if !errors.As(err, &entryErr) || entryErr.Index != 1 || entryErr.Err.Status != http.StatusForbidden {
		t.Fatalf("expected 403 on entry 1, got %v", err)
	}
	// Verify entry 0 was not written either (all-or-nothing).
	if v, err := store.GetSettingValue(ctx, userstore.SettingIdentity{Key: "ui.theme", Scope: "profile", ProfileID: "profile-child"}); err != nil || v != nil {
		t.Fatalf("entry 0 should remain unwritten after authorization failure, got %+v, err=%v", v, err)
	}

	// Duplicate/mirrored collision rejected atomically before any write.
	_, err = handler.BatchSettingValues(ctx, 1, []UserSettingBatchEntry{
		{
			Identity: SettingIdentityRequest{Key: "playback.intro_skip_mode", Scope: "profile", ActiveProfileID: "profile-1"},
			Value:    json.RawMessage(`"always"`),
		},
		{
			Identity: SettingIdentityRequest{Key: "playback.auto_skip_intro", Scope: "profile", ActiveProfileID: "profile-1"},
			Value:    json.RawMessage(`false`),
		},
	})
	if !errors.As(err, &entryErr) || entryErr.Index != 1 {
		t.Fatalf("expected mirror collision error at index 1, got %v", err)
	}

	// Valid own-profile batch write + delete commits atomically.
	views, err := handler.BatchSettingValues(ctx, 1, []UserSettingBatchEntry{
		{
			Identity: SettingIdentityRequest{Key: "ui.theme", Scope: "profile", ActiveProfileID: "profile-1"},
			Value:    json.RawMessage(`"midnight-cinema"`),
		},
		{
			Identity: SettingIdentityRequest{Key: "playback.intro_skip_mode", Scope: "profile", ActiveProfileID: "profile-1"},
			Value:    json.RawMessage(`"always"`),
		},
	})
	if err != nil {
		t.Fatalf("BatchSettingValues valid: %v", err)
	}
	if len(views) != 2 || !views[0].IsSet || !views[1].IsSet {
		t.Fatalf("unexpected views: %+v", views)
	}
	stored, err := store.GetSettingValue(ctx, userstore.SettingIdentity{Key: "ui.theme", Scope: "profile", ProfileID: "profile-1"})
	if err != nil || stored == nil || string(stored.Value) != `"midnight-cinema"` {
		t.Fatalf("stored ui.theme = %+v, err=%v", stored, err)
	}
}

package sections

import (
	"context"
	"database/sql"
	"encoding/json"

	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/settingskeys"
	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

func newNextUpModeTestStore(t *testing.T) userstore.UserStore {
	t.Helper()

	dsn := "file:" + strings.NewReplacer("/", "_", " ", "_").Replace(t.Name()) + "?mode=memory&cache=shared"
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})

	if err := userdb.InitSchema(db); err != nil {
		t.Fatalf("init schema: %v", err)
	}

	store := userdb.NewSQLiteUserStore(db)
	if err := store.CreateProfile(context.Background(), userstore.Profile{ID: "profile-1", Name: "Main"}); err != nil {
		t.Fatalf("create profile: %v", err)
	}
	return store
}

func upsertNextUpMode(t *testing.T, store userstore.UserStore, profileID, mode string) {
	t.Helper()
	if _, err := store.UpsertSettingValue(context.Background(), userstore.SettingIdentity{
		Key:       settingskeys.UiNextUpMode,
		Scope:     settingscontract.ScopeProfile,
		ProfileID: profileID,
	}, json.RawMessage(`"`+mode+`"`)); err != nil {
		t.Fatalf("upsert canonical next-up mode: %v", err)
	}
}

// TestNextUpModeProfileIsolation: one profile's canonical mode must not leak
// into another profile on the same account.
func TestNextUpModeProfileIsolation(t *testing.T) {
	ctx := context.Background()
	store := newNextUpModeTestStore(t)
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "profile-2", Name: "Kids"}); err != nil {
		t.Fatalf("create second profile: %v", err)
	}

	upsertNextUpMode(t, store, "profile-1", NextUpModeSeparate)

	if got := NextUpMode(ctx, store, nil, "profile-2"); got != NextUpModeCombined {
		t.Errorf("NextUpMode for the other profile = %q, want %q", got, NextUpModeCombined)
	}
}

// TestNextUpModeScopeForAnotherProfileIsNotUsed: the scope answers only for
// the profile it was resolved for.
func TestNextUpModeScopeForAnotherProfileIsNotUsed(t *testing.T) {
	store := newNextUpModeTestStore(t)
	ctx := access.SetScope(context.Background(), access.Scope{
		UserID: 1, ProfileID: "profile-2", NextUpMode: NextUpModeSeparate,
	})
	if got := NextUpMode(ctx, store, nil, "profile-1"); got != NextUpModeCombined {
		t.Errorf("NextUpMode = %q, want profile-1's stored default %q", got, NextUpModeCombined)
	}
}

type staticNextUpAdminDefaults map[string]string

func (d staticNextUpAdminDefaults) Get(_ context.Context, key string) (string, error) {
	return d[key], nil
}

func TestNextUpRewatchDefaultsAndProfileIsolation(t *testing.T) {
	ctx := context.Background()
	store := newNextUpModeTestStore(t)
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "profile-2", Name: "Kids"}); err != nil {
		t.Fatalf("create second profile: %v", err)
	}
	if NextUpRewatch(ctx, store, nil, "profile-1") {
		t.Error("NextUpRewatch default = true, want false")
	}
	adminOn := staticNextUpAdminDefaults{
		settingscontract.AdminDefaultSettingKey(settingskeys.UiNextUpRewatch): "true",
	}
	if !NextUpRewatch(ctx, store, adminOn, "profile-1") {
		t.Error("NextUpRewatch with admin_default=true = false, want true")
	}
	if _, err := store.UpsertSettingValue(ctx, userstore.SettingIdentity{
		Key:       settingskeys.UiNextUpRewatch,
		Scope:     settingscontract.ScopeProfile,
		ProfileID: "profile-1",
	}, json.RawMessage("false")); err != nil {
		t.Fatalf("upsert profile-1 rewatch: %v", err)
	}
	if NextUpRewatch(ctx, store, adminOn, "profile-1") {
		t.Error("NextUpRewatch profile override false lost to admin_default=true")
	}
	if !NextUpRewatch(ctx, store, adminOn, "profile-2") {
		t.Error("NextUpRewatch profile-2 did not inherit admin_default=true")
	}
	scopedCtx := access.SetScope(ctx, access.Scope{
		UserID: 1, ProfileID: "profile-1", NextUpMode: NextUpModeCombined, NextUpRewatch: true,
	})
	if !NextUpRewatch(scopedCtx, store, nil, "profile-1") {
		t.Error("NextUpRewatch did not read resolved access scope")
	}
}

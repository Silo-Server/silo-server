package sections

import (
	"context"
	"database/sql"

	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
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

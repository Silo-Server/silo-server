package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/activitylog"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/audiobooks"
	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// absAuditWriter keeps the activity rows the ABS routes queue.
type absAuditWriter struct {
	mu      sync.Mutex
	entries []activitylog.LogEntry
}

func (w *absAuditWriter) Write(e activitylog.LogEntry) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.entries = append(w.entries, e)
}

func (*absAuditWriter) Close() error { return nil }

// absAdminKey signs the API key sa_admin in as an account with no profile.
type absAdminKey struct{ userID int }

func (k absAdminKey) AuthenticateAPIKey(_ context.Context, key string) (abs.Principal, error) {
	if key != "sa_admin" {
		return abs.Principal{}, abs.ErrAPIKeyRefused
	}
	return abs.Principal{UserID: strconv.Itoa(k.userID)}, nil
}

// absAdminAccess resolves every caller as an acting administrator.
type absAdminAccess struct{}

func (absAdminAccess) ResolveABSAccess(context.Context, string, string) (catalog.AccessFilter, error) {
	return catalog.AccessFilter{}, nil
}

func (absAdminAccess) ResolveABSOwnerAccess(context.Context, string, string) (catalog.AccessFilter, bool, error) {
	return catalog.AccessFilter{}, true, nil
}

// noAudiobooks is a catalog without audiobook libraries.
type noAudiobooks struct{ abs.MediaStore }

func (noAudiobooks) ListAudiobookLibraries(context.Context, catalog.AccessFilter) ([]abs.AudiobookLibrary, error) {
	return nil, nil
}

// TestABSAdminUserCreateIsAuditedDB: an account an administrator creates
// through the Audiobookshelf API is audited as one created through
// /api/v2/admin: a user.created row naming the administrator and the new
// account, and no second row for the request.
func TestABSAdminUserCreateIsAuditedDB(t *testing.T) {
	pool := multinodeTestPool(t)
	ctx := t.Context()
	users := auth.NewUserRepository(pool)
	admin := absAdminTestAccount(t, pool, users)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM activity_log WHERE user_id = $1`, admin.ID)
	})
	accounts := handlers.NewAdminHandler(users, pool, pgstore.NewPostgresProvider(pool))
	accounts.AccessGroups = access.NewGroupStore(pool)
	writer := &absAuditWriter{}
	h := abs.New(abs.Dependencies{
		MediaStore:     noAudiobooks{},
		APIKeys:        absAdminKey{userID: admin.ID},
		AccessResolver: absAdminAccess{},
		AccountResolver: func(context.Context, string, string) (abs.Account, error) {
			return abs.Account{Username: admin.Username, ActingAdmin: true}, nil
		},
		Admin: &audiobooks.ABSAccountAdminStore{Pool: pool},
		Audit: abs.AuditLog{Writer: writer, NodeID: "abs-audit-test"},
	})
	h.SetAccountManager(&absAccountManager{admin: accounts, pool: pool})
	// The listener resolves the client address the rows record.
	router := chi.NewRouter()
	router.Use(clientip.Middleware(clientip.NewResolver(nil)))
	h.Mount(router)

	name := fmt.Sprintf("absaudit-%d", time.Now().UnixNano())
	req := httptest.NewRequest(http.MethodPost, "/api/users",
		strings.NewReader(`{"username":"`+name+`","password":"`+absAdminTestPassword+`","type":"user","isActive":true}`))
	req.Header.Set("Authorization", "Bearer sa_admin")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	var created struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &created) != nil || created.User.ID == "" {
		t.Fatalf("POST /api/users = %d %s; want 200 with the new user", rec.Code, rec.Body)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id::text = $1`, created.User.ID)
	})

	var (
		actor            *int
		targetType, path string
	)
	err := pool.QueryRow(ctx, `SELECT user_id, target_type, path FROM activity_log
		WHERE action = 'user.created' AND target_id = $1`, created.User.ID).Scan(&actor, &targetType, &path)
	if err != nil {
		t.Fatalf("user.created row for account %s: %v", created.User.ID, err)
	}
	if actor == nil || *actor != admin.ID || targetType != "user" || path != "/api/users" {
		t.Fatalf("user.created row: actor %v, target type %q, path %q; want admin %d, user, /api/users", actor, targetType, path, admin.ID)
	}

	writer.mu.Lock()
	defer writer.mu.Unlock()
	if len(writer.entries) != 1 {
		t.Fatalf("request rows queued = %d; want 1", len(writer.entries))
	}
	if e := writer.entries[0]; !e.Persisted || e.UserID == nil || *e.UserID != admin.ID || e.Method != http.MethodPost || e.StatusCode != http.StatusOK {
		t.Fatalf("request row = %+v; want the admin's POST, already stored as its user.created row", e)
	}
}

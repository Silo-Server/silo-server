package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/auditmutation/audittest"
)

type auditActionsDB struct {
	pool     *pgxpool.Pool
	svc      *Service
	sessions *SessionRepository
	users    *UserRepository
	keys     *APIKeyRepository
	suffix   string
	ids      []int
}

func newAuditActionsDB(t *testing.T) *auditActionsDB {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	users, sessions := NewUserRepository(pool), NewSessionRepository(pool)
	jwt := NewJWTService("audit-actions-test", 15*time.Minute, 24*time.Hour)
	d := &auditActionsDB{pool: pool, sessions: sessions, users: users, keys: NewAPIKeyRepository(pool),
		svc: NewService(NewLocalProvider(users, sessions), jwt, sessions, users, nil, nil, nil), suffix: strconv.FormatInt(time.Now().UnixNano(), 10)}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM api_keys WHERE user_id = ANY($1)`, d.ids)
		_, _ = pool.Exec(ctx, `DELETE FROM auth_sessions WHERE user_id = ANY($1) OR impersonator_user_id = ANY($1)`, d.ids)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = ANY($1)`, d.ids)
	})
	return d
}

// account inserts an enabled account whose password is "password".
func (d *auditActionsDB) account(t *testing.T, role string, owner bool) int {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte("password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("audit-%s-%d", d.suffix, len(d.ids))
	var id int
	if err := d.pool.QueryRow(t.Context(), `INSERT INTO users(username, email, password_hash, role, enabled, is_owner)
		VALUES ($1, $2, $3, $4, true, $5) RETURNING id`, name, name+"@example.invalid", string(hash), role, owner).Scan(&id); err != nil {
		t.Fatal(err)
	}
	d.ids = append(d.ids, id)
	return id
}

func (d *auditActionsDB) session(t *testing.T, userID int) string {
	t.Helper()
	id := uuid.NewString()
	if _, err := d.pool.Exec(t.Context(), `INSERT INTO auth_sessions(id, user_id, device_name, expires_at) VALUES ($1, $2, 'audit', now() + interval '1 day')`, id, userID); err != nil {
		t.Fatal(err)
	}
	return id
}

func (d *auditActionsDB) ctx(t *testing.T, method, pattern, path string, actor int, optIn bool) context.Context {
	t.Helper()
	ctx, _ := audittest.Context(t, d.pool, audittest.Request{Method: method, Pattern: pattern, Path: path, UserID: &actor, OptIn: optIn})
	return ctx
}

func noRows(t *testing.T, pool *pgxpool.Pool, action, targetType, targetID string) {
	t.Helper()
	if rows := audittest.Rows(t, pool, action, targetType, targetID); len(rows) != 0 {
		t.Fatalf("%s %s #%s: unexpected rows %+v", action, targetType, targetID, rows)
	}
}

func TestImpersonationAuditDB(t *testing.T) {
	d := newAuditActionsDB(t)
	admin, viewed := d.account(t, "admin", false), d.account(t, "user", false)
	viewedID := strconv.Itoa(viewed)

	start := d.ctx(t, http.MethodPost, "/api/v2/admin/users/{id}/impersonate", "/api/v2/admin/users/"+viewedID+"/impersonate", admin, false)
	pair, _, _, err := d.svc.StartImpersonation(start, admin, viewed, "audit", "")
	if err != nil {
		t.Fatal(err)
	}
	claims, err := d.svc.jwt.ValidateToken(pair.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	started := audittest.One(t, d.pool, auditmutation.ActionImpersonationStarted, auditmutation.TargetUser, viewedID)
	if started.UserID == nil || *started.UserID != admin || started.ImpersonatorUserID != nil || started.StatusCode != http.StatusOK {
		t.Fatalf("start actor/status: %s", started.Raw)
	}
	if got := audittest.Value(started.Change(t, "impersonation_session_id").After); got != `"`+claims.SessionID+`"` {
		t.Fatalf("started session %s", got)
	}
	started.AssertNoSecrets(t, pair.AccessToken, pair.RefreshToken)

	// Ending runs in the impersonated session: the subject is the viewed
	// account and the impersonator is the acting administrator.
	end := func(optIn bool, path string) context.Context {
		ctx, _ := audittest.Context(t, d.pool, audittest.Request{Method: http.MethodPost, Pattern: path, Path: path,
			UserID: &viewed, Impersonator: &admin, SessionID: claims.SessionID, OptIn: optIn})
		return ctx
	}
	if err := d.svc.EndImpersonation(end(true, "/api/v2/auth/impersonation/end"), claims.SessionID, admin+1000000); !errors.Is(err, ErrImpersonationNotAllowed) {
		t.Fatalf("foreign impersonator: %v", err)
	}
	noRows(t, d.pool, auditmutation.ActionImpersonationEnded, auditmutation.TargetUser, viewedID)
	if err := d.svc.EndImpersonation(end(true, "/api/v2/auth/impersonation/end"), claims.SessionID, admin); err != nil {
		t.Fatal(err)
	}
	ended := audittest.One(t, d.pool, auditmutation.ActionImpersonationEnded, auditmutation.TargetUser, viewedID)
	if ended.ImpersonatorUserID == nil || *ended.ImpersonatorUserID != admin || *ended.UserID != viewed || ended.StatusCode != http.StatusNoContent {
		t.Fatalf("end actor/status: %s", ended.Raw)
	}
	if got := audittest.Value(ended.Change(t, "impersonation_session_id").Before); got != `"`+claims.SessionID+`"` {
		t.Fatalf("ended session %s", got)
	}
	// Ending an ended session succeeds and records nothing more.
	if err := d.svc.EndImpersonation(end(true, "/api/v2/auth/impersonation/end"), claims.SessionID, admin); err != nil {
		t.Fatal(err)
	}
	audittest.One(t, d.pool, auditmutation.ActionImpersonationEnded, auditmutation.TargetUser, viewedID)
}

func TestOwnershipTransferAuditDB(t *testing.T) {
	d := newAuditActionsDB(t)
	// The installation has at most one Owner. Borrow an existing one and hand
	// ownership back afterwards.
	var owner int
	err := d.pool.QueryRow(t.Context(), `SELECT id FROM users WHERE is_owner`).Scan(&owner)
	borrowed := err == nil
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		owner = d.account(t, "admin", true)
	case err != nil:
		t.Fatal(err)
	}
	next := d.account(t, "admin", false)
	if borrowed {
		t.Cleanup(func() { _, _ = d.users.TransferOwnership(context.Background(), next, owner) })
	}
	nextID := strconv.Itoa(next)
	path := "/api/v2/admin/users/" + nextID + "/transfer-ownership"
	pattern := "/api/v2/admin/users/{id}/transfer-ownership"
	if _, err := d.users.TransferOwnership(d.ctx(t, http.MethodPost, pattern, path, next, false), next, owner); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("transfer by a non-owner: %v", err)
	}
	noRows(t, d.pool, auditmutation.ActionOwnershipTransferred, auditmutation.TargetUser, strconv.Itoa(owner))
	if _, err := d.users.TransferOwnership(d.ctx(t, http.MethodPost, pattern, path, owner, false), owner, next); err != nil {
		t.Fatal(err)
	}
	row := audittest.One(t, d.pool, auditmutation.ActionOwnershipTransferred, auditmutation.TargetUser, nextID)
	change := row.Change(t, "owner_user_id")
	if *row.UserID != owner || row.StatusCode != http.StatusNoContent || audittest.Value(change.Before) != strconv.Itoa(owner) || audittest.Value(change.After) != nextID {
		t.Fatalf("transfer row: %s", row.Raw)
	}

	// Nobody views the server as its Owner, and only the Owner views it as
	// another admin, which the former Owner is now.
	other := d.account(t, "admin", false)
	for name, viewed := range map[string]int{"the Owner": next, "another admin": owner} {
		if _, _, _, err := d.svc.StartImpersonation(t.Context(), other, viewed, "audit", ""); !errors.Is(err, ErrImpersonationNotAllowed) {
			t.Errorf("an admin viewing as %s = %v, want ErrImpersonationNotAllowed", name, err)
		}
	}
}

// Creating and deleting an API key each leave one audit row naming the key,
// its owner and its scopes, and never the key itself.
func TestAPIKeyAuditDB(t *testing.T) {
	d := newAuditActionsDB(t)
	admin, owner := d.account(t, "admin", false), d.account(t, "admin", false)
	key, err := d.keys.Create(d.ctx(t, http.MethodPost, "/api/v2/admin/api-keys", "/api/v2/admin/api-keys", admin, false), owner, "Backup job", []string{"library:read"})
	if err != nil {
		t.Fatal(err)
	}
	keyID := strconv.FormatInt(key.ID, 10)
	created := audittest.One(t, d.pool, auditmutation.ActionAPIKeyCreated, auditmutation.TargetAPIKey, keyID)
	created.AssertNoSecrets(t, key.Key, key.Key[:11], key.Key[3:])
	for field, want := range map[string]string{"label": `"Backup job"`, "user_id": strconv.Itoa(owner), "scopes": `["library:read"]`} {
		if got := audittest.Value(created.Change(t, field).After); got != want {
			t.Fatalf("created %s = %s, want %s", field, got, want)
		}
	}
	if created.StatusCode != http.StatusCreated || *created.UserID != admin {
		t.Fatalf("created actor/status: %s", created.Raw)
	}

	if err := d.keys.DeleteByAdminConditional(d.ctx(t, http.MethodDelete, "/api/v2/admin/api-keys/{id}", "/api/v2/admin/api-keys/"+keyID, admin, false), key.ID, APIKeyPrecondition{Any: true}); err != nil {
		t.Fatal(err)
	}
	deleted := audittest.One(t, d.pool, auditmutation.ActionAPIKeyDeleted, auditmutation.TargetAPIKey, keyID)
	deleted.AssertNoSecrets(t, key.Key, key.Key[:11])
	if audittest.Value(deleted.Change(t, "label").Before) != `"Backup job"` || *deleted.UserID != admin {
		t.Fatalf("admin delete: %s", deleted.Raw)
	}
}

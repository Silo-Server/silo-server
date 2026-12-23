package apiv2

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
)

// reachDB drives listSessions and deleteSession through the router against
// sessions stored in Postgres, each caller authenticated as one stored
// session.
type reachDB struct {
	pool    *pgxpool.Pool
	suffix  string
	users   map[int]*models.User
	claims  map[string]*auth.Claims
	deps    Dependencies
	keys    map[string]*models.APIKey
	handler http.Handler
}

func newReachDB(t *testing.T) *reachDB {
	t.Helper()
	return newReachDBIn(t, false)
}

// newReachDBIn is newReachDB on a server with demo mode on or off.
func newReachDBIn(t *testing.T, demo bool) *reachDB {
	t.Helper()
	return newReachDBWith(t, fakeSettings{demo: demo})
}

// newReachDBWith is newReachDB reading demo mode from settings.
func newReachDBWith(t *testing.T, settings apimw.DemoSettingsReader) *reachDB {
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
	d := &reachDB{pool: pool, suffix: strconv.FormatInt(time.Now().UnixNano(), 10), users: map[int]*models.User{}, claims: map[string]*auth.Claims{}, keys: map[string]*models.APIKey{}}
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		_, _ = pool.Exec(ctx, `DELETE FROM auth_sessions WHERE user_id IN (SELECT id FROM users WHERE username LIKE $1)`, "reach-"+d.suffix+"%")
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE username LIKE $1`, "reach-"+d.suffix+"%")
	})
	users, sessions := auth.NewUserRepository(pool), auth.NewSessionRepository(pool)
	jwt := auth.NewJWTService("synthetic-session-reach-secret", time.Minute, time.Hour)
	svc := auth.NewService(auth.NewLocalProvider(users, sessions), jwt, sessions, users, nil, nil, nil)
	deps := parityDeps(false)
	deps.DemoSettings = settings
	deps.Auth = apimw.NewAuthMiddleware(fakeTokens{d.claims}, sessions, fakeAPIKeys{d.keys}, fakeUsers{d.users})
	deps.Sessions = handlers.NewAuthHandler(svc, jwt, nil)
	d.deps = deps
	d.handler = newTestHandler(t, deps)
	return d
}

func (d *reachDB) account(t *testing.T) int {
	t.Helper()
	return d.accountWithRole(t, models.RoleUser)
}

func (d *reachDB) accountWithRole(t *testing.T, role string) int {
	t.Helper()
	name := fmt.Sprintf("reach-%s-%d", d.suffix, len(d.users))
	var id int
	if err := d.pool.QueryRow(t.Context(), `INSERT INTO users (username, email, password_hash, role, enabled)
		VALUES ($1, $2, 'synthetic-hash', $3, true) RETURNING id`, name, name+"@example.test", role).Scan(&id); err != nil {
		t.Fatal(err)
	}
	d.users[id] = &models.User{ID: id, Role: role, Enabled: true}
	return id
}

// reachSession is one stored session; via is nil for a session stored
// without a value, as before the column existed, and opened is empty for one
// with no record of how it was opened, as a server of the previous release
// stores it. keyVia, when set, stores a device key enrolled that way and
// records the session as opened by it.
type reachSession struct {
	id, platform string
	opened       string
	via          *bool
	keyVia       string
	createdAt    time.Time
}

// store inserts the session with every member LoginSession shows set, and
// returns a bearer token that authenticates as it.
func (d *reachDB) store(t *testing.T, userID int, s reachSession) string {
	t.Helper()
	if s.id == "" {
		s.id = uuid.NewString()
	}
	if s.createdAt.IsZero() {
		s.createdAt = time.Now().Add(-time.Hour)
	}
	if _, err := d.pool.Exec(t.Context(), `INSERT INTO auth_sessions
		(id, user_id, device_name, ip_address, device_id, device_platform, via_device_sign_in, created_at, expires_at, last_seen_at, opened_via)
		VALUES ($1, $2, 'Device '||$1, '192.0.2.10', 'device-'||$1, NULLIF($3, ''), $4, $5, NOW() + INTERVAL '1 day', NOW(), NULLIF($6, ''))`,
		s.id, userID, s.platform, s.via, s.createdAt, s.opened); err != nil {
		t.Fatal(err)
	}
	if s.keyVia != "" {
		d.storeDeviceKey(t, userID, s.id, s.keyVia)
	}
	token := "reach-token-" + s.id
	d.claims[token] = &auth.Claims{UserID: userID, Role: d.users[userID].Role, SessionID: s.id, TokenType: auth.TokenTypeAccess}
	return token
}

// storeDeviceKey stores an active device key enrolled through enrolledVia
// and records it as the key that opened sessionID.
func (d *reachDB) storeDeviceKey(t *testing.T, userID int, sessionID, enrolledVia string) {
	t.Helper()
	publicKey := make([]byte, 32)
	if _, err := rand.Read(publicKey); err != nil {
		t.Fatal(err)
	}
	keyID, kind := uuid.NewString(), "device"
	if enrolledVia == models.AppKeyEnrolledGrant {
		kind = "app"
	}
	if _, err := d.pool.Exec(t.Context(), `INSERT INTO auth_device_keys (id, user_id, public_key, key_id, kind, name, enrolled_via)
		VALUES ($1::uuid, $2, $3, $6, $4, $7, $5)`, keyID, userID, publicKey, kind, enrolledVia, "key-"+keyID, "Key "+keyID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.pool.Exec(t.Context(), `UPDATE auth_sessions SET device_key_id = $2 WHERE id = $1`, sessionID, keyID); err != nil {
		t.Fatal(err)
	}
}

func (d *reachDB) live(t *testing.T, id string) bool {
	t.Helper()
	var live bool
	if err := d.pool.QueryRow(t.Context(), `SELECT revoked_at IS NULL FROM auth_sessions WHERE id = $1`, id).Scan(&live); err != nil {
		t.Fatal(err)
	}
	return live
}

// reachPage is a listSessions page with every member kept as raw JSON, so
// an absent member is told from an empty one.
type reachPage struct {
	Items          []map[string]json.RawMessage `json:"items"`
	CurrentSession map[string]json.RawMessage   `json:"current_session"`
	Page           struct {
		NextCursor string `json:"next_cursor"`
		HasMore    bool   `json:"has_more"`
	} `json:"page"`
}

func (d *reachDB) list(t *testing.T, token, query string) reachPage {
	t.Helper()
	rec := do(t, d.handler, http.MethodGet, Prefix+"/auth/sessions"+query, "", bearer(token))
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d %s", rec.Code, rec.Body.String())
	}
	var page reachPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	return page
}

func itemByID(t *testing.T, page reachPage, id string) map[string]json.RawMessage {
	t.Helper()
	for _, item := range page.Items {
		if string(item["id"]) == `"`+id+`"` {
			return item
		}
	}
	t.Fatalf("session %s not listed", id)
	return nil
}

// requireCompleteItem checks an item shows its stored session in full.
func requireCompleteItem(t *testing.T, label string, item map[string]json.RawMessage, id string, current bool) {
	t.Helper()
	want := map[string]string{"device_name": `"Device ` + id + `"`, "ip_address": `"192.0.2.10"`, "device_id": `"device-` + id + `"`, "current": strconv.FormatBool(current)}
	for member, value := range want {
		if string(item[member]) != value {
			t.Fatalf("%s %s = %s, want %s", label, member, item[member], value)
		}
	}
	if string(item["last_seen_at"]) == "null" || len(item["created_at"]) == 0 || len(item["expires_at"]) == 0 {
		t.Fatalf("%s is not complete: %v", label, item)
	}
}

// TestSessionReachRuleDB is the rule's table, through both routes: for each
// kind of caller session, what another session's item shows and whether
// ending another session is allowed. Regression: a session a device signed
// in with by code, or one another app's grant-enrolled key opened, read every
// session of the account and could end any; so did a demo session once demo
// mode was off (the server here is not a demo), whether demo sign-in opened
// it or a device collected it after a demo session approved the device. The
// rows without a value pin each TV spelling the apps send (tvOS, android-tv,
// roku), each in another case, against one platform that isn't a TV's and
// none.
func TestSessionReachRuleDB(t *testing.T) {
	d := newReachDB(t)
	yes, no := true, false
	for _, tc := range []struct {
		label    string
		opened   string
		via      *bool
		platform string
		keyVia   string
		limited  bool
	}{
		// A recorded opened_via decides, with or without the flag.
		{"recorded device sign-in, phone", models.SessionOpenedDeviceLogin, &yes, "iOS", "", true},
		{"recorded password sign-in, TV", models.SessionOpenedPassword, &no, "tvOS", "", false},
		// A demo session stores the flag false, also when a device collected it.
		{"demo sign-in", models.SessionOpenedDemo, &no, "web", "", true},
		// The flag alone, as a server of the previous release writes it.
		{"device sign-in, TV", "", &yes, "tvOS", "", true},
		{"password sign-in, TV", "", &no, "tvOS", "", false},
		// Neither: a session older than both columns.
		{"before the column, tvOS", "", nil, "TVOS", "", true},
		{"before the column, phone", "", nil, "iOS", "", false},
		// A device key decides first: another app's key is limited, the
		// person's own is not.
		{"another app's key", models.SessionOpenedAppKey, &no, "iOS", models.AppKeyEnrolledGrant, true},
		{"the person's own key", models.SessionOpenedAppKey, &no, "iOS", models.AppKeyEnrolledSession, false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			account := d.account(t)
			caller := reachSession{id: uuid.NewString(), opened: tc.opened, via: tc.via, platform: tc.platform, keyVia: tc.keyVia, createdAt: time.Now().Add(-2 * time.Hour)}
			token := d.store(t, account, caller)
			other := uuid.NewString()
			d.store(t, account, reachSession{id: other, platform: "web"})

			page := d.list(t, token, "")
			if len(page.Items) != 2 {
				t.Fatalf("items = %d, want both sessions", len(page.Items))
			}
			requireCompleteItem(t, "own item", itemByID(t, page, caller.id), caller.id, true)
			requireCompleteItem(t, "current_session", page.CurrentSession, caller.id, true)
			item := itemByID(t, page, other)
			if tc.limited {
				requireRedactedItem(t, item, other, page.CurrentSession)
			} else {
				requireCompleteItem(t, "other item", item, other, false)
			}

			rec := do(t, d.handler, http.MethodDelete, Prefix+"/auth/sessions/"+other, "", bearer(token))
			if tc.limited {
				p := requireProblem(t, rec, TypePermissionDenied)
				if !strings.Contains(p.Detail, "can end only its own session") {
					t.Fatalf("detail = %q", p.Detail)
				}
				if !d.live(t, other) {
					t.Fatal("a refused delete ended the other session")
				}
			} else if rec.Code != http.StatusNoContent || d.live(t, other) {
				t.Fatalf("ordinary delete = %d %s", rec.Code, rec.Body.String())
			}
			// The capability a client reads before offering the action agrees.
			if d.mayRevokeOthers(t, token) == tc.limited {
				t.Fatalf("revoke_other_sessions = %v for a session limited to itself: %v", !tc.limited, tc.limited)
			}
		})
	}
}

// requireRedactedItem checks every member of another session's item as a
// session limited to itself sees it, and that the item has no member the
// redaction did not decide.
func requireRedactedItem(t *testing.T, item map[string]json.RawMessage, id string, own map[string]json.RawMessage) {
	t.Helper()
	want := map[string]string{
		"id":           `"` + id + `"`,
		"device_name":  `""`,
		"ip_address":   `""`,
		"last_seen_at": "null",
		"current":      "false",
		// Null like every session no app key opened, so it says nothing.
		"device_key_id": "null",
		"created_at":    string(own["created_at"]),
		"expires_at":    string(own["expires_at"]),
	}
	for member, value := range item {
		if want[member] != string(value) {
			t.Fatalf("redacted item %s = %s, want %q (device_id and device_platform are absent)", member, value, want[member])
		}
	}
	if len(item) != len(want) {
		t.Fatalf("redacted item members = %v, want exactly %v", item, want)
	}
}

// mayRevokeOthers reads revoke_other_sessions from the login-session
// capability as the token's caller.
func (d *reachDB) mayRevokeOthers(t *testing.T, token string) bool {
	t.Helper()
	rec := do(t, d.handler, http.MethodGet, Prefix+"/auth/sessions/capabilities", "", bearer(token))
	var capability struct {
		RevokeOtherSessions *bool `json:"revoke_other_sessions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &capability); err != nil || rec.Code != http.StatusOK || capability.RevokeOtherSessions == nil {
		t.Fatalf("capability = %d %s", rec.Code, rec.Body.String())
	}
	return *capability.RevokeOtherSessions
}

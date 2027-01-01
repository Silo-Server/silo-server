package backup

import (
	"errors"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

// TestRestoredRequestPermissionsDB: an account, a profile, or an account an
// invitation would create counts as wider when the restored data lets it use
// more of a request system than the live server does, and not when it lets it
// use the same or less.
func TestRestoredRequestPermissionsDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	exec := func(db pgx.Tx, sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	name := uuid.NewString()
	var group int64
	if err := tx.QueryRow(ctx, `INSERT INTO access_groups (name) VALUES ($1) RETURNING id`, name).Scan(&group); err != nil {
		t.Fatal(err)
	}
	account := func(role string, group *int64) int {
		t.Helper()
		id, login := 0, role+"-"+name
		if err := tx.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role, access_group_id)
			VALUES ($1, $2, 'x', $3, $4) RETURNING id`, login, login+"@example.test", role, group).Scan(&id); err != nil {
			t.Fatal(err)
		}
		exec(tx, `INSERT INTO user_profiles (user_id, id, name, is_primary) VALUES ($1, $2, 'Main', true)`, id, login)
		return id
	}
	user, admin := account(models.RoleUser, &group), account(models.RoleAdmin, nil)
	say := func(group, user, profile any, permission, level string, requests, days any) func(pgx.Tx) {
		return func(db pgx.Tx) {
			t.Helper()
			setRequestPermission(t, db, group, user, profile, permission, level, requests, days)
		}
	}
	profile := models.RoleUser + "-" + name
	exec(tx, `DELETE FROM request_permission_scopes WHERE group_id IS NULL AND user_id IS NULL`)
	say(group, nil, nil, "request.4k", "approval", 5, 7)(tx)
	say(nil, user, nil, "dub", "allowed", 5, 7)(tx)
	say(nil, user, profile, "dub", "approval", 2, 7)(tx)
	say(nil, admin, nil, "request.4k", "off", nil, nil)(tx)

	accounts, err := readAuthority(ctx, tx, []int{user, admin})
	if err != nil {
		t.Fatal(err)
	}
	invited := inviteeGrant{role: models.RoleUser, groupID: &group}
	invitee, err := inviteePolicy(ctx, tx, invited)
	if err != nil {
		t.Fatal(err)
	}
	of := func(id int) func(pgx.Tx) (bool, error) {
		return func(restored pgx.Tx) (bool, error) {
			found, err := readAuthority(ctx, restored, []int{id})
			return found[id].widerThan(accounts[id]), err
		}
	}
	created := func(restored pgx.Tx) (bool, error) {
		policy, err := inviteePolicy(ctx, restored, invited)
		return policy.widerThan(invitee), err
	}
	dropped := func(db pgx.Tx) { exec(db, `DROP TABLE request_permission_settings`) }
	for _, tc := range []struct {
		name    string
		change  func(pgx.Tx)
		compare func(pgx.Tx) (bool, error)
		want    bool
	}{
		{"nothing changed", func(pgx.Tx) {}, of(user), false},
		{"nothing changed for an administrator", func(pgx.Tx) {}, of(admin), false},
		{"nothing changed for an invitation", func(pgx.Tx) {}, created, false},
		{"the server allows approving", say(nil, nil, nil, "request.approve", "allowed", nil, nil), of(user), true},
		{"the group needs no approval", say(group, nil, nil, "request.4k", "allowed", 5, 7), of(user), true},
		{"and for whoever is invited to it", say(group, nil, nil, "request.4k", "allowed", 5, 7), created, true},
		{"the account may ask for more", say(nil, user, nil, "dub", "allowed", 6, 7), of(user), true},
		{"the account may ask more often", say(nil, user, nil, "dub", "allowed", 5, 6), of(user), true},
		{"the account may ask for less", say(nil, user, nil, "dub", "approval", 4, 8), of(user), false},
		{"the profile needs no approval", say(nil, user, profile, "dub", "inherit", 2, 7), of(user), true},
		{"the profile may ask for more", say(nil, user, profile, "dub", "approval", 3, 7), of(user), true},
		{"the profile may not ask", say(nil, user, profile, "dub", "off", 2, 7), of(user), false},
		{"an administrator's own limit is gone", say(nil, admin, nil, "request.4k", "inherit", nil, nil), of(admin), true},
		{"a backup from before the settings lifts a profile's", dropped, of(user), true},
		{"and an administrator's", dropped, of(admin), true},
		{"and gives an invited account nothing", dropped, created, false},
	} {
		if got := widerAfter(t, tx, tc.change, tc.compare); got != tc.want {
			t.Errorf("%s: wider = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// setRequestPermission stores one movie setting for the server, a group, an
// account or a profile.
func setRequestPermission(t *testing.T, db pgx.Tx, group, user, profile any, permission, level string, requests, days any) {
	t.Helper()
	if _, err := db.Exec(t.Context(), `INSERT INTO request_permission_scopes (group_id, user_id, profile_id) VALUES ($1, $2, $3)
		ON CONFLICT ON CONSTRAINT request_permission_scopes_key DO NOTHING`, group, user, profile); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(t.Context(), `INSERT INTO request_permission_settings (scope_id, plugin_id, permission, media_type, level, limit_mode, max_requests, window_days)
		SELECT id, CASE WHEN $4::text LIKE 'request.%' THEN '' ELSE 'test.plugin' END, $4::text, 'movie', $5,
			CASE WHEN $6::int IS NULL THEN 'inherit' ELSE 'custom' END, $6::int, $7::int
		FROM request_permission_scopes WHERE group_id IS NOT DISTINCT FROM $1 AND user_id IS NOT DISTINCT FROM $2 AND profile_id IS NOT DISTINCT FROM $3
		ON CONFLICT (scope_id, plugin_id, permission, media_type) DO UPDATE SET level = EXCLUDED.level, limit_mode = EXCLUDED.limit_mode,
			max_requests = EXCLUDED.max_requests, window_days = EXCLUDED.window_days`, group, user, profile, permission, level, requests, days); err != nil {
		t.Fatal(err)
	}
}

// widerAfter applies a change, as if the backup had it, compares, and undoes
// the change.
func widerAfter(t *testing.T, tx pgx.Tx, change func(pgx.Tx), compare func(pgx.Tx) (bool, error)) bool {
	t.Helper()
	undo := errors.New("undo")
	var result bool
	if err := pgx.BeginFunc(t.Context(), tx, func(restored pgx.Tx) error {
		change(restored)
		var err error
		if result, err = compare(restored); err != nil {
			return err
		}
		return undo
	}); !errors.Is(err, undo) {
		t.Fatal(err)
	}
	return result
}

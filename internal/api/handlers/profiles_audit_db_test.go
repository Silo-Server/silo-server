package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/auditmutation/audittest"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

type profileAuditDB struct {
	t       *testing.T
	pool    *pgxpool.Pool
	h       *ProfileHandler
	account int
}

func (d profileAuditDB) request(method, pattern, path string) context.Context {
	ctx, _ := audittest.Context(d.t, d.pool, audittest.Request{Method: method, Pattern: pattern, Path: path, UserID: &d.account, OptIn: true})
	return ctx
}

func (d profileAuditDB) create(active string, req ProfileCreateRequest) ProfileView {
	d.t.Helper()
	view, err := d.h.CreateProfile(d.request(http.MethodPost, "/api/v2/profiles", "/api/v2/profiles"), ProfileCreateCommand{
		UserID: d.account, ActiveProfileID: active, Request: req, VerifyProfile: func(*userstore.Profile) error { return nil }})
	if err != nil {
		d.t.Fatal(err)
	}
	return view
}

func (d profileAuditDB) pinHash(id string) string {
	d.t.Helper()
	var hash string
	if err := d.pool.QueryRow(d.t.Context(), `SELECT pin_hash FROM user_profiles WHERE id = $1`, id).Scan(&hash); err != nil {
		d.t.Fatal(err)
	}
	return hash
}

// newProfileAuditDB connects to the test database and creates a throwaway
// account, or skips when no database is configured.
func newProfileAuditDB(t *testing.T) profileAuditDB {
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
	name := fmt.Sprintf("profile-audit-%d", time.Now().UnixNano())
	d := profileAuditDB{t: t, pool: pool, h: NewProfileHandler(pgstore.NewPostgresProvider(pool))}
	if err := pool.QueryRow(t.Context(), `INSERT INTO users(username, email, password_hash, role, enabled) VALUES ($1, $2, 'x', 'user', true) RETURNING id`,
		name, name+"@example.invalid").Scan(&d.account); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, d.account) })
	return d
}

// TestProfileAuditDB drives the shared profile service as v2 createProfile,
// updateProfile and deleteProfile do, against a migrated database: each
// access change records one domain row with the PIN as a set/not-set marker,
// and preference-only and refused writes record none.
func TestProfileAuditDB(t *testing.T) {
	d := newProfileAuditDB(t)
	pool := d.pool

	parent := d.create("", ProfileCreateRequest{Name: "Parent"})
	row := audittest.One(t, pool, auditmutation.ActionProfileCreated, auditmutation.TargetProfile, parent.ID)
	if *row.UserID != d.account || row.StatusCode != http.StatusCreated || audittest.Value(row.Change(t, "is_primary").After) != "true" ||
		audittest.Value(row.Change(t, "pin").After) != "false" || audittest.Value(row.Change(t, "name").After) != `"Parent"` {
		t.Fatalf("primary profile row: %s", row.Raw)
	}

	// The PINs are words, not digits: a digit PIN turns up by chance in the
	// row's ids and timestamps, and AssertNoSecrets would report it.
	const pin = "kestrel-pin"
	child := d.create(parent.ID, ProfileCreateRequest{Name: "Kid", IsChild: true, PIN: pin, MaxContentRating: "PG"})
	if !child.HasPIN {
		t.Fatal("created profile lost its PIN")
	}
	createdChild := audittest.One(t, pool, auditmutation.ActionProfileCreated, auditmutation.TargetProfile, child.ID)
	createdChild.AssertNoSecrets(t, pin, d.pinHash(child.ID))
	if audittest.Value(createdChild.Change(t, "pin").After) != "true" || audittest.Value(createdChild.Change(t, "is_child").After) != "true" ||
		audittest.Value(createdChild.Change(t, "max_content_rating").After) != `"PG"` {
		t.Fatalf("child profile row: %s", createdChild.Raw)
	}

	checkProfileUpdateAudit(t, d, parent.ID, child.ID, pin)

	err := d.h.DeleteProfile(d.request(http.MethodDelete, "/api/v2/profiles/{id}", "/api/v2/profiles/"+child.ID),
		ProfileDeleteCommand{UserID: d.account, ProfileID: child.ID, ActiveProfileID: parent.ID, VerifyProfile: func(*userstore.Profile) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	deleted := audittest.One(t, pool, auditmutation.ActionProfileDeleted, auditmutation.TargetProfile, child.ID)
	if audittest.Value(deleted.Change(t, "name").Before) != `"Kiddo"` || deleted.Change(t, "name").After != nil || deleted.StatusCode != http.StatusNoContent {
		t.Fatalf("delete row: %s", deleted.Raw)
	}
}

// checkProfileUpdateAudit changes the child profile's PIN, then clears it and
// renames the profile, after a preference-only and a refused update.
func checkProfileUpdateAudit(t *testing.T, d profileAuditDB, parentID, childID, pin string) {
	t.Helper()
	update := func(req ProfileUpdateRequest) error {
		_, err := d.h.UpdateProfile(d.request(http.MethodPatch, "/api/v2/profiles/{id}", "/api/v2/profiles/"+childID), ProfileUpdateCommand{
			UserID: d.account, ProfileID: childID, ActiveProfileID: parentID, Request: req, VerifyProfile: func(*userstore.Profile) error { return nil }})
		return err
	}
	updates := func() []audittest.Row {
		return audittest.Rows(t, d.pool, auditmutation.ActionProfileUpdated, auditmutation.TargetProfile, childID)
	}
	// A playback preference is not an access change; a taken name is refused.
	if err := update(ProfileUpdateRequest{Language: new("de")}); err != nil {
		t.Fatal(err)
	}
	var apiErr *APIError
	if err := update(ProfileUpdateRequest{Name: new("Parent")}); !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict {
		t.Fatalf("name conflict: %v", err)
	}
	if rows := updates(); len(rows) != 0 {
		t.Fatalf("no-op or refused update recorded: %+v", rows)
	}

	const nextPIN = "quokka-pin"
	if err := update(ProfileUpdateRequest{PIN: new(nextPIN)}); err != nil {
		t.Fatal(err)
	}
	changed := updates()
	if len(changed) != 1 || len(changed[0].Changes) != 1 || audittest.Value(changed[0].Change(t, "pin").Before) != "true" ||
		audittest.Value(changed[0].Change(t, "pin").After) != "true" || changed[0].StatusCode != http.StatusOK {
		t.Fatalf("PIN change: %+v", changed)
	}
	changed[0].AssertNoSecrets(t, pin, nextPIN, d.pinHash(childID))

	// Blocking the profile from requests alone is an access change.
	if err := update(ProfileUpdateRequest{RequestsBlocked: new(true)}); err != nil {
		t.Fatal(err)
	}
	blocked := updates()
	if len(blocked) != 2 || len(blocked[1].Changes) != 1 || audittest.Value(blocked[1].Change(t, "requests_blocked").Before) != "false" ||
		audittest.Value(blocked[1].Change(t, "requests_blocked").After) != "true" {
		t.Fatalf("requests block: %+v", blocked)
	}

	if err := update(ProfileUpdateRequest{PIN: new(""), Name: new("Kiddo"), IsChild: new(false)}); err != nil {
		t.Fatal(err)
	}
	cleared := updates()
	if len(cleared) != 3 || audittest.Value(cleared[2].Change(t, "pin").After) != "false" ||
		audittest.Value(cleared[2].Change(t, "name").Before) != `"Kid"` || audittest.Value(cleared[2].Change(t, "is_child").After) != "false" {
		t.Fatalf("clear PIN and rename: %+v", cleared)
	}
}

// TestProfileWritesQueueBehindAccountLockDB holds the account lock that
// deleting the account takes before its delete cascades into the account's
// profiles, and checks that an audited profile create, update or delete waits
// for it instead of locking a profile first (the edited one, or the acting
// parent the PIN revision check locks) and deadlocking on its audit row's
// account key.
func TestProfileWritesQueueBehindAccountLockDB(t *testing.T) {
	d := newProfileAuditDB(t)
	parent := d.create("", ProfileCreateRequest{Name: "Parent"})
	child := d.create(parent.ID, ProfileCreateRequest{Name: "Kid"})
	path := "/api/v2/profiles/" + child.ID
	writes := map[string]func() error{
		"create": func() error {
			_, err := d.h.CreateProfile(d.request(http.MethodPost, "/api/v2/profiles", "/api/v2/profiles"), ProfileCreateCommand{
				UserID: d.account, ActiveProfileID: parent.ID, Request: ProfileCreateRequest{Name: "Sibling"},
				VerifyProfile: func(*userstore.Profile) error { return nil }})
			return err
		},
		"update": func() error {
			_, err := d.h.UpdateProfile(d.request(http.MethodPatch, "/api/v2/profiles/{id}", path), ProfileUpdateCommand{
				UserID: d.account, ProfileID: child.ID, ActiveProfileID: parent.ID, Request: ProfileUpdateRequest{Name: new("Kiddo")},
				VerifyProfile: func(*userstore.Profile) error { return nil }})
			return err
		},
		"delete": func() error {
			return d.h.DeleteProfile(d.request(http.MethodDelete, "/api/v2/profiles/{id}", path), ProfileDeleteCommand{
				UserID: d.account, ProfileID: child.ID, ActiveProfileID: parent.ID, VerifyProfile: func(*userstore.Profile) error { return nil }})
		},
	}
	for _, name := range []string{"create", "update", "delete"} {
		t.Run(name, func(t *testing.T) {
			accountDelete, err := d.pool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = accountDelete.Rollback(context.WithoutCancel(t.Context())) }()
			var holder int
			if err := accountDelete.QueryRow(t.Context(), `SELECT pg_backend_pid() FROM users WHERE id = $1 FOR UPDATE`, d.account).Scan(&holder); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- writes[name]() }()
			deadline := time.NewTimer(5 * time.Second)
			defer deadline.Stop()
			tick := time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
			for waiting := false; !waiting; {
				if err := d.pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, holder).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				select {
				case err := <-done:
					t.Fatalf("profile %s finished while the account was locked: %v", name, err)
				case <-deadline.C:
					t.Fatalf("profile %s never waited for the account", name)
				case <-tick.C:
				}
			}
			// The account delete's cascade reaches every profile row next,
			// including the acting parent's that the PIN revision check locks.
			if _, err := accountDelete.Exec(t.Context(), `DELETE FROM user_profiles WHERE user_id = $1`, d.account); err != nil {
				t.Fatalf("account delete behind a profile %s: %v", name, err)
			}
			if err := accountDelete.Rollback(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatalf("profile %s behind an account delete: %v", name, err)
			}
		})
	}
}

// TestAdminProfileWritesQueueBehindOwnershipTransferDB runs profile writes on
// an account as an administrator whose id is higher than the account's, the
// way the admin profile routes do, while another transaction holds the
// account the way an ownership transfer between the two locks it first. Each
// write must wait for the account before locking the administrator's, or the
// two deadlock when the transfer locks the administrator next.
func TestAdminProfileWritesQueueBehindOwnershipTransferDB(t *testing.T) {
	d := newProfileAuditDB(t)
	parent := d.create("", ProfileCreateRequest{Name: "Parent"})
	child := d.create(parent.ID, ProfileCreateRequest{Name: "Kid"})
	admin := insertAccount(t, d.pool, "admin")
	// The audit rows name the administrator, not the account they change.
	asAdmin := func(method, pattern, path string) context.Context {
		ctx, _ := audittest.Context(t, d.pool, audittest.Request{Method: method, Pattern: pattern, Path: path, UserID: &admin})
		return ctx
	}
	profiles := fmt.Sprintf("/api/v2/admin/users/%d/profiles", d.account)
	writes := map[string]func() error{
		"create": func() error {
			_, err := d.h.CreateProfile(asAdmin(http.MethodPost, "/api/v2/admin/users/{id}/profiles", profiles), ProfileCreateCommand{
				UserID: d.account, ActiveProfileID: parent.ID, Request: ProfileCreateRequest{Name: "Sibling"},
				VerifyProfile: func(*userstore.Profile) error { return nil }})
			return err
		},
		// A child flag change advances the account's access policy revision.
		"update": func() error {
			_, err := d.h.UpdateProfile(asAdmin(http.MethodPatch, "/api/v2/admin/users/{id}/profiles/{profile_id}", profiles+"/"+child.ID), ProfileUpdateCommand{
				UserID: d.account, ProfileID: child.ID, ActiveProfileID: parent.ID, Request: ProfileUpdateRequest{IsChild: new(true)},
				VerifyProfile: func(*userstore.Profile) error { return nil }})
			return err
		},
	}
	for _, name := range []string{"create", "update"} {
		t.Run(name, func(t *testing.T) {
			transfer, err := d.pool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = transfer.Rollback(context.WithoutCancel(t.Context())) }()
			var holder int
			if err := transfer.QueryRow(t.Context(), `SELECT pg_backend_pid() FROM users WHERE id = $1 FOR UPDATE`, d.account).Scan(&holder); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- writes[name]() }()
			waitBlockedBy(t, d.pool, holder, done, "profile "+name)
			// The transfer locks the administrator's account next.
			if _, err := transfer.Exec(t.Context(), `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, admin); err != nil {
				t.Fatalf("ownership transfer behind a profile %s: %v", name, err)
			}
			if err := transfer.Rollback(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatalf("profile %s behind an ownership transfer: %v", name, err)
			}
		})
	}
}

// TestAdminProfileLibraryWriteLetsLibraryPruneThroughDB allows a library on a
// profile as an administrator while another transaction holds that library
// and then prunes it from the account's library list, the order deleting a
// library takes them in. The profile write must not hold the account in a
// mode that blocks the prune while it waits for the library. The delete's
// cascade into existing allowlist rows is a separate order, tracked in #5884.
func TestAdminProfileLibraryWriteLetsLibraryPruneThroughDB(t *testing.T) {
	d := newProfileAuditDB(t)
	parent := d.create("", ProfileCreateRequest{Name: "Parent"})
	child := d.create(parent.ID, ProfileCreateRequest{Name: "Kid"})
	admin := insertAccount(t, d.pool, "admin")
	var library int
	if err := d.pool.QueryRow(t.Context(), `INSERT INTO media_folders(type, name, enabled) VALUES ('movies', $1, true) RETURNING id`,
		fmt.Sprintf("profile-audit-%d", time.Now().UnixNano())).Scan(&library); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, library) })
	if _, err := d.pool.Exec(t.Context(), `UPDATE users SET library_ids = ARRAY[$1::int] WHERE id = $2`, library, d.account); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/api/v2/admin/users/%d/profiles/%s", d.account, child.ID)
	ctx, _ := audittest.Context(t, d.pool, audittest.Request{Method: http.MethodPatch,
		Pattern: "/api/v2/admin/users/{id}/profiles/{profile_id}", Path: path, UserID: &admin})

	libraryPrune, err := d.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = libraryPrune.Rollback(context.WithoutCancel(t.Context())) }()
	var holder int
	if err := libraryPrune.QueryRow(t.Context(), `SELECT pg_backend_pid() FROM media_folders WHERE id = $1 FOR UPDATE`, library).Scan(&holder); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := d.h.UpdateProfile(ctx, ProfileUpdateCommand{UserID: d.account, ProfileID: child.ID, ActiveProfileID: parent.ID,
			Request:       ProfileUpdateRequest{LibraryRestrictionsEnabled: new(true), AllowedLibraryIDs: &[]int{library}},
			VerifyProfile: func(*userstore.Profile) error { return nil }})
		done <- err
	}()
	waitBlockedBy(t, d.pool, holder, done, "profile library write")
	// The delete prunes the library from the account's list next.
	if _, err := libraryPrune.Exec(t.Context(), `UPDATE users SET library_ids = '{}' WHERE id = $1`, d.account); err != nil {
		t.Fatalf("library prune behind a profile library write: %v", err)
	}
	if err := libraryPrune.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("profile library write behind a library prune: %v", err)
	}
}

// insertAccount adds an enabled account with role, created after the test's
// own account so its id sorts higher.
func insertAccount(t *testing.T, pool *pgxpool.Pool, role string) int {
	t.Helper()
	var id int
	name := fmt.Sprintf("profile-audit-%s-%d", role, time.Now().UnixNano())
	if err := pool.QueryRow(t.Context(), `INSERT INTO users(username, email, password_hash, role, enabled) VALUES ($1, $2, 'x', $3, true) RETURNING id`,
		name, name+"@example.invalid", role).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, id) })
	return id
}

// waitBlockedBy returns once a backend waits on holder's locks, and fails if
// the write finishes first or never waits.
func waitBlockedBy(t *testing.T, pool *pgxpool.Pool, holder int, done <-chan error, write string) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for waiting := false; !waiting; {
		// Bounded, so a pool with no free connection fails here instead of
		// hanging until the test binary times out.
		query, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		err := pool.QueryRow(query, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, holder).Scan(&waiting)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			t.Fatalf("%s finished while the lock was held: %v", write, err)
		case <-deadline.C:
			t.Fatalf("%s never waited for the lock", write)
		case <-tick.C:
		}
	}
}

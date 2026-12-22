package audiobooks

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
)

// adminTestAccount creates an account with role, cleaned up after the test.
func adminTestAccount(t *testing.T, pool *pgxpool.Pool, users *auth.UserRepository, role, email string) *models.User {
	t.Helper()
	name := "absadmin-" + uuid.NewString()[:12]
	if email == "" {
		email = name + "@example.test"
	}
	user, err := users.Create(t.Context(), models.CreateUserInput{Username: name, Email: email, Password: absTestPassword, Role: role})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, user.ID) })
	return user
}

// TestABSAccountAdminStoreDB: accounts report their primary profile and hide a
// placeholder email; the session listing filters, sorts and pages every
// account's sessions with listening; open sessions leave out closed,
// reported and stale ones; deleting removes only session records.
func TestABSAccountAdminStoreDB(t *testing.T) {
	pool, users, member := absTestAccount(t)
	ctx := t.Context()
	store := &ABSAccountAdminStore{Pool: pool}

	placeholder := adminTestAccount(t, pool, users, models.RoleUser, "abs-"+uuid.NewString()[:8]+"@audiobookshelf.invalid")
	if got, err := store.GetAccount(ctx, strconv.Itoa(placeholder.ID)); err != nil || got.Email != "" || got.Username != placeholder.Username || got.Admin {
		t.Fatalf("placeholder account = %+v, %v; want no email", got, err)
	}
	parent := uuid.NewString()
	for i, p := range []struct {
		id      string
		primary bool
	}{{uuid.NewString(), false}, {parent, true}} {
		if _, err := pool.Exec(ctx, `INSERT INTO user_profiles (id, user_id, name, is_primary, created_at) VALUES ($1, $2, $3, $4, $5)`,
			p.id, member.ID, p.id[:8], p.primary, time.Now().Add(time.Duration(i-2)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := store.GetAccount(ctx, strconv.Itoa(member.ID)); err != nil || got.PrimaryProfileID != parent {
		t.Fatalf("member = %+v, %v; want the primary profile %s", got, err, parent)
	}
	if _, err := store.GetAccount(ctx, "0"); !errors.Is(err, abs.ErrNotFound) {
		t.Fatalf("unknown account: err %v", err)
	}

	checkAdminSessions(t, store, pool, member, parent, placeholder.ID)
}

// checkAdminSessions drives the session listings over member's sessions on
// its primary profile; other has none.
func checkAdminSessions(t *testing.T, store *ABSAccountAdminStore, pool *pgxpool.Pool, member *models.User, parent string, other int) {
	t.Helper()
	ctx := t.Context()
	book := "absadmin-" + uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO media_items(content_id,type,title) VALUES($1,'audiobook','Admin Book')`, book); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id=$1`, book) })
	now := time.Now()
	insert := func(listened int, lastSync time.Time, closed bool, client string) string {
		id := uuid.NewString()
		var closedAt *time.Time
		if closed {
			closedAt = &lastSync
		}
		var clientID *string
		if client != "" {
			clientID = &client
		}
		if _, err := pool.Exec(ctx, `INSERT INTO abs_playback_sessions
			(id, user_id, profile_id, content_id, started_at, last_sync_at, closed_at, time_listening_seconds, client_session_id)
			VALUES ($1, $2, $3, $4, $5, $5, $6, $7, $8)`, id, member.ID, parent, book, lastSync, closedAt, listened, clientID); err != nil {
			t.Fatal(err)
		}
		return id
	}
	short := insert(10, now.Add(-time.Hour), true, "")
	long := insert(50, now.Add(-2*time.Hour), true, "")
	open := insert(5, now.Add(-time.Minute), false, "")
	insert(0, now, false, "")                         // no listening yet
	insert(7, now, false, "client-"+uuid.NewString()) // a reported play
	insert(9, now.Add(-48*time.Hour), false, "")      // stale

	page, total, err := store.ListSessions(ctx, abs.AdminSessionQuery{UserID: strconv.Itoa(member.ID), Sort: "timeListening", Desc: true, Limit: 2})
	if err != nil || total != 5 || len(page) != 2 || page[0].ID != long || page[1].ID != short || page[0].Username != member.Username {
		t.Fatalf("sessions = %+v (total %d), %v; want 5 with listening, longest first, with the username", page, total, err)
	}
	if other, total, err := store.ListSessions(ctx, abs.AdminSessionQuery{UserID: strconv.Itoa(other)}); err != nil || total != 0 || len(other) != 0 {
		t.Fatalf("another account's sessions = %+v (total %d), %v", other, total, err)
	}
	opened, err := store.ListOpenSessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var mine []string
	for _, s := range opened {
		if s.UserID == strconv.Itoa(member.ID) {
			mine = append(mine, s.ID)
		}
	}
	if len(mine) != 2 || !slices.Contains(mine, open) {
		t.Fatalf("open sessions = %v; want the two fresh /play sessions, %s among them", mine, open)
	}
	deleted, err := store.DeleteSessions(ctx, []string{open, short})
	if err != nil || len(deleted) != 2 {
		t.Fatalf("delete = %+v, %v", deleted, err)
	}
	if _, total, _ := store.ListSessions(ctx, abs.AdminSessionQuery{UserID: strconv.Itoa(member.ID)}); total != 3 {
		t.Fatalf("after delete: %d sessions, want 3", total)
	}
	var books int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM media_items WHERE content_id = $1`, book).Scan(&books); err != nil || books != 1 {
		t.Fatalf("book after deleting its sessions: %d, %v", books, err)
	}
}

// TestABSAdminAPIKeysDB: API keys report which ones this listener accepts,
// and minting or deleting one follows the Owner rules.
func TestABSAdminAPIKeysDB(t *testing.T) {
	pool, users, member := absTestAccount(t)
	ctx := t.Context()
	store := &ABSAccountAdminStore{Pool: pool, Keys: auth.NewAPIKeyRepository(pool), Users: users}
	// API keys: an unscoped account key is usable here, a scoped one is not;
	// an admin other than the Owner may not delete another admin's key.
	admin := adminTestAccount(t, pool, users, models.RoleAdmin, "")
	otherAdmin := adminTestAccount(t, pool, users, models.RoleAdmin, "")
	minted, secret, err := store.CreateAPIKey(ctx, strconv.Itoa(admin.ID), strconv.Itoa(member.ID), "abs key")
	if err != nil || secret == "" || !minted.Usable || minted.UserID != strconv.Itoa(member.ID) {
		t.Fatalf("create = %+v, %v", minted, err)
	}
	scoped, err := store.Keys.Create(ctx, member.ID, "scoped", []string{"watch:read"})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetAPIKey(ctx, strconv.FormatInt(scoped.ID, 10)); err != nil || got.Usable {
		t.Fatalf("scoped key = %+v, %v; want not usable here", got, err)
	}
	if _, _, err := store.CreateAPIKey(ctx, strconv.Itoa(admin.ID), strconv.Itoa(otherAdmin.ID), "x"); !errors.Is(err, abs.ErrAdminForbidden) {
		t.Fatalf("minting another admin's key: err %v, want forbidden", err)
	}
	theirs, err := store.Keys.Create(ctx, otherAdmin.ID, "theirs", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteAPIKey(ctx, strconv.Itoa(admin.ID), strconv.FormatInt(theirs.ID, 10)); !errors.Is(err, abs.ErrAdminForbidden) {
		t.Fatalf("deleting another admin's key: err %v, want forbidden", err)
	}
	if err := store.DeleteAPIKey(ctx, strconv.Itoa(admin.ID), minted.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteAPIKey(ctx, strconv.Itoa(admin.ID), minted.ID); !errors.Is(err, abs.ErrNotFound) {
		t.Fatalf("deleting it again: err %v, want not found", err)
	}

	// Minting re-checks the request's own sign-in in its transaction: the
	// admin's access token, or the API key it used, revoked after the
	// request authenticated refuses the key.
	jti := "abs-key-mint-" + uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO abs_sessions (user_id, token_hash, device_id) VALUES ($1, $2, 'test')`, admin.ID, absTokenHash(jti)); err != nil {
		t.Fatal(err)
	}
	adminKey, err := store.Keys.Create(ctx, admin.ID, "admin key", nil)
	if err != nil {
		t.Fatal(err)
	}
	mint := func(check func(context.Context, pgx.Tx) error) error {
		_, err := store.Keys.CreateAsActor(auth.WithCredentialCheck(ctx, check), admin.ID, member.ID, "rechecked", nil)
		return err
	}
	if err := mint(absCredentialLive(jti, 0)); err != nil {
		t.Fatalf("minting with a live token: %v", err)
	}
	if err := mint(absCredentialLive("", adminKey.ID)); err != nil {
		t.Fatalf("minting with a live key: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE abs_sessions SET revoked_at = now() WHERE token_hash = $1`, absTokenHash(jti)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM api_keys WHERE id = $1`, adminKey.ID); err != nil {
		t.Fatal(err)
	}
	if err := mint(absCredentialLive(jti, 0)); !errors.Is(err, auth.ErrSessionRevoked) {
		t.Fatalf("minting with a revoked token: err %v, want revoked", err)
	}
	if err := mint(absCredentialLive("", adminKey.ID)); !errors.Is(err, auth.ErrSessionRevoked) {
		t.Fatalf("minting with a deleted key: err %v, want revoked", err)
	}
}

// TestABSAdminYearStatsDB: a year's stats count the listening that started
// in it and the books added in it, with their files' size.
func TestABSAdminYearStatsDB(t *testing.T) {
	pool, _, member := absTestAccount(t)
	ctx := t.Context()
	store := &ABSAccountAdminStore{Pool: pool}
	// A year no other test writes.
	from := time.Date(2004, time.January, 1, 0, 0, 0, 0, time.UTC)
	book := "absyear-" + uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO media_items(content_id,type,title,created_at,poster_path) VALUES($1,'audiobook','Year Book',$2,'p.jpg')`, book, from.AddDate(0, 3, 0)); err != nil {
		t.Fatal(err)
	}
	var folder int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name) VALUES ('audiobooks', $1) RETURNING id`, book).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM abs_playback_sessions WHERE content_id=$1`, book)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE content_id=$1`, book)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id=$1`, book)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id=$1`, folder)
	})
	if _, err := pool.Exec(ctx, `INSERT INTO media_files(content_id, media_folder_id, file_path, file_size) VALUES ($1,$2,$3,1000), ($1,$2,$4,500)`,
		book, folder, "/"+book+"/1.m4b", "/"+book+"/2.m4b"); err != nil {
		t.Fatal(err)
	}
	for i, started := range []time.Time{from.AddDate(0, 5, 0), from.AddDate(0, 6, 0), from.AddDate(1, 0, 1)} {
		if _, err := pool.Exec(ctx, `INSERT INTO abs_playback_sessions (id, user_id, profile_id, content_id, started_at, last_sync_at, time_listening_seconds)
			VALUES ($1, $2, '', $3, $4, $4, $5)`, uuid.NewString(), member.ID, book, started, 60*(i+1)); err != nil {
			t.Fatal(err)
		}
	}
	st, err := store.YearStats(ctx, from, from.AddDate(1, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if st.NumListeningSessions != 2 || st.Listening[book] != 180 || st.BooksAdded != 1 || st.BooksAddedSize != 1500 ||
		!slices.Equal(st.BooksAddedWithCovers, []string{book}) || st.TotalBooks < 1 {
		t.Fatalf("2004 stats = %+v", st)
	}
}

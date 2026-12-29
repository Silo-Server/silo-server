package auth

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

// TestLoginIdentitySpaceDB pins user_login_identifiers: no account's username
// may equal another account's email, because LookupLogin resolves a typed
// identifier against the username column before the email column and would
// otherwise sign in or reset the wrong account.
func TestLoginIdentitySpaceDB(t *testing.T) {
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
	prefix := fmt.Sprintf("login-identity-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.WithoutCancel(ctx), "DELETE FROM users WHERE username LIKE $1 OR email LIKE $1", prefix+"%")
	})
	users := NewUserRepository(pool)
	input := func(username, email string) models.CreateUserInput {
		return models.CreateUserInput{Username: username, Email: email, Password: "test-password", Role: "user"}
	}
	create := func(t *testing.T, username, email string) (*models.User, error) {
		t.Helper()
		return users.Create(ctx, input(username, email))
	}
	mustCreate := func(t *testing.T, username, email string) *models.User {
		t.Helper()
		user, err := create(t, username, email)
		if err != nil {
			t.Fatalf("create %q/%q: %v", username, email, err)
		}
		return user
	}
	requireDuplicate := func(t *testing.T, err error) {
		t.Helper()
		if !IsDuplicate(err) {
			t.Fatalf("err = %v, want ErrDuplicate", err)
		}
		if !strings.Contains(err.Error(), "user_login_identifiers_holder_key") {
			t.Fatalf("err = %v, want the user_login_identifiers_holder_key index", err)
		}
	}
	// session starts a dedicated connection and returns it with its backend
	// pid, so a test can see when a statement on it blocks.
	session := func(t *testing.T) (*pgxpool.Conn, int) {
		t.Helper()
		conn, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(conn.Release)
		var pid int
		if err := conn.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
			t.Fatal(err)
		}
		return conn, pid
	}
	// waitBlocked returns once the backend is waiting on a lock, and fails if
	// the pending statement finishes first.
	waitBlocked := func(t *testing.T, pid int, done <-chan error) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			var waiting bool
			if err := pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_locks WHERE pid = $1 AND NOT granted)", pid).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting {
				return
			}
			select {
			case err := <-done:
				t.Fatalf("statement finished before it blocked: %v", err)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatal("statement never blocked")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	t.Run("username cannot be another account's email", func(t *testing.T) {
		owner := mustCreate(t, prefix+"-owner1", prefix+"-alice@example.invalid")
		_, err := create(t, strings.ToUpper(owner.Email), prefix+"-other1@example.invalid")
		requireDuplicate(t, err)

		other := mustCreate(t, prefix+"-other1b", prefix+"-other1b@example.invalid")
		username := owner.Email
		requireDuplicate(t, users.Update(ctx, other.ID, models.UpdateUserInput{Username: &username}))
	})

	t.Run("email cannot be another account's username", func(t *testing.T) {
		owner := mustCreate(t, prefix+"-bob@example.invalid", prefix+"-bob-mail@example.invalid")
		_, err := create(t, prefix+"-other2", owner.Username)
		requireDuplicate(t, err)

		other := mustCreate(t, prefix+"-other2b", prefix+"-other2b@example.invalid")
		email := strings.ToUpper(owner.Username)
		requireDuplicate(t, users.Update(ctx, other.ID, models.UpdateUserInput{Email: &email}))
	})

	t.Run("an account may use its own email as its username", func(t *testing.T) {
		invited := mustCreate(t, prefix+"-invited@example.invalid", prefix+"-invited@example.invalid")
		username, email := invited.Username, invited.Email
		if err := users.Update(ctx, invited.ID, models.UpdateUserInput{Username: &username, Email: &email}); err != nil {
			t.Fatalf("rewriting own identifiers: %v", err)
		}
		swappedEmail := prefix + "-invited-new@example.invalid"
		if err := users.Update(ctx, invited.ID, models.UpdateUserInput{Email: &swappedEmail}); err != nil {
			t.Fatalf("changing email away from username: %v", err)
		}
		_, err := create(t, prefix+"-other4", invited.Username)
		requireDuplicate(t, err)
	})

	t.Run("a concurrent writer waits for an uncommitted claim", func(t *testing.T) {
		identifier := prefix + "-dave@example.invalid"
		first, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = first.Rollback(ctx) }()
		if _, err := createUser(ctx, first, input(prefix+"-owner8", identifier)); err != nil {
			t.Fatal(err)
		}

		conn, pid := session(t)
		second := make(chan error, 1)
		go func() {
			_, err := createUser(ctx, conn, input(strings.ToUpper(identifier), prefix+"-other8@example.invalid"))
			second <- err
		}()
		waitBlocked(t, pid, second)
		if err := first.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		requireDuplicate(t, <-second)
	})

}

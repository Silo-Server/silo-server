package notifications

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Profile IDs are unique only within an account: every account from before
// profiles has a profile "default". These tests give two accounts a profile
// with the same ID and check that one never sees or changes the other's
// notification destinations.

const (
	accountA = 1
	accountB = 2
	sharedID = "default"
)

// emailAccountsDB returns a pool on a fresh schema holding the email
// notification tables, migrated to the account key, and accounts A and B.
func emailAccountsDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := schemaDB(t, "notification_email_")
	if _, err := pool.Exec(t.Context(), `CREATE TABLE users (id integer PRIMARY KEY, username text, email text);
		INSERT INTO users VALUES (1, 'a', 'a-login@example.test'), (2, 'b', 'b-login@example.test')`); err != nil {
		t.Fatal(err)
	}
	preAccountKeyEmailTables(t, pool)
	return pool
}

func TestEmailPrefsStayOnTheAccountDB(t *testing.T) {
	pool := emailAccountsDB(t)
	ctx := t.Context()
	up, _ := emailAccountKeyMigration(t)
	if _, err := pool.Exec(ctx, up); err != nil {
		t.Fatal(err)
	}
	repo := NewEmailPrefsRepository(pool)
	get := func(user int) EmailPrefs {
		t.Helper()
		prefs, err := repo.Get(ctx, user, sharedID)
		if err != nil {
			t.Fatal(err)
		}
		return prefs
	}
	checkB := func(step string) {
		t.Helper()
		if got := get(accountB); got.UserID != accountB || got.Mode != EmailModePerEpisode || got.CustomEmail != "b@example.test" {
			t.Fatalf("%s changed account B's email settings: %+v", step, got)
		}
	}

	queue := func(user int, address string) (EmailVerificationReceipt, error) {
		return repo.QueueVerification(ctx, EmailVerificationIntent{
			ID: uuid.NewString(), UserID: user, ProfileID: sharedID, Address: address,
			ProfileName: "Synthetic profile", LinkBase: "https://example.test",
		}, testPushCipher(t))
	}
	// verify takes an address from the queue to its followed link.
	verify := func(user int, address string) {
		t.Helper()
		receipt, err := queue(user, address)
		if err != nil || !receipt.Current {
			t.Fatalf("account %d queue = %+v, %v", user, receipt, err)
		}
		claim, err := repo.ClaimVerificationDispatch(ctx, time.Now())
		if err != nil || claim == nil {
			t.Fatalf("account %d claim = %v, %v", user, claim, err)
		}
		if !claim.PrefsFound || claim.PrefsUser != user || claim.PrefsHash != claim.TokenHash {
			t.Fatalf("account %d claim read another row's pending state: %+v", user, claim)
		}
		if outcome, err := repo.ConsumeVerifyToken(ctx, claim.TokenHash); err != nil || outcome != EmailVerifyOK {
			t.Fatalf("account %d verification = %v, %v", user, outcome, err)
		}
	}

	if err := repo.SetMode(ctx, accountB, sharedID, EmailModePerEpisode); err != nil {
		t.Fatal(err)
	}
	verify(accountB, "b@example.test")
	if got := get(accountA); got.Mode != EmailModeOff || got.CustomEmail != "" {
		t.Fatalf("account A sees account B's email settings: %+v", got)
	}

	if err := repo.SetMode(ctx, accountA, sharedID, EmailModeDailyDigest); err != nil {
		t.Fatal(err)
	}
	checkB("account A's mode change")
	// A verified address still serves one profile on the whole server.
	if _, err := queue(accountA, "B@example.test"); !errors.Is(err, ErrEmailAddressInUse) {
		t.Fatalf("account A claiming account B's address = %v", err)
	}

	verify(accountA, "a@example.test")
	if got := get(accountA); got.Mode != EmailModeDailyDigest || got.CustomEmail != "a@example.test" {
		t.Fatalf("account A's email settings = %+v", got)
	}
	checkB("account A's verification")

	if err := repo.ClearCustomAddress(ctx, accountA, sharedID); err != nil {
		t.Fatal(err)
	}
	checkB("account A's address removal")
	if err := repo.DeleteForProfile(ctx, accountA, sharedID); err != nil {
		t.Fatal(err)
	}
	checkB("deleting account A's profile")
}

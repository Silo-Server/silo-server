package backup

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/backup/userdata"
)

// Advisory lock classes of the account locks (userstore/pgstore).
const (
	preferenceLockClass = 0x53494c4f // "SILO"
	sectionLockClass    = 0x5345434f // "SECO"
)

// holdHistoryLock takes a profile's history lock in a transaction of its
// own, as a mark watched would; the returned func releases it.
func holdHistoryLock(t *testing.T, pool *pgxpool.Pool, userID int, profileID string) func() {
	t.Helper()
	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `SELECT pg_advisory_xact_lock($1::integer, hashtext('imported-history:' || $2))`, userID, profileID); err != nil {
		t.Fatal(err)
	}
	release := func() { _ = tx.Rollback(context.Background()) }
	t.Cleanup(release) // a failed test still lets the waiters finish
	return release
}

// blockedImporter waits until a backend holding the account's preference
// lock waits on a lock, and returns its pid. It fails the test at the
// deadline instead of hanging.
func blockedImporter(t *testing.T, pool *pgxpool.Pool, userID int) int {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
		var pid int
		err := pool.QueryRow(t.Context(), `
			SELECT l.pid FROM pg_locks l
			WHERE l.locktype = 'advisory' AND l.granted AND l.objsubid = 2 AND l.classid = $1 AND l.objid = $2
			  AND EXISTS (SELECT 1 FROM pg_locks w WHERE w.pid = l.pid AND NOT w.granted)
			LIMIT 1`, preferenceLockClass, userID).Scan(&pid)
		if err == nil {
			return pid
		}
		time.Sleep(10 * time.Millisecond) //nolint:forbidigo // polls pg_locks, the observable state, between checks
	}
	t.Fatal("the import never waited holding the account's preference lock")
	return 0
}

// checkHoldsAccountLocks requires pid to hold both account locks and to wait
// on the profile's history lock: the account locks come first.
func checkHoldsAccountLocks(t *testing.T, pool *pgxpool.Pool, pid, userID int, profileID string) {
	t.Helper()
	var section, waitsOnHistory bool
	if err := pool.QueryRow(t.Context(), `
		SELECT
			EXISTS (SELECT 1 FROM pg_locks WHERE pid = $1 AND locktype = 'advisory' AND granted AND objsubid = 2 AND classid = $2 AND objid = $3),
			EXISTS (SELECT 1 FROM pg_locks WHERE pid = $1 AND locktype = 'advisory' AND NOT granted AND objsubid = 2 AND classid = $3
				AND objid = (hashtext('imported-history:' || $4::text))::oid)`,
		pid, sectionLockClass, userID, profileID).Scan(&section, &waitsOnHistory); err != nil {
		t.Fatal(err)
	}
	if !section || !waitsOnHistory {
		t.Fatalf("import pid %d: holds the section-override lock %v, waits on the history lock %v; want both", pid, section, waitsOnHistory)
	}
}

func waitDone(t *testing.T, errs <-chan error) {
	t.Helper()
	select {
	case err := <-errs:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the import did not finish: deadlocked")
	}
}

// TestRestoreLockOrderDB: a selective restore of an existing account takes
// the account locks before its profiles' history locks, the same order a
// profile import uses.
func TestRestoreLockOrderDB(t *testing.T) {
	f := newSelectiveFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	sfx := randomHex(t, 4)
	account := testAccount(t, f.pool, "rlock-"+sfx, "h", nil, nil)
	profile := "rlock-" + sfx
	testProfile(t, f.pool, account, profile, "Main", true, "")
	source, err := backupUnderLock(t, f.svc, KindManual)
	if err != nil {
		t.Fatal(err)
	}
	preview, err := f.svc.Preview(ctx, source.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	selection := []UserSelection{{Account: strconv.Itoa(account), Target: strconv.Itoa(account),
		Profiles: []ProfileSelection{{Profile: profile, Target: profile, DataTypes: []string{userdata.WatchHistory, userdata.Preferences}}}}}
	payload, _ := json.Marshal(RestoreRequest{BackupID: source.ID, Digest: preview.Digest, Users: selection})
	release := holdHistoryLock(t, f.pool, account, profile)
	errs := make(chan error, 1)
	go func() {
		_, err := f.svc.ExecuteRestore(ctx, RestoreRun{Payload: payload, Fenced: (&testFence{pool: f.pool}).run})
		errs <- err
	}()
	pid := blockedImporter(t, f.pool, account)
	checkHoldsAccountLocks(t, f.pool, pid, account, profile)
	release()
	waitDone(t, errs)
}

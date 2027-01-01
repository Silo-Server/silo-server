package backup

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

type recordingStarter struct{ calls int }

func (r *recordingStarter) StartTask(string) (taskmanager.TaskInfo, error) {
	r.calls++
	return taskmanager.TaskInfo{}, nil
}

// TestSubsystemLockSerializesBackupsAndDeletesDB: while one session holds the
// subsystem lock (a backup or restore on any server), deleting, "Back up
// now", and a scheduled run all refuse without touching the destination; and
// concurrent attempts to take the lock admit exactly one.
func TestSubsystemLockSerializesBackupsAndDeletesDB(t *testing.T) {
	pool, _ := testDB(t)
	ctx := t.Context()
	store, err := blobstore.NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	serverID := "lock-" + randomHex(t, 4)
	id := FolderName(time.Date(2026, 10, 30, 4, 0, 0, 0, time.UTC), KindNightly)
	manifest, _ := json.Marshal(Manifest{Format: manifestFormat, Version: manifestVersion, ID: id, Kind: KindNightly, ServerID: serverID})
	if err := store.Put(ctx, objectKey(serverID, id, ManifestName), manifest); err != nil {
		t.Fatal(err)
	}
	locker := PostgresLocker{Pool: pool}
	starter := &recordingStarter{}
	svc := New(Options{
		Pool: pool, Stores: blobstore.Stores{Assets: store, Operational: store}, Destination: NewStoreDestination(store),
		Locker: locker, ServerID: func(context.Context) (string, error) { return serverID, nil },
		FindTools: func(context.Context, int) (Tools, error) { return Tools{}, ErrToolMissing },
		Status:    PostgresStatus{Pool: pool},
	})
	svc.SetTaskStarter(starter)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `UPDATE backup_status SET last_nightly_slot = NULL`) })

	other, err := locker.TryLock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, busy, err := locker.Holder(ctx); err != nil || !busy {
		t.Fatalf("Busy = %v, %v while held", busy, err)
	}
	if err := svc.Delete(ctx, id); !errors.Is(err, ErrBusy) {
		t.Fatalf("Delete while locked = %v, want ErrBusy", err)
	}
	if _, err := svc.StartManual(ctx); !errors.Is(err, ErrBusy) || starter.calls != 0 {
		t.Fatalf("StartManual while locked = %v (task started %d times), want ErrBusy", err, starter.calls)
	}
	result, err := svc.RunTask(ctx, nil)
	if err != nil || result.Skipped != SkippedBusy {
		t.Fatalf("scheduled run while locked = %+v, %v; want a skip", result, err)
	}
	// Another server already took tonight's backup: the next server's
	// scheduled run, once the lock is free, skips it and deletes nothing.
	// Yesterday's backup leaves tonight's to take.
	slot, prev := nightlySlot(time.Now(), config.DefaultBackupTime, time.Local)
	if _, err := pool.Exec(ctx, `INSERT INTO backup_status (singleton) VALUES (true) ON CONFLICT (singleton) DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		last time.Time
		skip bool
	}{{slot, true}, {prev, false}} {
		if _, err := pool.Exec(ctx, `UPDATE backup_status SET last_nightly_slot = $1`, tc.last); err != nil {
			t.Fatal(err)
		}
		other.Release(ctx)
		result, _ := svc.RunTask(ctx, nil)
		if (result.Skipped == SkippedAlreadyDone) != tc.skip {
			t.Fatalf("scheduled run after the slot of %v = %+v; want skipped %v", tc.last, result, tc.skip)
		}
		if _, err := store.Stat(ctx, objectKey(serverID, id, ManifestName)); err != nil {
			t.Fatalf("the backup is gone after a skipped scheduled run: %v", err)
		}
		if other, err = locker.TryLock(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Stat(ctx, objectKey(serverID, id, ManifestName)); err != nil {
		t.Fatalf("the backup is gone after refused operations: %v", err)
	}
	other.Release(ctx)
	if _, busy, err := locker.Holder(ctx); err != nil || busy {
		t.Fatalf("Busy = %v, %v after release", busy, err)
	}
	if err := svc.Delete(ctx, id); err != nil {
		t.Fatalf("Delete after release: %v", err)
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	var winners []Held
	busy := 0
	for range 8 {
		wg.Go(func() {
			held, err := locker.TryLock(ctx)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				winners = append(winners, held)
			case errors.Is(err, ErrBusy):
				busy++
			default:
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if len(winners) != 1 || busy != 7 {
		t.Fatalf("concurrent TryLock: %d winners, %d busy; want 1 and 7", len(winners), busy)
	}
	winners[0].Release(ctx)
}

// TestLostLockSessionCancelsWorkDB: when the lock's session dies, the work
// holding it is canceled, because another server may already hold the lock.
func TestLostLockSessionCancelsWorkDB(t *testing.T) {
	pool, _ := testDB(t)
	ctx := t.Context()
	held, err := PostgresLocker{Pool: pool, CheckInterval: 20 * time.Millisecond}.TryLock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release(ctx)
	work, cancel := withLost(ctx, held)
	defer cancel()
	// Only this lock's session: other packages' database tests hold the same
	// key in their own databases at the same time.
	if _, err := pool.Exec(ctx, `SELECT pg_terminate_backend($1)`, held.Session().PID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-work.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("work kept running after its lock session ended")
	}
}

func blobstoreRoot(t *testing.T, store blobstore.Store) string {
	t.Helper()
	root, ok := strings.CutPrefix(blobstore.Location(store), blobstore.BackendLocal+"|")
	if !ok {
		t.Fatal("not a local store")
	}
	return root
}

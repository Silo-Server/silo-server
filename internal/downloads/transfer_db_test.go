package downloads

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Downloads are limited where they are sent, so an app can't play files
// through download URLs beyond what its account may do at once.
func TestTransferAdmissionHoldsTheAccountToItsLimitsDB(t *testing.T) {
	f := seedManagedFixture(t)
	ctx := t.Context()
	limiter := NewQuantityLimiter(f.repo, 2, 0, 0)
	key := func(client string, file int) TransferKey {
		return TransferKey{UserID: f.userID, ProfileID: f.profileA, ClientKey: client, MediaFileID: file}
	}
	admit := func(k TransferKey) (TransferHold, error) {
		t.Helper()
		hold, err := limiter.AdmitTransfer(ctx, k)
		if err != nil && !errors.Is(err, ErrConcurrentLimitReached) && !errors.Is(err, ErrPeriodLimitReached) {
			t.Fatal(err)
		}
		return hold, err
	}

	// Twelve files at once, each over several connections, as a download
	// manager opens them. Two files fit.
	var wg sync.WaitGroup
	var mu sync.Mutex
	admitted := map[int]string{}
	// Open every connection first. Otherwise the first one opened decides
	// for all the files before the others can race it.
	conns := make([]*pgxpool.Conn, f.pool.Config().MaxConns)
	for i := range conns {
		conn, err := f.pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		conns[i] = conn
	}
	for _, conn := range conns {
		conn.Release()
	}
	for file := 1; file <= 12; file++ {
		for range 3 {
			wg.Go(func() {
				hold, err := limiter.AdmitTransfer(ctx, key("tv", file))
				if errors.Is(err, ErrConcurrentLimitReached) {
					return
				}
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					t.Errorf("file %d: %v", file, err)
				} else if id, ok := admitted[file]; ok && id != hold.ID {
					t.Errorf("file %d holds two slots", file)
				}
				admitted[file] = hold.ID
			})
		}
	}
	wg.Wait()
	if len(admitted) != 2 {
		t.Fatalf("%d files admitted at a limit of 2", len(admitted))
	}
	if n, err := f.repo.CountActiveByUser(ctx, f.userID); err != nil || n != 2 {
		t.Fatalf("active = %d, %v; creating a download must see both transfers", n, err)
	}
	var held int
	for file := range admitted {
		held = file
	}
	if _, err := admit(key("tv", held)); err != nil {
		t.Fatalf("a transfer that holds its slot was refused: %v", err)
	}
	if _, err := admit(key("phone", held)); err == nil {
		t.Fatal("a second client got in on the first one's slot")
	}
	if err := f.repo.ReleaseTransfer(ctx, TransferHold{ID: admitted[held]}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := admit(key("phone", held)); err != nil {
		t.Fatalf("a finished transfer kept its slot: %v", err)
	}
	if _, err := admit(key("tv", held)); err == nil {
		t.Fatal("a released transfer went on without a free slot")
	}

	// The period quota: a file costs one, whichever client asks, and one that
	// sent nothing costs none.
	if _, err := f.pool.Exec(ctx, `DELETE FROM download_transfers WHERE user_id = $1`, f.userID); err != nil {
		t.Fatal(err)
	}
	limiter.Reload(0, 1, time.Hour)
	first, err := admit(key("tv", 101))
	if err != nil || !first.Charged {
		t.Fatalf("first file: %+v, %v", first, err)
	}
	if again, err := admit(key("phone", 101)); err != nil || again.Charged {
		t.Fatalf("the same file on another client: %+v, %v", again, err)
	}
	if _, err := admit(key("tv", 102)); !errors.Is(err, ErrPeriodLimitReached) {
		t.Fatalf("second file = %v, want the period limit", err)
	}
	if err := f.repo.ReleaseTransfer(ctx, first, false); err != nil {
		t.Fatal(err)
	}
	if _, err := admit(key("tv", 102)); err != nil {
		t.Fatalf("a request that sent nothing was charged: %v", err)
	}
	if err := limiter.Check(ctx, f.userID, 1); !errors.Is(err, ErrPeriodLimitReached) {
		t.Fatalf("creating a download = %v; it must see the direct download's charge", err)
	}
}

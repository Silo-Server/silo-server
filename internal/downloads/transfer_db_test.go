package downloads

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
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
	release := func(hold TransferHold, end TransferEnd) {
		t.Helper()
		if err := f.repo.ReleaseTransfer(ctx, hold.ID, end); err != nil {
			t.Fatal(err)
		}
	}
	reset := func() {
		t.Helper()
		if _, err := f.pool.Exec(ctx, `DELETE FROM download_transfers WHERE user_id = $1`, f.userID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := admit(key("phone", held)); err == nil {
		t.Fatal("a second client got in on the first one's slot")
	}

	// One response of a transfer may not free the slot others still use, such
	// as a player's, for which a second request asks a range past the end.
	reset()
	limiter.Reload(1, 0, 0)
	playing, _ := admit(key("tv", 1))
	probe, _ := admit(key("tv", 1))
	if playing.ID == "" || probe.ID != playing.ID {
		t.Fatalf("two responses of a transfer hold %q and %q", playing.ID, probe.ID)
	}
	release(probe, TransferEnd{})
	if _, err := admit(key("tv", 2)); err == nil {
		t.Fatal("an empty answer freed the slot of a response that is still open")
	}
	release(playing, TransferEnd{Sent: true, Whole: true})
	if _, err := admit(key("tv", 2)); err != nil {
		t.Fatalf("a finished transfer kept its slot: %v", err)
	}
	if _, err := f.repo.ContinueTransfer(ctx, playing.ID); !errors.Is(err, ErrTransferSlotLost) {
		t.Fatalf("renewing a finished transfer = %v", err)
	}

	// An account-level download takes one slot per client that fetches it, and
	// none once nobody does.
	reset()
	id := uuid.NewString()
	if _, err := f.pool.Exec(ctx, `INSERT INTO downloads (id, user_id, media_file_id, content_id, format, status) VALUES ($1, $2, $3, $4, 'original', 'queued')`,
		id, f.userID, f.fileID, f.contentID); err != nil {
		t.Fatal(err)
	}
	account := func(client string) TransferKey {
		k := key(client, f.fileID)
		k.DownloadID = id
		return k
	}
	if _, err := admit(key("tv", 3)); err == nil {
		t.Fatal("a queued download holds no slot")
	}
	if _, err := admit(account("tv")); err != nil {
		t.Fatalf("a queued download can't use the slot it holds: %v", err)
	}
	if _, err := admit(account("phone")); err == nil {
		t.Fatal("a second sign-in fetched the same download past the limit")
	}
	if _, err := f.pool.Exec(ctx, `UPDATE downloads SET status = 'downloading' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE download_transfers SET expires_at = now() WHERE user_id = $1`, f.userID); err != nil {
		t.Fatal(err)
	}
	if n, err := f.repo.CountActiveByUser(ctx, f.userID); err != nil || n != 0 {
		t.Fatalf("an abandoned download still holds %d slots, %v", n, err)
	}

	// Files that are still being prepared fill the limit for new downloads, but
	// may not keep a finished one from being fetched.
	reset()
	var preparing string
	if err := f.pool.QueryRow(ctx, `INSERT INTO downloads (id, user_id, media_file_id, content_id, format, status) VALUES ($1, $2, $3, $4, 'transcode', 'preparing') RETURNING id`,
		uuid.NewString(), f.userID, f.fileID, f.contentID).Scan(&preparing); err != nil {
		t.Fatal(err)
	}
	if err := limiter.Check(ctx, f.userID, 1); !errors.Is(err, ErrConcurrentLimitReached) {
		t.Fatalf("creating a download while one is prepared = %v", err)
	}
	if _, err := admit(key("tv", 5)); err != nil {
		t.Fatalf("a file being prepared kept a finished one from being sent: %v", err)
	}
	if _, err := f.pool.Exec(ctx, `DELETE FROM downloads WHERE id = $1`, preparing); err != nil {
		t.Fatal(err)
	}
	reset()

	// The period quota: a file costs one, whoever asks for it, and one that
	// sent nothing costs none.
	limiter.Reload(0, 1, time.Hour)
	if _, err := admit(key("tv", f.fileID)); err != nil {
		t.Fatalf("a file whose registration paid was charged again: %v", err)
	}
	if _, err := admit(key("tv", 102)); !errors.Is(err, ErrPeriodLimitReached) {
		t.Fatalf("a file nothing paid for = %v, want the period limit", err)
	}
	if n, err := f.repo.CountByUserSince(ctx, f.userID, time.Now().Add(-time.Hour)); err != nil || n != 1 {
		t.Fatalf("a registered file that was sent costs %d, %v; want 1", n, err)
	}
	replaced := key("tv", 107)
	replaced.DownloadID = id
	if _, err := admit(replaced); !errors.Is(err, ErrPeriodLimitReached) {
		t.Fatalf("a link to a file its registration no longer names = %v, want it charged", err)
	}
	if _, err := f.pool.Exec(ctx, `DELETE FROM downloads WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := admit(key("tv", 102)); !errors.Is(err, ErrPeriodLimitReached) {
		t.Fatalf("deleting the registration of a sent file = %v, want it still charged", err)
	}
	link := key("tv", 104)
	link.DownloadID = id
	if _, err := admit(link); !errors.Is(err, ErrPeriodLimitReached) {
		t.Fatalf("a deleted registration's link = %v, want it charged like any download", err)
	}
	reset()
	first, err := admit(key("tv", 101))
	if err != nil {
		t.Fatal(err)
	}
	second, err := admit(key("phone", 101))
	if err != nil {
		t.Fatalf("the same file on another client: %v", err)
	}
	release(first, TransferEnd{})
	if _, err := admit(key("tv", 102)); !errors.Is(err, ErrPeriodLimitReached) {
		t.Fatalf("second file = %v; the first is still being sent to the phone", err)
	}
	release(second, TransferEnd{})
	if _, err := admit(key("tv", 102)); err != nil {
		t.Fatalf("a request that sent nothing was charged: %v", err)
	}
	if err := limiter.Check(ctx, f.userID, 1); !errors.Is(err, ErrPeriodLimitReached) {
		t.Fatalf("creating a download = %v; it must see the direct download's charge", err)
	}

	// A retry that was waiting when its first response ended with nothing sent
	// is a new transfer, and pays.
	reset()
	limiter.Reload(1, 1, time.Hour)
	empty, err := admit(key("tv", 105))
	if err != nil {
		t.Fatal(err)
	}
	ending, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ending.Rollback(ctx) }()
	if _, err := ending.Exec(ctx, `SELECT 1 FROM download_transfers WHERE id = $1 FOR UPDATE`, empty.ID); err != nil {
		t.Fatal(err)
	}
	retried := make(chan error, 1)
	go func() {
		_, err := limiter.AdmitTransfer(ctx, key("tv", 105))
		retried <- err
	}()
	for waiting := false; !waiting; <-time.After(5 * time.Millisecond) {
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%FROM download_transfers%FOR UPDATE')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ending.Exec(ctx, `UPDATE download_transfers SET open_responses = 0, expires_at = clock_timestamp(), charged_at = NULL WHERE id = $1`, empty.ID); err != nil {
		t.Fatal(err)
	}
	if err := ending.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-retried; err != nil {
		t.Fatal(err)
	}
	if n, err := f.repo.CountByUserSince(ctx, f.userID, time.Now().Add(-time.Hour)); err != nil || n != 1 {
		t.Fatalf("the retry's file costs %d, %v; want 1", n, err)
	}

	// A server that died may have sent the file, so a retry that gets nothing
	// doesn't take the charge back.
	reset()
	if _, err := admit(key("tv", 106)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE download_transfers SET expires_at = now() WHERE user_id = $1`, f.userID); err != nil {
		t.Fatal(err)
	}
	after, err := admit(key("tv", 106))
	if err != nil {
		t.Fatal(err)
	}
	release(after, TransferEnd{})
	if n, err := f.repo.CountByUserSince(ctx, f.userID, time.Now().Add(-time.Hour)); err != nil || n != 1 {
		t.Fatalf("a file whose sender died costs %d, %v; want 1", n, err)
	}

	// Asking again for a file that was delivered, and getting none of it, neither
	// keeps a slot nor takes the charge back.
	reset()
	limiter.Reload(1, 1, time.Hour)
	delivered, err := admit(key("tv", 102))
	if err != nil {
		t.Fatal(err)
	}
	release(delivered, TransferEnd{Sent: true, Whole: true})
	unchanged, err := admit(key("tv", 102))
	if err != nil {
		t.Fatal(err)
	}
	release(unchanged, TransferEnd{})
	if n, err := f.repo.CountActiveByUser(ctx, f.userID); err != nil || n != 0 {
		t.Fatalf("an answer without the file keeps %d slots, %v", n, err)
	}
	if _, err := admit(key("tv", 103)); !errors.Is(err, ErrPeriodLimitReached) {
		t.Fatalf("a second file = %v; the first was delivered and stays paid", err)
	}

	// Ended transfers go once nothing counts them; a paid one still counts.
	if _, err := f.pool.Exec(ctx, `UPDATE download_transfers SET expires_at = now() - interval '2 hours', charged_at = charged_at - interval '30 minutes' WHERE user_id = $1`, f.userID); err != nil {
		t.Fatal(err)
	}
	limiter.Reload(5, 5, time.Hour)
	if _, err := admit(key("tv", 103)); err != nil {
		t.Fatal(err)
	}
	var kept []int
	if err := f.pool.QueryRow(ctx, `SELECT array_agg(media_file_id ORDER BY media_file_id) FROM download_transfers WHERE user_id = $1`, f.userID).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(kept, []int{102, 103}) {
		t.Fatalf("kept transfers of files %v, want the paid 102 and the new 103", kept)
	}
}

// Playing a file through a download URL holds a slot for as long as the player
// has the response open, and a refused download sends none of the file.
func TestSendingAFileHoldsASlotUntilItIsDeliveredDB(t *testing.T) {
	f := seedManagedFixture(t)
	path := filepath.Join(t.TempDir(), "film.mkv")
	if err := os.WriteFile(path, make([]byte, 256<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &Service{repo: f.repo, limiter: NewQuantityLimiter(f.repo, 1, 0, 0)}
	get := func(w http.ResponseWriter, method string, file int, byteRange string) error {
		r := httptest.NewRequestWithContext(t.Context(), method, "/", nil)
		if byteRange != "" {
			r.Header.Set("Range", byteRange)
		}
		return s.sendHeld(r.Context(), w, r, TransferKey{UserID: f.userID, ProfileID: f.profileA, ClientKey: "tv", MediaFileID: file}, func(w http.ResponseWriter) error {
			return s.serveLocalFile(r.Context(), w, r, path, "", f.userID)
		})
	}

	player := &pausedClient{ResponseRecorder: httptest.NewRecorder(), started: make(chan struct{}), play: make(chan struct{})}
	done := make(chan error)
	go func() { done <- get(player, http.MethodGet, 1, "") }()
	<-player.started
	refused := httptest.NewRecorder()
	if err := get(refused, http.MethodGet, 2, ""); !errors.Is(err, ErrConcurrentLimitReached) || refused.Body.Len() != 0 {
		t.Fatalf("a second file during the first = %v, %d bytes; want the concurrent limit", err, refused.Body.Len())
	}
	if err := get(httptest.NewRecorder(), http.MethodHead, 2, ""); err != nil {
		t.Fatalf("a HEAD needs no slot: %v", err)
	}
	book := httptest.NewRequestWithContext(WithoutTransferLimits(t.Context()), http.MethodGet, "/", nil)
	if err := s.sendHeld(book.Context(), httptest.NewRecorder(), book, TransferKey{UserID: f.userID, MediaFileID: 4}, func(http.ResponseWriter) error { return nil }); err != nil {
		t.Fatalf("a book's file needs no slot: %v", err)
	}
	close(player.play)
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	if err := get(httptest.NewRecorder(), http.MethodGet, 2, "bytes=0-99"); err != nil {
		t.Fatalf("a delivered file kept its slot: %v", err)
	}
	if err := get(httptest.NewRecorder(), http.MethodGet, 3, ""); !errors.Is(err, ErrConcurrentLimitReached) {
		t.Fatalf("a file sent in parts gave its slot away between them: %v", err)
	}

	// The slot runs out unrenewed, as when the database is gone.
	expired := &heldResponse{observedDownloadResponse: observedDownloadResponse{ResponseWriter: httptest.NewRecorder()}, until: time.Now()}
	if n, err := expired.Write([]byte("film")); n != 0 || !errors.Is(err, ErrTransferSlotLost) {
		t.Fatalf("sent %d bytes without a slot: %v", n, err)
	}
}

// pausedClient takes the first bytes and then none until play is closed.
type pausedClient struct {
	*httptest.ResponseRecorder
	started, play chan struct{}
	once          sync.Once
}

func (c *pausedClient) Write(p []byte) (int, error) {
	c.once.Do(func() { close(c.started) })
	<-c.play
	return c.ResponseRecorder.Write(p)
}

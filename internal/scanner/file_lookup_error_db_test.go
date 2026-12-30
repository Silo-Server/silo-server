package scanner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// unlockOnTimeout lets go of a table lock once a query gave up waiting for it.
type unlockOnTimeout struct {
	once   sync.Once
	unlock func()
}

func (*unlockOnTimeout) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (u *unlockOnTimeout) TraceQueryEnd(_ context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	if e, ok := errors.AsType[*pgconn.PgError](data.Err); ok && e.Code == "55P03" {
		u.once.Do(u.unlock)
	}
}

// A single-file scan that can't read the file's row must say so. It must not
// take the file for a new one that another scan stored first.
func TestScanFileReportsFailedLookupDB(t *testing.T) {
	pool := newScannerTestPool(t)
	lib := newBatchedScanLibrary(t, pool, "movies", []string{"Film (2020)/Film (2020).mkv"}, 500)
	lib.scan("first")
	film := filepath.Join(lib.root, "Film (2020)/Film (2020).mkv")
	if err := os.WriteFile(strings.TrimSuffix(film, ".mkv")+".en.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	lock, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback(context.Background()) }()
	if _, err := lock.Exec(t.Context(), "LOCK TABLE media_files IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	config := pool.Config()
	config.ConnConfig.RuntimeParams["lock_timeout"] = "200ms"
	config.ConnConfig.Tracer = &unlockOnTimeout{unlock: func() { _ = lock.Rollback(context.Background()) }}
	impatient, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer impatient.Close()
	subtitles := func() (n int) {
		if err := pool.QueryRow(t.Context(), `SELECT COALESCE(jsonb_array_length(external_subtitles::jsonb), 0) FROM media_files WHERE file_path = $1`, film).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	err = NewScanner(NewFileRepository(impatient), "", nil, 1, false, 0).ScanFile(t.Context(), film, lib.folder)
	t.Logf("scan = %v, subtitles stored = %d", err, subtitles())
	if e, ok := errors.AsType[*pgconn.PgError](err); !ok || e.Code != "55P03" {
		t.Errorf("scan = %v, want the lookup's lock timeout", err)
	}
	if err := lib.scanner.ScanFile(t.Context(), film, lib.folder); err != nil || subtitles() != 1 {
		t.Errorf("second scan = %v with %d subtitles, want the new one", err, subtitles())
	}
}

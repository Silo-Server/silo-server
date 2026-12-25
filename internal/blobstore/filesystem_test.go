package blobstore

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/ctxerr"
)

func TestFilesystemRejectsSymlinkParents(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	s, err := NewFilesystem(root)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(outside, "image.jpg"), []byte("outside"), 0644); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(outside, filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err = s.Put(ctx, "linked/image.jpg", []byte("replace")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("put: %v", err)
	}
	if _, _, err = s.Get(ctx, "linked/image.jpg"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get: %v", err)
	}
	if _, err = s.DeletePrefix(ctx, "linked"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(outside, "image.jpg"))
	if err != nil || string(data) != "outside" {
		t.Fatalf("outside changed: %q %v", data, err)
	}
}

// TestFilesystemDeletePrefixDoesNotFollowSwappedDirectory replaces a
// directory with a symlink to another key's directory between the Lstat and
// the descent, as a concurrent writer could, and checks that the other key's
// file survives.
func TestFilesystemDeletePrefixDoesNotFollowSwappedDirectory(t *testing.T) {
	s, err := NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, key := range []string{"item/h0/image.jpg", "other/h1/image.jpg"} {
		if err = s.Put(ctx, key, []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(s.root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat("item/h0")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(filepath.Join(s.root, "item", "h0"), filepath.Join(s.root, "item", "moved")); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(filepath.Join("..", "other", "h1"), filepath.Join(s.root, "item", "h0")); err != nil {
		t.Fatal(err)
	}

	n := 0
	if err = deleteChildren(ctx, root, "item/h0", info, &n); err == nil || n != 0 {
		t.Fatalf("descent through swapped directory = %d, %v; want 0 and an error", n, err)
	}
	if _, err = os.Stat(filepath.Join(s.root, "other", "h1", "image.jpg")); err != nil {
		t.Fatalf("file outside the prefix was removed: %v", err)
	}
}

// cancelingReader cancels its write's context while handing over the last
// bytes, as a deadline passing mid-write does, and returns once the write's
// temporary file is closed. Use it inside a synctest bubble.
type cancelingReader struct {
	data   []byte
	cancel context.CancelFunc
}

func (r *cancelingReader) Read(p []byte) (int, error) {
	r.cancel()
	synctest.Wait()
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, io.EOF
}

// TestFilesystemCanceledStreamIsNeverPublished: a write whose context ends
// while it is writing closes and removes its temporary file and publishes
// nothing, even when its reader finished. It reports only the cancellation.
func TestFilesystemCanceledStreamIsNeverPublished(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		s, err := NewFilesystem(root)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		err = s.PutStream(ctx, "uploads/part", &cancelingReader{data: []byte("bytes"), cancel: cancel}, "")
		if !ctxerr.Abandoned(ctx, err) {
			t.Fatalf("PutStream = %v, want only the cancellation", err)
		}
		if _, err := s.Stat(context.Background(), "uploads/part"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("a canceled write was published: %v", err)
		}
		entries, err := os.ReadDir(filepath.Join(root, "uploads"))
		if err != nil || len(entries) != 0 {
			t.Fatalf("left behind %v (%v)", entries, err)
		}
	})
}

// A local store stops at its free-space reserve instead of filling the disk,
// and still deletes, which is how an admin makes room again.
func TestFilesystemStopsAtFreeSpaceReserve(t *testing.T) {
	root := t.TempDir()
	s, err := NewFilesystem(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// A 100 GiB filesystem with 10 bytes above the reserve, less whatever is
	// written to the store after the seed below, temporary files included.
	// The reserve is the 2 GiB cap, which a tenth of 100 GiB exceeds. The
	// fake goes in before the seed, so the real disk's free space never
	// decides the test.
	const total, reserve = 100 << 30, 2 << 30
	stored := func() int64 {
		var n int64
		_ = filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				if info, err := d.Info(); err == nil {
					n += info.Size()
				}
			}
			return nil
		})
		return n
	}
	var start int64
	realStat := statSpace
	statSpace = func(string) (int64, int64, error) { return reserve + 10 - (stored() - start), total, nil }
	t.Cleanup(func() { statSpace = realStat })
	if err = s.Put(ctx, "kept/poster.jpg", []byte("image")); err != nil {
		t.Fatal(err)
	}
	start = stored()

	// A write that would cut into the reserve is refused before it creates
	// anything, and one whose length is unknown stops when it reaches it.
	if err = s.Put(ctx, "new/poster.jpg", make([]byte, 11)); !errors.Is(err, ErrStorageFull) || !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("put past the reserve: %v", err)
	}
	if _, err = os.Stat(filepath.Join(root, "new")); !os.IsNotExist(err) {
		t.Fatalf("refused put left a directory: %v", err)
	}
	if err = s.PutStream(ctx, "kept/sheet.jpg", bytes.NewReader(make([]byte, 64<<10)), ""); !errors.Is(err, ErrStorageFull) {
		t.Fatalf("stream past the reserve: %v", err)
	}
	if _, err = s.Stat(ctx, "kept/sheet.jpg"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("refused stream was published: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(root, "kept"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("refused stream left files behind: %v %v", entries, err)
	}

	// Writes in flight share the budget, and each byte counts once. Stream A
	// writes 2 of the 10 bytes.
	settledBefore := s.space.settled.Load()
	waitSettled := func(n int64) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); s.space.settled.Load() != settledBefore+n; {
			if time.Now().After(deadline) {
				t.Fatalf("stream never wrote its bytes: %d of %d settled", s.space.settled.Load()-settledBefore, n)
			}
			runtime.Gosched()
		}
	}
	pr, pw := io.Pipe()
	streamed := make(chan error, 1)
	streamDone := make(chan struct{})
	// Runs before statSpace is restored, so the stream never reads the
	// real function mid-test.
	t.Cleanup(func() { _ = pw.Close(); <-streamDone })
	go func() {
		defer close(streamDone)
		err := s.PutStream(ctx, "kept/stream.jpg", pr, "")
		_ = pr.CloseWithError(err)
		streamed <- err
	}()
	if _, err = pw.Write(make([]byte, 2)); err != nil {
		t.Fatal(err)
	}
	waitSettled(2)
	// A competing stream writes 8 bytes, fails, and removes its file. A's
	// next 7 bytes then fit, although A's earlier reading still counts them.
	errSource := errors.New("source failed")
	if err = s.PutStream(ctx, "kept/failed.jpg", io.MultiReader(bytes.NewReader(make([]byte, 8)), iotest.ErrReader(errSource)), ""); !errors.Is(err, errSource) {
		t.Fatalf("competing stream: %v", err)
	}
	if _, err = pw.Write(make([]byte, 7)); err != nil {
		t.Fatal(err)
	}
	waitSettled(17)
	// A 1-byte put fits beside A's 9 bytes, which statfs already counts, and
	// then A's next byte does not.
	if err = s.Put(ctx, "kept/during.jpg", make([]byte, 1)); err != nil {
		t.Fatalf("put that fits beside a stream: %v", err)
	}
	if _, err = pw.Write(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	_ = pw.Close()
	if err = <-streamed; !errors.Is(err, ErrStorageFull) {
		t.Fatalf("stream past the budget another write took: %v", err)
	}
	// A's failure removed its 9 bytes. Fill them, so the store sits at the
	// reserve: an existing key still reports ErrExists, which a restore run
	// again relies on, and deletes still work.
	if err = s.Put(ctx, "kept/fill.jpg", make([]byte, 9)); err != nil {
		t.Fatalf("put that fills the budget: %v", err)
	}
	if err = s.Put(ctx, "kept/more.jpg", make([]byte, 1)); !errors.Is(err, ErrStorageFull) {
		t.Fatalf("put at the reserve: %v", err)
	}
	if err = s.CreateExclusive(ctx, "kept/poster.jpg", bytes.NewReader(make([]byte, 64<<10)), ""); !errors.Is(err, ErrExists) {
		t.Fatalf("exclusive create of an existing key at the reserve: %v", err)
	}
	if n, err := s.Delete(ctx, []string{"kept/poster.jpg", "kept/during.jpg", "kept/fill.jpg"}); err != nil || n != 3 {
		t.Fatalf("delete while full: %d %v", n, err)
	}
}

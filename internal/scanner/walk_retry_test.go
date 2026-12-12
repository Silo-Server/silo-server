package scanner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

// Exercise both discovery pipelines with an instance-local reader: no global
// filesystem hooks or permission assumptions (the Docker tests run as root).
func TestWalkDirectoryReadRetries(t *testing.T) {
	for _, kind := range []string{"ebooks", "audiobooks", "movies"} {
		for _, outcome := range []string{"recovers", "exhausted", "read timeout", "canceled"} {
			t.Run(kind+"/"+outcome, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				child := filepath.Join(root, "Book")
				if err := os.Mkdir(child, 0o755); err != nil {
					t.Fatal(err)
				}
				ext := map[string]string{"ebooks": ".epub", "audiobooks": ".mp3", "movies": ".mkv"}[kind]
				file := filepath.Join(child, "media"+ext)
				if err := os.WriteFile(file, []byte("media"), 0o644); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				attempts := 0
				readDir := func(path string) ([]os.DirEntry, error) {
					if path == child {
						attempts++
						if outcome == "canceled" {
							cancel()
						}
						if outcome == "read timeout" {
							return nil, context.DeadlineExceeded
						}
						if outcome != "recovers" || attempts == 1 {
							return nil, errors.New("transient directory listing failure")
						}
					}
					return os.ReadDir(path)
				}
				var files, failures []string
				var err error
				if kind == "audiobooks" {
					scan := audiobookRootScan{root: root, libraryRoots: map[string]bool{root: true}, seenPaths: make(map[string]bool)}
					err = walkAudiobookDirectories(ctx, root, &scan, make(map[string]bool), nil, true, false, readDir)
					for path := range scan.seenPaths {
						files = append(files, path)
					}
					failures = scan.walkFailures
				} else {
					read := func(path string, _ int, _ func() error) ([]os.DirEntry, error) { return readDir(path) }
					err = walkLogicalTree(ctx, root, root, walkModeFor(kind), make(map[string]struct{}), nil, &files, &failures, nil, read)
				}
				if outcome == "canceled" {
					if !errors.Is(err, context.Canceled) || attempts != 1 || len(failures) != 0 {
						t.Fatalf("canceled walk: error=%v attempts=%d failures=%v; want cancellation, one attempt, no exhausted failure", err, attempts, failures)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if outcome == "recovers" {
					if !reflect.DeepEqual(files, []string{file}) || len(failures) != 0 || attempts != 2 {
						t.Fatalf("recovered walk: files=%v failures=%v attempts=%d; want the file, no failures, two attempts", files, failures, attempts)
					}
				} else if attempts != 3 || !reflect.DeepEqual(failures, []string{child}) || len(files) != 0 {
					t.Fatalf("exhausted walk: attempts=%d failures=%v files=%v; want three attempts, one failed path, no files", attempts, failures, files)
				}
			})
		}
	}
}

type retryWaitContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *retryWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestDirectoryReadCancellationInterruptsBackoff(t *testing.T) {
	t.Parallel()
	base, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := &retryWaitContext{Context: base, waiting: make(chan struct{})}
	result := make(chan error, 1)
	attempts := 0
	go func() {
		_, err := readDirectoryWithRetry(ctx, "/library", func(string) ([]os.DirEntry, error) {
			attempts++
			return nil, errors.New("listing failed")
		})
		result <- err
	}()
	select {
	case <-ctx.waiting:
		cancel()
	case <-time.After(time.Second):
		t.Fatal("reader did not enter cancellable backoff")
	}
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) || attempts != 1 {
			t.Fatalf("error=%v attempts=%d; want cancellation before another read", err, attempts)
		}
	case <-time.After(time.Second):
		t.Fatal("cancellation did not interrupt backoff")
	}
}

// A symlink alias that sorts first must keep its logical path even when a
// parallel worker claims the shared directory through the later path first.
func TestWalkSymlinkAliasKeepsDepthFirstPath(t *testing.T) {
	for _, names := range [][2]string{{"a", "z"}, {"\xd8ystein", "星"}} {
		t.Run(fspath.Display(fspath.Encode(names[0])), func(t *testing.T) {
			testWalkSymlinkAlias(t, names[0], names[1])
		})
	}
}

func testWalkSymlinkAlias(t *testing.T, first, second string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, second, "real")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"movie.mkv", "movie.nfo", "movie.bif"} {
		if err := os.WriteFile(filepath.Join(target, name), []byte("media"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(target, "movie.trickplay"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, first), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, first, "link")); err != nil {
		t.Fatal(err)
	}

	// Hold the first directory until the target has been listed, so
	// the later logical path wins the parallel claim.
	realListed := make(chan struct{})
	var once sync.Once
	readDir := func(path string, _ int, beforeMore func() error) ([]os.DirEntry, error) {
		switch path {
		case target:
			once.Do(func() { close(realListed) })
		case fspath.Encode(filepath.Join(root, first)):
			select {
			case <-realListed:
			case <-time.After(10 * time.Second):
				return nil, errors.New("target was never listed")
			}
		}
		return fspath.ReadDirBatched(path, 1, beforeMore)
	}
	var files, failures []string
	sidecars := newWalkSidecars()
	err = walkLogicalTree(context.Background(), root, root, walkModeVideo, make(map[string]struct{}), nil, &files, &failures, sidecars, readDir)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{fspath.Encode(filepath.Join(root, first, "link", "movie.mkv"))}
	if !reflect.DeepEqual(files, want) || len(failures) != 0 {
		t.Fatalf("files=%v failures=%v; want %v and no failures", files, failures, want)
	}
	winner := filepath.Dir(want[0])
	if got := sidecars.metadata[winner]; !reflect.DeepEqual(got, []string{"movie.nfo"}) {
		t.Fatalf("metadata sidecars under the winning alias: %v", got)
	}
	if got := sidecars.trickplay[winner]; !reflect.DeepEqual(got, []string{"movie.bif", "movie.trickplay", "movie.mkv"}) {
		t.Fatalf("trickplay sidecars and BIF owner under the winning alias: %v", got)
	}
	_, metadata := sidecars.metadata[target]
	_, trickplay := sidecars.trickplay[target]
	if metadata || trickplay {
		t.Fatalf("sidecars recorded the losing alias %s", target)
	}
}

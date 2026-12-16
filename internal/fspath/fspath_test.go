package fspath

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/mediacontainer"
)

func TestEncodePreservesPathStructure(t *testing.T) {
	dir := "/mnt/media/Takk for alt (2023)"
	raw := dir + "/Season 01/B\xe5rd.mkv"
	encoded := Encode(raw)
	if !strings.HasPrefix(encoded, dir+"/") {
		t.Fatalf("Encode(%q) = %q, lost the valid prefix", raw, encoded)
	}
	if got, want := filepath.Dir(encoded), dir+"/Season 01"; got != want {
		t.Fatalf("Dir = %q, want %q", got, want)
	}
	if got := filepath.Base(encoded); Decode(got) != "B\xe5rd.mkv" {
		t.Fatalf("Base = %q does not decode to the raw name", got)
	}
	if strings.Count(encoded, "/") != strings.Count(raw, "/") {
		t.Fatalf("Encode changed the number of separators: %q", encoded)
	}
}

func TestDisplayReadsEscapedBytesAsWindows1252(t *testing.T) {
	for raw, want := range map[string]string{
		"Takk for alt B\xe5rd Ylvis\xe5ker": "Takk for alt Bård Ylvisåker",
		"Caf\xe9 \x96 \x93Quoted\x94 \x80":  "Café – “Quoted” €",
		"undefined \x81 byte":               "undefined � byte",
		"already UTF-8 Bård":                "already UTF-8 Bård",
	} {
		if got := Display(Encode(raw)); got != want {
			t.Errorf("Display(Encode(%q)) = %q, want %q", raw, got, want)
		}
	}
}

func TestOSWrappersOpenEncodedPaths(t *testing.T) {
	dir := t.TempDir()
	rawDir := filepath.Join(dir, "S\xe6son 1")
	rawFile := filepath.Join(rawDir, "Episode B\xe5rd.mkv")
	if err := os.Mkdir(rawDir, 0o755); err != nil {
		t.Skipf("file system rejects non-UTF-8 names: %v", err)
	}
	if err := os.WriteFile(rawFile, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(rawFile, filepath.Join(dir, "link.mkv")); err != nil {
		t.Fatal(err)
	}

	entries, err := ReadDir(Encode(rawDir))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != Encode("Episode B\xe5rd.mkv") {
		t.Fatalf("ReadDir entries = %v, want the encoded name", entries)
	}
	info, err := entries[0].Info()
	if err != nil || info.Name() != entries[0].Name() {
		t.Fatalf("entry Info name = %v (%v), want %q", info, err, entries[0].Name())
	}

	encoded := filepath.Join(Encode(rawDir), entries[0].Name())
	if encoded != Encode(rawFile) {
		t.Fatalf("joined path %q, want %q", encoded, Encode(rawFile))
	}
	if info, err := Stat(encoded); err != nil || info.Name() != entries[0].Name() {
		t.Fatalf("Stat = %v, %v", info, err)
	}
	if _, err := Lstat(encoded); err != nil {
		t.Fatalf("Lstat: %v", err)
	}
	data, err := ReadFile(encoded)
	if err != nil || string(data) != "video" {
		t.Fatalf("ReadFile = %q, %v", data, err)
	}
	f, err := Open(encoded)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	opened, err := f.Stat()
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	lstat, _ := Lstat(encoded)
	if !SameFile(lstat, opened) || !SameFile(info, lstat) {
		t.Fatal("SameFile is false for the same file seen through Lstat, Open, and ReadDir")
	}
	if other, err := Stat(dir); err != nil || SameFile(lstat, other) {
		t.Fatalf("SameFile is true for a different file (%v)", err)
	}
	if target, err := Readlink(filepath.Join(dir, "link.mkv")); err != nil || target != encoded {
		t.Fatalf("Readlink = %q, %v; want %q", target, err, encoded)
	}
	resolved, err := EvalSymlinks(filepath.Join(dir, "link.mkv"))
	if err != nil || resolved != encoded {
		t.Fatalf("EvalSymlinks = %q, %v; want %q", resolved, err, encoded)
	}

	out, err := CommandContext(context.Background(), "cat", encoded).Output()
	if err != nil || !bytes.Equal(out, []byte("video")) {
		t.Fatalf("cat via CommandContext = %q, %v", out, err)
	}
}

// A wedged mount must not pin the callers: each returns when its own context
// ends, and callers for the same path share one blocked stat instead of
// stranding a goroutine per request.
func TestStatContextReturnsWhenContextEndsWhileStatBlocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var calls atomic.Int32
		orig := osStat
		osStat = func(name string) (os.FileInfo, error) {
			calls.Add(1)
			<-release
			return nil, os.ErrNotExist
		}
		defer func() { osStat = orig }()
		released := false
		defer func() {
			if !released {
				close(release)
			}
		}()

		const path = "/media/wedged/movie.mkv"
		first, cancelFirst := context.WithCancel(context.Background())
		defer cancelFirst()
		firstDone := make(chan error, 1)
		go func() {
			_, err := StatContext(first, path)
			firstDone <- err
		}()
		secondDone := make(chan error, 1)
		go func() {
			_, err := StatContext(context.Background(), path)
			secondDone <- err
		}()
		synctest.Wait()
		if n := calls.Load(); n != 1 {
			t.Fatalf("stat ran %d times for one path, want the callers to share one", n)
		}

		cancelFirst()
		synctest.Wait()
		select {
		case err := <-firstDone:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("StatContext error = %v, want context.Canceled", err)
			}
		default:
			t.Fatal("StatContext still waiting on the blocked stat after its context ended")
		}
		select {
		case err := <-secondDone:
			t.Fatalf("caller with a live context returned %v before the stat did", err)
		default:
		}

		close(release)
		released = true
		if err := <-secondDone; !os.IsNotExist(err) {
			t.Fatalf("shared StatContext result = %v, want the stat's not-exist error", err)
		}
	})
}

// Opens that do not return, on a hung mount or while macOS asks whether this
// program may read a network volume, outlast their callers, so other paths
// opened meanwhile, such as the folders of a node's changed path mappings,
// would each leave one more. An OpenLimit keeps at most its size: past that
// another path is refused at once, until an open returns. A full limit refuses
// no other caller: a node whose folder check has filled its own limit still
// opens a healthy file for a job.
func TestOpenLimitBoundsOpensThatDoNotReturn(t *testing.T) {
	const size = 4
	synctest.Test(t, func(t *testing.T) {
		movie := filepath.Join(t.TempDir(), "movie.mkv")
		if err := os.WriteFile(movie, []byte("movie"), 0o600); err != nil {
			t.Fatal(err)
		}
		release, _ := hangOpens(t)
		defer release()

		folders := NewOpenLimit(size)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		waits := make(chan error, size)
		for i := range size {
			go func() {
				_, err := folders.StatOpenContext(ctx, fmt.Sprintf("/media/hung/%d", i))
				waits <- err
			}()
		}
		time.Sleep(5 * time.Second) //nolint:forbidigo // synctest: advances the bubble's fake clock
		synctest.Wait()
		for range size {
			if err := <-waits; !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("caller of a hung open = %v, want its deadline", err)
			}
		}

		another := make(chan error, 1)
		go func() {
			_, err := folders.StatOpenContext(t.Context(), "/media/hung/another")
			another <- err
		}()
		synctest.Wait()
		select {
		case err := <-another:
			if !errors.Is(err, ErrOpensBusy) {
				t.Fatalf("open with %d hung = %v, want ErrOpensBusy", size, err)
			}
		default:
			t.Fatalf("open of another path waits behind %d hung opens, want it refused at once", size)
		}

		// The hung opens hold only their own limit's slots.
		if info, err := StatOpenContext(t.Context(), movie); err != nil || info.Size() != 5 {
			t.Fatalf("open outside the full limit = %v, %v; want the file", info, err)
		}
		if info, err := NewOpenLimit(size).StatOpenContext(t.Context(), movie); err != nil || info.Size() != 5 {
			t.Fatalf("open under another limit = %v, %v; want the file", info, err)
		}

		release()
		synctest.Wait()
		if _, err := folders.StatOpenContext(t.Context(), "/media/hung/another"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("open once the hung opens returned = %v, want the open's own error", err)
		}
	})
}

// Callers of one path share its open, so however many of them give up on a
// hung one, it holds one slot of their limit: a transcode node asked again
// and again for one file on a hung mount still opens other files for its
// jobs.
func TestOpenLimitChargesOneSlotForCallersOfOnePath(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		movie := filepath.Join(t.TempDir(), "movie.mkv")
		if err := os.WriteFile(movie, []byte("movie"), 0o600); err != nil {
			t.Fatal(err)
		}
		release, opens := hangOpens(t)
		defer release()

		jobs := NewOpenLimit(2)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		const requests = 8
		waits := make(chan error, requests)
		for range requests {
			go func() {
				_, err := jobs.StatOpenContext(ctx, "/media/hung/stuck.mkv")
				waits <- err
			}()
		}
		time.Sleep(5 * time.Second) //nolint:forbidigo // synctest: advances the bubble's fake clock
		synctest.Wait()
		for range requests {
			if err := <-waits; !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("caller of the hung open = %v, want its deadline", err)
			}
		}
		if n := opens.Load(); n != 1 {
			t.Fatalf("%d opens for %d callers of one path, want one shared", n, requests)
		}

		if info, err := jobs.StatOpenContext(t.Context(), movie); err != nil || info.Size() != 5 {
			t.Fatalf("open of a healthy file beside the hung one = %v, %v; want the file", info, err)
		}
		// The hung path holds exactly one slot: a second hung path takes the
		// other, and only then is the limit full.
		go func() { _, _ = jobs.StatOpenContext(context.Background(), "/media/hung/other.mkv") }()
		synctest.Wait()
		if _, err := jobs.StatOpenContext(t.Context(), movie); !errors.Is(err, ErrOpensBusy) {
			t.Fatalf("open with both slots held = %v, want ErrOpensBusy", err)
		}
	})
}

// hangOpens makes opens of paths under /media/hung/ wait until release, then
// fail as not found, and counts them.
func hangOpens(t *testing.T) (release func(), opens *atomic.Int32) {
	t.Helper()
	hung := make(chan struct{})
	opens = &atomic.Int32{}
	orig := osOpenFile
	osOpenFile = func(name string, flag int, perm os.FileMode) (*os.File, error) {
		if !strings.HasPrefix(name, "/media/hung/") {
			return orig(name, flag, perm)
		}
		opens.Add(1)
		<-hung
		return nil, os.ErrNotExist
	}
	t.Cleanup(func() { osOpenFile = orig })
	return sync.OnceFunc(func() { close(hung) }), opens
}

// A FIFO, which a file on a library mount can be replaced with, opens at
// once instead of waiting for a writer, and the stat describes it.
func TestStatOpenContextDoesNotWaitOnAFIFO(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "movie.mkv")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("Mkfifo unsupported: %v", err)
	}
	t.Cleanup(func() {
		// Answer an open that waits for a writer, if one does.
		if w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = w.Close()
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	info, err := StatOpenContext(ctx, fifo)
	if err != nil || info.Mode()&fs.ModeNamedPipe == 0 {
		t.Fatalf("StatOpenContext of a FIFO = %v, %v; want its named-pipe mode at once", info, err)
	}
}

// Cancel just after the entry check observes a live context, so completion
// and cancellation are both ready when StatContext starts waiting.
type cancelAfterErrCheckContext struct {
	context.Context //nolint:containedctx // Wrap a real context to cancel immediately after the entry check.
	cancel          context.CancelFunc
}

func (c *cancelAfterErrCheckContext) Err() error {
	err := c.Context.Err()
	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
	}
	return err
}

func TestStatContextPrefersCancellationToCompletedStat(t *testing.T) {
	const path = "/media/completed/movie.mkv"
	done := make(chan struct{})
	close(done)
	statCallsMu.Lock()
	statCalls[statCallKey{name: path}] = &statCall{done: done, err: os.ErrNotExist}
	statCallsMu.Unlock()
	t.Cleanup(func() {
		statCallsMu.Lock()
		delete(statCalls, statCallKey{name: path})
		statCallsMu.Unlock()
	})

	// Exercise both select branches without relying on scheduler timing.
	for range 64 {
		ctx, cancel := context.WithCancel(t.Context())
		_, err := StatContext(&cancelAfterErrCheckContext{Context: ctx, cancel: cancel}, path)
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("StatContext error = %v, want context.Canceled instead of the completed stat", err)
		}
	}
}

func TestFFConcatFileURLQuotesForFFconcat(t *testing.T) {
	tests := map[string]string{
		"/media/Movie (2020)/movie.mkv": `'file:/media/Movie (2020)/movie.mkv'`,
		"/media/It's/it's.mkv":          `'file:/media/It'\''s/it'\''s.mkv'`,
		`/media/a\b\'c.mkv`:             `'file:/media/a\b\'\''c.mkv'`,
		"/media/#1: what?.mkv":          `'file:/media/#1: what?.mkv'`,
		// An fspath-encoded name is written as its real bytes.
		Encode("/media/B\xe5rd.mkv"): "'file:/media/B\xe5rd.mkv'",
	}
	for input, want := range tests {
		got, err := FFConcatFileURL(input)
		if err != nil || got != want {
			t.Errorf("FFConcatFileURL(%q) = %q, %v; want %q", input, got, err, want)
		}
	}
	for _, input := range []string{"/media/a\nfile '/etc/passwd'.mkv", "/media/a\r.mkv", "/media/a\x00.mkv"} {
		if got, err := FFConcatFileURL(input); err == nil {
			t.Errorf("FFConcatFileURL(%q) = %q, want an error", input, got)
		}
	}
}

func TestCommandContextRestrictsLocalMediaInputs(t *testing.T) {
	wl := strings.Join(mediacontainer.Demuxers(), ",")
	localGuard := []string{"-protocol_whitelist", "file", "-format_whitelist", wl}

	cases := []struct {
		name   string
		binary string
		args   []string
		want   []string
	}{
		{
			name:   "ffmpeg local input",
			binary: "/usr/bin/ffmpeg",
			args:   []string{"-v", "error", "-i", "/library/movie.mkv", "-f", "null", "-"},
			want:   append(append([]string{"-v", "error"}, localGuard...), "-i", "/library/movie.mkv", "-f", "null", "-"),
		},
		{
			name:   "ffprobe positional input keeps leading flags first",
			binary: "/usr/bin/ffprobe",
			args:   []string{"-read_intervals", "0%1", "-v", "error", "-print_format", "json", "/library/movie.mkv"},
			want:   append(append([]string{"-read_intervals", "0%1", "-v", "error", "-print_format", "json"}, localGuard...), "/library/movie.mkv"),
		},
		{
			name:   "explicit format_whitelist is preserved without duplication",
			binary: "/usr/bin/ffmpeg",
			args:   []string{"-protocol_whitelist", "file", "-format_whitelist", "ass", "-i", "/library/sub.ass", "-f", "webvtt", "pipe:1"},
			want:   []string{"-protocol_whitelist", "file", "-format_whitelist", "ass", "-i", "/library/sub.ass", "-f", "webvtt", "pipe:1"},
		},
		{
			name:   "multi-input guards only unguarded local file",
			binary: "/usr/bin/ffmpeg",
			args:   []string{"-f", "lavfi", "-i", "color=c=black:s=16x16", "-i", "/library/movie.mkv", "-f", "null", "-"},
			want:   append(append([]string{"-f", "lavfi", "-i", "color=c=black:s=16x16"}, localGuard...), "-i", "/library/movie.mkv", "-f", "null", "-"),
		},
		{
			name:   "ffprobe option value without path is untouched",
			binary: "/usr/bin/ffprobe",
			args:   []string{"-v", "error"},
			want:   []string{"-v", "error"},
		},
		{
			name:   "pipe input is untouched",
			binary: "/usr/bin/ffmpeg",
			args:   []string{"-f", "concat", "-i", "pipe:0", "-f", "null", "-"},
			want:   []string{"-f", "concat", "-i", "pipe:0", "-f", "null", "-"},
		},
		{
			name:   "custom wrapper binary with -i is still guarded",
			binary: "/usr/local/bin/custom-transcoder",
			args:   []string{"-v", "error", "-i", "/library/movie.mkv", "-f", "null", "-"},
			want:   append(append([]string{"-v", "error"}, localGuard...), "-i", "/library/movie.mkv", "-f", "null", "-"),
		},
		{
			name:   "custom wrapper binary with ffprobe flags is still guarded",
			binary: "/usr/local/bin/custom-probe",
			args:   []string{"-v", "error", "-print_format", "json", "-show_format", "/library/movie.mkv"},
			want:   append(append([]string{"-v", "error", "-print_format", "json", "-show_format"}, localGuard...), "/library/movie.mkv"),
		},
		{
			name:   "non-ffmpeg binary is untouched",
			binary: "cat",
			args:   []string{"/library/movie.mkv"},
			want:   []string{"/library/movie.mkv"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := CommandContext(t.Context(), tc.binary, tc.args...)
			if !slices.Equal(cmd.Args[1:], tc.want) {
				t.Fatalf("argv =\n  %q\nwant:\n  %q", cmd.Args[1:], tc.want)
			}
			if cmd.Env != nil {
				t.Fatalf("local command unexpectedly rewrote Env")
			}
		})
	}
}

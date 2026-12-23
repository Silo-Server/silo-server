package fspath

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/Silo-Server/silo-server/internal/mediacontainer"
)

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

package blobstore

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// TestOpenRegularGuardsLikeComponentWalk reads every kind of entry a key can
// reach, once with openat2 and once with the component walk that kernels and
// containers without it use. Both must give the same answer, and openRegular
// itself must refuse whatever is not a regular file reached without a symlink.
func TestOpenRegularGuardsLikeComponentWalk(t *testing.T) {
	if !openat2Available() {
		t.Skip("openat2 is not available here, so there is only the component walk")
	}
	root, outside := t.TempDir(), t.TempDir()
	s, err := NewFilesystem(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err = s.Put(ctx, "dir/sub/image.webp", []byte("inside")); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(outside, "image.webp"), []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{
		"file-out":    filepath.Join(outside, "image.webp"),
		"file-in":     "dir/sub/image.webp",
		"dangling":    "nowhere",
		"loop":        "loop",
		"dir-out":     outside,
		"dir-in":      "dir",
		"dir/link-in": "sub",
	} {
		if err = os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err = unix.Mkfifo(filepath.Join(root, "dir", "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}

	available := openat2Available
	t.Cleanup(func() { openat2Available = available })
	for key, want := range map[string]error{
		"dir/sub/image.webp":       nil,
		"dir/sub/missing.webp":     ErrNotFound,
		"dir/missing/image.webp":   ErrNotFound,
		"dir/sub/image.webp/child": unix.ENOTDIR,
		"dir/sub":                  ErrNotFound,
		"dir/fifo":                 ErrNotFound,
		"file-out":                 ErrNotFound,
		"file-in":                  ErrNotFound,
		"dangling":                 ErrNotFound,
		"loop":                     ErrNotFound,
		"dir-out/image.webp":       ErrNotFound,
		"dir-in/sub/image.webp":    ErrNotFound,
		"dir/link-in/image.webp":   ErrNotFound,
	} {
		for name, flags := range map[string]uint64{"read": openToRead, "stat": openToStat} {
			file, _, err := s.openRegular(key, flags)
			if err == nil {
				_ = file.Close()
			}
			if (err == nil) != (want == nil) {
				t.Errorf("openRegular(%q) to %s = %v, want %v", key, name, err, want)
			}
		}
		for name, has := range map[string]bool{"openat2": true, "component walk": false} {
			openat2Available = func() bool { return has }
			if _, err := s.Stat(ctx, key); !errors.Is(err, want) {
				t.Errorf("Stat(%q) by %s = %v, want %v", key, name, err, want)
			}
			body, _, err := s.Get(ctx, key)
			if !errors.Is(err, want) {
				t.Errorf("Get(%q) by %s = %v, want %v", key, name, err, want)
			}
			if err != nil {
				continue
			}
			data, err := io.ReadAll(body)
			_ = body.Close()
			if err != nil || string(data) != "inside" {
				t.Errorf("Get(%q) by %s read %q, %v", key, name, data, err)
			}
		}
		openat2Available = available
	}
}

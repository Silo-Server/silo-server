//go:build linux

package fspath

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
)

// An NFS 3 client gives entry types with the first read of a directory, and
// with a later read only after more than eight lookups in the directory since
// the read before. A listing must be complete and right anyway, without looking
// up a large part of the directory.
func TestDirentReaderKeepsNFSTypesComing(t *testing.T) {
	dir := t.TempDir()
	const count = 6000
	for i := range count {
		path := filepath.Join(dir, fmt.Sprintf("Some Movie Title %04d (2001)", i))
		var err error
		switch i % 10 {
		case 0:
			err = os.WriteFile(path, nil, 0o600)
		case 1:
			err = os.Symlink("elsewhere", path)
		default:
			err = os.Mkdir(path, 0o700)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	gone, denied := "", ""
	// requests counts the lookups of entries that came without a type. The
	// client has the others cached.
	list := func() (listing []string, requests int, err error) {
		file, err := os.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = file.Close() }()
		reader := newDirReader(file)
		defer reader.close()
		reads, recent, typed := 0, 0, false
		reader.readDirent = func(buf []byte) (int, error) {
			n, err := readDirent(file, buf)
			if typed = reads == 0 || recent > 8; !typed {
				for rec := buf[:max(n, 0)]; len(rec) > 0; rec = rec[binary.NativeEndian.Uint16(rec[16:]):] {
					rec[18] = syscall.DT_UNKNOWN
				}
			}
			reads, recent = reads+1, 0
			return n, err
		}
		reader.lstatType = func(name string) (fs.FileMode, error) {
			recent++
			if !typed {
				requests++
			}
			switch name {
			case gone:
				return 0, syscall.ENOENT
			case denied:
				return 0, syscall.EIO
			}
			return lstatType(file, name)
		}
		for err == nil {
			var entries []os.DirEntry
			entries, err = reader.next(512)
			if len(entries) > 512 {
				t.Fatalf("a batch of 512 has %d entries", len(entries))
			}
			for _, entry := range entries {
				listing = append(listing, fs.FormatDirEntry(entry))
			}
		}
		slices.Sort(listing)
		return listing, requests, err
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	wantWithout := func(name string) (want []string) {
		for _, entry := range entries {
			if entry.Name() != name {
				want = append(want, fs.FormatDirEntry(entry))
			}
		}
		slices.Sort(want)
		return want
	}
	want := wantWithout("")
	got, requests, err := list()
	if !errors.Is(err, io.EOF) || !slices.Equal(got, want) {
		t.Fatalf("listing has %d entries, %v; want the %d entries os.ReadDir gives", len(got), err, len(want))
	}
	// Looking up every entry without a type asks for about half of them. A read
	// that returns only a few entries can make the next one come without types.
	if requests > count/5 {
		t.Errorf("asked the server for %d of %d entries", requests, count)
	}

	// Which entries were looked up depends on the file system's order.
	file, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	reader := newDirReader(file)
	defer reader.close()
	reads := 0
	reader.readDirent = func(buf []byte) (int, error) { reads++; return readDirent(file, buf) }
	var second string // an entry of the second read, all of which are looked up
	for reads < 2 {
		entries, err := reader.next(1)
		if err != nil {
			t.Fatal("the directory fits in one read", err)
		}
		second = entries[0].Name()
	}
	gone = second
	got, _, err = list()
	if want := wantWithout(gone); !errors.Is(err, io.EOF) || !slices.Equal(got, want) {
		t.Errorf("with an entry gone before its lookup: %d entries, %v; want %d", len(got), err, len(want))
	}
	gone, denied = "", second
	if _, _, err := list(); !errors.Is(err, syscall.EIO) {
		t.Errorf("with a lookup that fails: %v, want its error", err)
	}
}

// A mount that goes away during a listing can leave an empty directory at its
// path. The entries of the one being read must not pass for deleted.
func TestDirentReaderLooksUpEntriesInTheOpenDirectory(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "library")
	if err := os.MkdirAll(filepath.Join(dir, "Film (2020)"), 0o700); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	reader := newDirReader(file)
	defer reader.close()
	reader.readDirent = func(buf []byte) (int, error) {
		n, err := readDirent(file, buf)
		for rec := buf[:max(n, 0)]; len(rec) > 0; rec = rec[binary.NativeEndian.Uint16(rec[16:]):] {
			rec[18] = syscall.DT_UNKNOWN
		}
		return n, err
	}
	if err := errors.Join(os.Rename(dir, filepath.Join(parent, "elsewhere")), os.Mkdir(dir, 0o700)); err != nil {
		t.Fatal(err)
	}
	entries, err := reader.next(512)
	if err != nil || len(entries) != 1 || !entries[0].IsDir() {
		t.Fatalf("entries = %v, %v; want the folder of the library that was opened", entries, err)
	}
}

// A batch whose entries are all gone at their lookup isn't the end of the
// directory: one that is still there can follow.
func TestDirentReaderGoesOnAfterABatchOfGoneEntries(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a", "b", "c"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	file, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	reader := newDirReader(file)
	defer reader.close()
	reader.readDirent = func(buf []byte) (int, error) {
		n, err := readDirent(file, buf)
		for rec := buf[:max(n, 0)]; len(rec) > 0; rec = rec[binary.NativeEndian.Uint16(rec[16:]):] {
			rec[18] = syscall.DT_UNKNOWN
		}
		return n, err
	}
	lookups := 0
	reader.lstatType = func(string) (fs.FileMode, error) {
		if lookups++; lookups <= 2 {
			return 0, syscall.ENOENT
		}
		return fs.ModeDir, nil
	}
	gone, err := reader.next(2)
	if len(gone) != 0 || err != nil {
		t.Fatalf("a batch of two gone entries = %v, %v; want nothing and no error", gone, err)
	}
	if left, err := reader.next(2); len(left) != 1 || err != nil {
		t.Fatalf("the next batch = %v, %v; want the third entry", left, err)
	}
}

// A lookup of a mount point that does not answer blocks. A listing of the
// directory holding it must do without, also where entries come without a type.
func TestDirentReaderLooksUpNoOfflineEntry(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"Film (2020)", "hung"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	file, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	reader := newDirReader(file, "hung")
	defer reader.close()
	reader.readDirent = func(buf []byte) (int, error) {
		n, err := readDirent(file, buf)
		for rec := buf[:max(n, 0)]; len(rec) > 0; rec = rec[binary.NativeEndian.Uint16(rec[16:]):] {
			rec[18] = syscall.DT_UNKNOWN
		}
		return n, err
	}
	reader.lstatType = func(name string) (fs.FileMode, error) {
		if name == "hung" {
			t.Error("looked up the offline entry")
		}
		return lstatType(file, name)
	}
	entries, err := reader.next(512)
	if err != nil || len(entries) != 2 {
		t.Fatalf("entries = %v, %v; want both", entries, err)
	}
}

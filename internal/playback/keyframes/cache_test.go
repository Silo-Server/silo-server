package keyframes

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// A library replacement can preserve both size and modification time.
// Reusing the old Cues could make the playlist point at the wrong packets.
func TestLoadIgnoresPreviousIndexAfterReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "movie.mkv")
	stamp := time.Unix(1770000000, 0)
	replace := func(data []byte) {
		t.Helper()
		next := path + ".next"
		if err := os.WriteFile(next, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(next, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(next, path); err != nil {
			t.Fatal(err)
		}
	}
	contents := file(layout{})
	replace(contents)
	idx, err := Load(t.Context(), path)
	wantIndex(t, idx, err)
	if idx.File.Revision == "" {
		t.Skip("filesystem exposes no revision for same-size replacements")
	}
	replace(make([]byte, len(contents)))
	if _, err := Load(t.Context(), path); !errors.Is(err, ErrNoIndex) {
		t.Fatalf("replaced file reused old cues: %v", err)
	}
	Reject(idx.File)
	replace(contents)
	idx, err = Load(t.Context(), path)
	wantIndex(t, idx, err)
}

type readerAtFunc func(p []byte, off int64) (int, error)

func (f readerAtFunc) ReadAt(p []byte, off int64) (int, error) { return f(p, off) }

// A relayed read cut mid-transfer fails with an end-of-file error inside a
// path error. That is a failed read, not a file too short to be Matroska: it
// stays transient, so Load does not cache it as a lasting missing index.
func TestACutReadIsNotAShortFile(t *testing.T) {
	cut := readerAtFunc(func([]byte, int64) (int, error) {
		return 0, &fs.PathError{Op: "read", Path: "source", Err: io.ErrUnexpectedEOF}
	})
	if _, err := readPlanIndex(t.Context(), cut, 1<<20); err == nil || !transient(err) {
		t.Fatalf("err = %v, want the read error", err)
	}
	// The same for a read that delivered part of a header before it failed.
	partial := readerAtFunc(func(p []byte, _ int64) (int, error) {
		return copy(p, []byte{0x1A, 0x45}), &fs.PathError{Op: "read", Path: "source", Err: io.EOF}
	})
	if _, err := readPlanIndex(t.Context(), partial, 1<<20); err == nil || !transient(err) {
		t.Fatalf("partial read err = %v, want the read error", err)
	}
	// And for a read that fails inside the segment, after both headers.
	ebml := el(idEBML)
	data := append(ebml, el(idSegment, make([]byte, 64))...)
	inSegment := readerAtFunc(func(p []byte, off int64) (int, error) {
		if off > int64(len(ebml)) {
			return 0, &fs.PathError{Op: "read", Path: "source", Err: io.EOF}
		}
		return bytes.NewReader(data).ReadAt(p, off)
	})
	if _, err := readPlanIndex(t.Context(), inSegment, int64(len(data))); err == nil || !transient(err) {
		t.Fatalf("segment read err = %v, want the read error", err)
	}
}

// A file a playback rejected isn't planned from again until it changes.
func TestRejectHoldsUntilTheFileChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rejected.mkv")
	if err := os.WriteFile(path, file(layout{}), 0o644); err != nil {
		t.Fatal(err)
	}
	stamp := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	got, err := Load(t.Context(), path)
	wantIndex(t, got, err)

	Reject(got.File)
	if _, err := Load(t.Context(), path); !errors.Is(err, ErrIncompleteIndex) || !errors.Is(err, ErrNoIndex) {
		t.Fatalf("after Reject err = %v, want ErrIncompleteIndex (an ErrNoIndex)", err)
	}

	// A Load that read the file before the Reject and stores after it
	// doesn't undo it.
	if _, err := storeFirst(got.File, got, nil); !errors.Is(err, ErrIncompleteIndex) {
		t.Fatalf("a late load's store err = %v, want the rejection kept", err)
	}

	// Evicting the results doesn't forget the rejection.
	for i := range maxCachedFiles + 1 {
		storeFirst(Version{Path: filepath.Join("evict", strconv.Itoa(i))}, Index{}, ErrNoIndex)
	}
	if _, err := Load(t.Context(), path); !errors.Is(err, ErrIncompleteIndex) {
		t.Fatalf("after evictions err = %v, want the rejection kept", err)
	}

	later := stamp.Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	rejected := got.File
	got, err = Load(t.Context(), path)
	wantIndex(t, got, err)

	// A late rejection of the old version, from a playback that read the
	// file before it changed, leaves the new version alone.
	Reject(rejected)
	got, err = Load(t.Context(), path)
	wantIndex(t, got, err)
}

func TestLookupCachedZeroIOAndRespectsRevisionAndReject(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cached.mkv")
	if err := os.WriteFile(path, file(layout{}), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := LookupCached(path, "missing-rev"); ok {
		t.Fatal("cold cache unexpectedly hit")
	}
	loaded, err := Load(t.Context(), path)
	wantIndex(t, loaded, err)
	if loaded.File.Revision == "" {
		t.Skip("filesystem exposes no revision")
	}
	if hit, ok := LookupCached(path, loaded.File.Revision); !ok || len(hit.Keyframes) != len(loaded.Keyframes) {
		t.Fatalf("warm LookupCached = (%d keys, %v), want (%d keys, true)", len(hit.Keyframes), ok, len(loaded.Keyframes))
	}
	if _, ok := LookupCached(path, loaded.File.Revision+"-other"); ok {
		t.Fatal("LookupCached matched a different revision")
	}
	Reject(loaded.File)
	if _, ok := LookupCached(path, loaded.File.Revision); ok {
		t.Fatal("LookupCached returned a rejected file version")
	}
}

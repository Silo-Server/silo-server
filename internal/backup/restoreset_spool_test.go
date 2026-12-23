package backup

import (
	"archive/tar"
	"io"
	"path/filepath"
	"testing"
)

// TestDocumentSpool: a restore set's documents leave memory while the set is
// built, and a temporary directory that cannot hold them does not lose them.
func TestDocumentSpool(t *testing.T) {
	docs := []string{`{"a":1}`, "", `{"b":[1,2,3]}`}
	check := func(t *testing.T, inMemory ...bool) {
		t.Helper()
		var b restoreSetBuild
		defer b.spool.close()
		for _, d := range docs {
			b.addFile("users/1.json", []byte(d))
		}
		for i, d := range b.docs {
			got, err := io.ReadAll(b.spool.open(d))
			if err != nil || string(got) != docs[i] || d.file.Size != int64(len(docs[i])) {
				t.Fatalf("document %d = %q (size %d), %v; want %q", i, got, d.file.Size, err, docs[i])
			}
			if (d.data != nil) != inMemory[i] {
				t.Fatalf("document %d held in memory = %v, want %v", i, d.data != nil, inMemory[i])
			}
		}
	}
	// roomFor lets the temporary directory take n documents.
	roomFor := func(t *testing.T, n int) {
		previous := spoolSpace
		t.Cleanup(func() { spoolSpace = previous })
		spoolSpace = func(string, int64) error {
			if n--; n < 0 {
				return ErrNotEnoughTempSpace
			}
			return nil
		}
	}
	t.Run("on disk", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("TMPDIR", dir)
		roomFor(t, len(docs))
		check(t, false, false, false)
		if left, _ := filepath.Glob(filepath.Join(dir, "*")); len(left) != 0 {
			t.Fatalf("the spool left %v", left)
		}
	})
	t.Run("no temporary directory", func(t *testing.T) {
		t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
		check(t, true, true, true)
	})
	t.Run("disk nearly full", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())
		roomFor(t, 1)
		check(t, false, true, true)
	})
}

// TestSpooledDocumentChanged: a document altered in the temporary directory
// after the index took its digest fails the backup. A restore would refuse
// the set.
func TestSpooledDocumentChanged(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	previous := spoolSpace
	t.Cleanup(func() { spoolSpace = previous })
	spoolSpace = func(string, int64) error { return nil }
	var b restoreSetBuild
	defer b.spool.close()
	b.addFile("users/1.json", []byte(`{"a":1}`))
	b.addFile("users/2.json", []byte(`{"b":2}`))
	write := func() error { return b.writeSnapshotPart(t.Context(), tar.NewWriter(io.Discard), nil) }
	if err := write(); err != nil {
		t.Fatalf("writing unchanged documents: %v", err)
	}
	if _, err := b.spool.file.WriteAt([]byte("3"), b.docs[1].offset+5); err != nil {
		t.Fatal(err)
	}
	if err := write(); err == nil {
		t.Fatal("a document that changed on disk was written")
	}
}

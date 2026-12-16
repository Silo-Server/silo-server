package siloffmpeg

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

type entry struct {
	name     string
	typeflag byte
	body     string
	linkname string
}

func archive(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Typeflag: e.typeflag, Mode: 0o755, Size: int64(len(e.body)), Linkname: e.linkname}
		if e.typeflag != tar.TypeReg {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.body)); err != nil && e.typeflag == tar.TypeReg {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sha(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// The node runs whatever Fetch leaves in its folder, so only the pinned
// archive may land there, and nothing in it may write outside that folder.
func TestFetchUnpacksOnlyThePinnedArchiveInsideDst(t *testing.T) {
	good := archive(t,
		entry{name: "silo-ffmpeg/", typeflag: tar.TypeDir},
		entry{name: "silo-ffmpeg/bin/ffmpeg", typeflag: tar.TypeReg, body: "binary"},
		entry{name: "silo-ffmpeg/lib/libx264.dylib", typeflag: tar.TypeReg, body: "lib"},
	)
	cases := []struct {
		name    string
		archive []byte
		sha     string
		wantErr bool
	}{
		{name: "pinned archive", archive: good, sha: sha(good)},
		{name: "wrong hash", archive: good, sha: sha([]byte("other")), wantErr: true},
		{name: "path outside", archive: archive(t, entry{name: "silo-ffmpeg/../escape", typeflag: tar.TypeReg, body: "x"}), wantErr: true},
		{name: "other top folder", archive: archive(t, entry{name: "other/bin/ffmpeg", typeflag: tar.TypeReg, body: "x"}), wantErr: true},
		{name: "symlink", archive: archive(t, entry{name: "silo-ffmpeg/lib/link", typeflag: tar.TypeSymlink, linkname: "/etc"}), wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.sha == "" {
				tc.sha = sha(tc.archive)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(tc.archive)
			}))
			defer srv.Close()
			parent := t.TempDir()
			dst := filepath.Join(parent, "ffmpeg")
			err := Fetch(context.Background(), srv.Client(), srv.URL, tc.sha, dst)
			if tc.wantErr {
				if err == nil {
					t.Fatal("Fetch succeeded, want an error")
				}
				if _, statErr := os.Stat(dst); !os.IsNotExist(statErr) {
					t.Fatalf("Fetch left %s behind after an error", dst)
				}
				if _, statErr := os.Stat(filepath.Join(parent, "escape")); !os.IsNotExist(statErr) {
					t.Fatal("Fetch wrote outside dst")
				}
				return
			}
			if err != nil {
				t.Fatalf("Fetch: %v", err)
			}
			got, err := os.ReadFile(filepath.Join(dst, "bin", "ffmpeg"))
			if err != nil || string(got) != "binary" {
				t.Fatalf("bin/ffmpeg = %q, %v", got, err)
			}
			if entries, _ := os.ReadDir(parent); len(entries) != 1 {
				t.Fatalf("Fetch left %d entries in the parent folder, want only dst", len(entries))
			}
		})
	}
}

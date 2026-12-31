package profileavatar

import (
	"bytes"
	"io/fs"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkurl"
)

type countingFS struct {
	fs.FS
	opens atomic.Int32
}

func (c *countingFS) Open(name string) (fs.File, error) {
	c.opens.Add(1)
	return c.FS.Open(name)
}

func TestPresetImagesLazyHashing(t *testing.T) {
	raw := []byte("fake-png-bytes")
	cfs := &countingFS{
		FS: fstest.MapFS{
			"profile-avatars/farm-cow.png": &fstest.MapFile{Data: raw},
		},
	}
	signer := artworkurl.NewPresetAvatarSigner("test-secret", time.Hour)

	p := NewPresetImages(cfs, signer)
	if cfs.opens.Load() != 0 {
		t.Fatalf("NewPresetImages opened %d files at startup, want 0", cfs.opens.Load())
	}

	// Missing preset returns "" and caches the miss.
	if got := p.URL("farm-hen"); got != "" {
		t.Fatalf("missing preset URL = %q, want empty", got)
	}
	if opensAfterMiss := cfs.opens.Load(); opensAfterMiss != 1 {
		t.Fatalf("opens after miss = %d, want 1", opensAfterMiss)
	}
	if got := p.URL("farm-hen"); got != "" {
		t.Fatalf("repeated missing preset URL = %q, want empty", got)
	}
	if cfs.opens.Load() != 1 {
		t.Fatalf("repeated miss re-opened fs: opens = %d, want 1", cfs.opens.Load())
	}

	// Present preset hashes once and serves signed Open().
	link := p.URL(PresetPrefix + "farm-cow")
	if link == "" {
		t.Fatal("expected non-empty signed URL for farm-cow")
	}
	if cfs.opens.Load() != 2 {
		t.Fatalf("opens after first farm-cow URL = %d, want 2", cfs.opens.Load())
	}
	if link2 := p.URL("farm-cow"); link2 == "" {
		t.Fatal("expected cached signed URL for farm-cow")
	}
	if cfs.opens.Load() != 2 {
		t.Fatalf("cached farm-cow URL re-hashed file: opens = %d, want 2", cfs.opens.Load())
	}

	u, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	key := strings.TrimPrefix(u.Path, "/api/v2/profile-avatars/")
	exp, err := strconv.ParseInt(u.Query().Get("exp"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := p.Open(key, exp, u.Query().Get("sig"), time.Now())
	if !ok || !bytes.Equal(got, raw) {
		t.Fatalf("Open() = (%q, %v), want (%q, true)", got, ok, raw)
	}
}

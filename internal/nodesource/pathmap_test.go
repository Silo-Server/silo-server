package nodesource

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

func TestMapPath(t *testing.T) {
	mappings := []PathMapping{
		{ServerPath: "/mnt/media", NodePath: "/Volumes/media"},
		{ServerPath: "/mnt/media/tv", NodePath: "/Volumes/tv"},
	}
	for _, tc := range []struct{ path, want string }{
		{"/mnt/media/Movies/a.mkv", "/Volumes/media/Movies/a.mkv"},
		// The longest folder wins, whatever the order.
		{"/mnt/media/tv/Show/s01e01.mkv", "/Volumes/tv/Show/s01e01.mkv"},
		// A folder covers only itself and what is under it.
		{"/mnt/media2/a.mkv", "/mnt/media2/a.mkv"},
		{"/srv/other/a.mkv", "/srv/other/a.mkv"},
	} {
		if got := MapPath(tc.path, mappings); got != tc.want {
			t.Errorf("MapPath(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}

// fspath reserves U+10FE80 to U+10FEFF for bytes that are not UTF-8 and
// escapes one that is really in a name, so a mapping path holding one would
// miss its folder's catalog path or decode to other bytes on the node. Such a
// name still maps below a mapping, to its own bytes.
func TestPathMappingsAndFspathReservedCodePoints(t *testing.T) {
	const reserved = "\U0010FE80"
	for _, m := range []PathMapping{
		{ServerPath: "/mnt/media/" + reserved, NodePath: "/Volumes/media"},
		{ServerPath: "/mnt/media", NodePath: "/Volumes/" + reserved},
	} {
		if err := ValidatePathMappings([]PathMapping{m}); err == nil {
			t.Errorf("ValidatePathMappings(%+v) = nil, want a refusal", m)
		}
	}

	mappings := []PathMapping{{ServerPath: "/mnt/media", NodePath: "/Volumes/media"}}
	if err := ValidatePathMappings(mappings); err != nil {
		t.Fatal(err)
	}
	catalog := fspath.Encode("/mnt/media/" + reserved + " Show/s01e01.mkv")
	if got, want := fspath.Decode(MapPath(catalog, mappings)), "/Volumes/media/"+reserved+" Show/s01e01.mkv"; got != want {
		t.Fatalf("node opens %q, want %q", got, want)
	}
}

// A mapped source opens where the mapping places it, keeps renewing against
// the core's path, and names both paths when the mapped file is missing.
func TestOpenerReadsAMappedPath(t *testing.T) {
	local := writeSource(t, "movie.mkv", "movie")
	const serverDir = "/srv/library"
	mappings := []PathMapping{{ServerPath: serverDir, NodePath: filepath.Dir(local)}}
	synctest.Test(t, func(t *testing.T) {
		core := approvedCore(t, local)
		core.answer.Path = serverDir + "/movie.mkv"
		opener := quietOpener(core.open)
		opener.SetAccess(func() Access { return Access{Mode: ModeLocal, PathMappings: mappings} })
		defer func() { _ = opener.Close() }()

		source, err := opener.Open(t.Context(), "dispatched")
		if err != nil {
			t.Fatal(err)
		}
		if source.Input() != local {
			t.Fatalf("input = %q, want %q", source.Input(), local)
		}
		time.Sleep(RenewInterval + time.Second) //nolint:forbidigo // synctest: advances the bubble's fake clock
		synctest.Wait()
		if source.Err() != nil || core.callCount() != 2 {
			t.Fatalf("after a renewal: err %v, %d open calls, want 2", source.Err(), core.callCount())
		}

		core.answer.Path = serverDir + "/missing.mkv"
		_, err = opener.Open(t.Context(), "dispatched")
		if mismatch, ok := errors.AsType[*MountMismatchError](err); !ok || mismatch.NodePath != filepath.Join(filepath.Dir(local), "missing.mkv") {
			t.Fatalf("missing on the share: %v", err)
		}

		// A file the node sees but may not read is refused at open, before
		// FFmpeg or a Go reader blocks or fails on it.
		if os.Geteuid() == 0 {
			return // root opens it anyway
		}
		if err := os.WriteFile(filepath.Join(filepath.Dir(local), "locked.mkv"), []byte("movie"), 0o000); err != nil {
			t.Fatal(err)
		}
		core.answer.Path = serverDir + "/locked.mkv"
		_, err = opener.Open(t.Context(), "dispatched")
		if !errors.Is(err, ErrMountMismatch) || !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("unreadable on the share: %v", err)
		}
	})
}

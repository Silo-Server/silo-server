package librarymonitor

import (
	"context"
	"os"
	"path/filepath"

	"slices"
	"testing"
	"time"
)

func TestWalkTreeDoesNotFollowSymlinksOntoNetworkMounts(t *testing.T) {
	root := t.TempDir()
	share := t.TempDir()
	mkdirs(t, root, "Local")
	mkdirs(t, share, "Movie", "Movie/Extras")
	if err := os.Symlink(filepath.Join(share, "Movie"), filepath.Join(root, "Linked Movie")); err != nil {
		t.Fatal(err)
	}
	physicalShare, err := filepath.EvalSymlinks(share)
	if err != nil {
		t.Fatal(err)
	}
	walkMounts.mu.Lock()
	walkMounts.skips = map[string]bool{share: true, physicalShare: true}
	walkMounts.at = time.Now().Add(time.Hour)
	walkMounts.mu.Unlock()
	t.Cleanup(func() {
		walkMounts.mu.Lock()
		walkMounts.skips = nil
		walkMounts.mu.Unlock()
	})

	ctx, skipped := withSkippedPaths(context.Background())
	var entered []string
	err = walkTree(ctx, root, walkVisitor{enter: func(dir string, _ bool) (bool, error) {
		entered = append(entered, rel(t, root, dir))
		return true, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{".", "Local"}; !slices.Equal(entered, want) {
		t.Fatalf("walk entered %v, want %v", entered, want)
	}
	if got, want := firstList(skipped.lists()), []string{filepath.Join(root, "Linked Movie")}; !slices.Equal(got, want) {
		t.Fatalf("reported network links %v, want %v", got, want)
	}
}

func TestOnUnsupportedMountUsesTheMountThatHoldsThePath(t *testing.T) {
	mounts := map[string]bool{"/": false, "/srv/nas": true, "/srv/nas/disk": false}
	cases := map[string]bool{
		"/srv/nas":               true,
		"/srv/nas/Movies/A":      true,
		"/srv/nas/disk":          false,
		"/srv/nas/disk/Movies/A": false,
		"/srv/nasty":             false,
		"/media/Movies":          false,
	}
	for path, want := range cases {
		if got := onUnsupportedMount(mounts, path); got != want {
			t.Errorf("onUnsupportedMount(%q) = %v, want %v", path, got, want)
		}
	}
}

func firstList(first, _ []string) []string { return first }

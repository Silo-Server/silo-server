package scanignore

import (
	"io/fs"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// Deleting a library reads the surviving library's rules. On a hung mount
// that must end, and must not wait again for every title folder.
func TestFileFilterGivesUpOnHungDirectory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mounted := make(chan struct{})
		var reads atomic.Int32
		hung := func(dir string) ([]fs.DirEntry, error) {
			if strings.HasPrefix(dir, "/media/") {
				reads.Add(1)
				<-mounted
			}
			return nil, nil
		}
		filter := make(FileFilter)
		for _, file := range []string{"/media/A/a.mkv", "/media/A/CD2/a.mkv", "/media/B/b.mkv"} {
			if _, err := filter.fileIgnored(t.Context(), file, "/media", hung); err == nil {
				t.Errorf("%s: hung directory reported as readable", file)
			}
		}
		if ignored, err := filter.fileIgnored(t.Context(), "/local/c.mkv", "/local", hung); err != nil || ignored {
			t.Errorf("file in a healthy root: ignored %v, %v", ignored, err)
		}
		if n := reads.Load(); n != 1 {
			t.Errorf("waited for %d hung directories, want one", n)
		}
		close(mounted)
	})
}

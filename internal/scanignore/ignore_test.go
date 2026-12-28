package scanignore

import (
	"io/fs"
	"testing"
	"testing/synctest"
)

// Deleting a library reads the surviving library's rules. On a hung mount
// that must end, and must not wait again for every file below it.
func TestFileFilterGivesUpOnHungDirectory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mounted := make(chan struct{})
		reads := 0
		hung := func(dir string) ([]fs.DirEntry, error) {
			if dir == "/media/nas" {
				reads++
				<-mounted
			}
			return nil, nil
		}
		filter := make(FileFilter)
		for _, file := range []string{"/media/nas/A/a.mkv", "/media/nas/B/b.mkv"} {
			if _, err := filter.fileIgnored(t.Context(), file, "/media", hung); err == nil {
				t.Errorf("%s: hung directory reported as readable", file)
			}
		}
		if ignored, err := filter.fileIgnored(t.Context(), "/media/local/c.mkv", "/media", hung); err != nil || ignored {
			t.Errorf("file beside the hung mount: ignored %v, %v", ignored, err)
		}
		if reads != 1 {
			t.Errorf("read the hung directory %d times, want once", reads)
		}
		close(mounted)
	})
}

package trickplay

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/pathscope"
)

// A seek preview beside a healthy video can be a link into a library root on a
// hung mount, where reading it blocks the scan for good, and a mount that
// answers with an error would pass for a changed preview. A test cannot hang a
// mount, so the preview changes while its directory counts as offline: a check
// that reads it records the change.
func TestSidecarCheckLeavesOutOfflineLinksDB(t *testing.T) {
	for _, tc := range []struct{ name, link, target string }{
		{name: "folder", link: "Movie.trickplay", target: "Movie.trickplay"},
		{name: "resolution folder", link: "Movie.trickplay/320 - 10x10", target: "Movie.trickplay/320 - 10x10"},
		{name: "sheet", link: "Movie.trickplay/320 - 10x10/0.jpg", target: "Movie.trickplay/320 - 10x10/0.jpg"},
		{name: "BIF", link: "Movie-320-10.bif", target: "Movie-320-10.bif"},
	} {
		for _, relative := range []bool{false, true} {
			name := tc.name
			if relative {
				name += ", relative link in a linked library"
			}
			t.Run(name, func(t *testing.T) {
				outer := t.TempDir()
				archive, title := filepath.Join(outer, "archive"), filepath.Join(outer, "films", "Movie")
				sheet := filepath.Join(archive, tc.target)
				if filepath.Ext(sheet) != ".jpg" && filepath.Ext(sheet) != ".bif" {
					sheet = filepath.Join(archive, "Movie.trickplay", "320 - 10x10", "0.jpg")
				}
				link := filepath.Join(title, tc.link)
				entry, _, _ := strings.Cut(tc.link, "/")
				for _, dir := range []string{filepath.Dir(sheet), filepath.Dir(link)} {
					if err := os.MkdirAll(dir, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				write := func(data string) {
					t.Helper()
					if err := os.WriteFile(sheet, []byte(data), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				write("sheet")
				target := filepath.Join(archive, tc.target)
				dir := title
				if relative {
					var err error
					if target, err = filepath.Rel(filepath.Dir(link), target); err != nil {
						t.Fatal(err)
					}
					library := filepath.Join(t.TempDir(), "library")
					if err := os.Symlink(filepath.Dir(title), library); err != nil {
						t.Fatal(err)
					}
					dir = filepath.Join(library, "Movie")
				}
				if err := os.Symlink(target, link); err != nil {
					t.Fatal(err)
				}

				f := newFixture(t)
				folder := f.library(t, "movies", true)
				file := f.file(t, folder, "Movie")
				f.exec(t, `UPDATE public.media_files SET file_path = $2 WHERE id = $1`, file, filepath.Join(dir, "Movie.mkv"))
				f.reconcile(t)
				s := testService(newFakeQueue(), &fakeStore{}, &fakeExtractor{}, nil)
				s.repo = f.repo
				listing := map[string][]string{dir: {"Movie.mkv", entry}}
				observed := func() string {
					t.Helper()
					var fp string
					if err := f.pool.QueryRow(t.Context(), `SELECT COALESCE(observed_sidecar_fp, '') FROM public.media_file_trickplay WHERE media_file_id = $1`, file).Scan(&fp); err != nil {
						t.Fatal(err)
					}
					return fp
				}
				requeues := func() bool {
					select {
					case <-s.reconcile:
						return true
					default:
						return false
					}
				}

				if err := s.CheckSidecars(t.Context(), folder, listing); err != nil {
					t.Fatal(err)
				}
				seen := observed()
				if seen == "" || !requeues() {
					t.Fatalf("observed %q, want the preview recorded and a reconcile", seen)
				}

				write("another sheet")
				if err := s.CheckSidecars(pathscope.WithOffline(t.Context(), []string{archive}), folder, listing); err != nil {
					t.Fatal(err)
				}
				if got := observed(); got != seen || requeues() {
					t.Errorf("check read the offline directory: observed %q, want %q and no reconcile", got, seen)
				}

				// Another directory being offline changes nothing for this video.
				if err := s.CheckSidecars(pathscope.WithOffline(t.Context(), []string{archive + "2"}), folder, listing); err != nil {
					t.Fatal(err)
				}
				if got := observed(); got == seen || got == "" || !requeues() {
					t.Errorf("observed %q once the directory answers, want the change recorded", got)
				}
			})
		}
	}
}

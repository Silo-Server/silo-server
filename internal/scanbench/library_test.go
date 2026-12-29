package scanbench

import (
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Both sides of a comparison generate their own titles and must get the same
// ones, and no two titles may collide or a correct match would look wrong.
func TestGeneratedLibraryIsReproducible(t *testing.T) {
	clips := &clipSet{images: map[string][]byte{}}
	cfg := LibraryConfig{Movies: 2_000, Episodes: 3_000, Seed: 7, LargeTails: true}
	for _, kind := range []string{kindMovies, kindSeries} {
		var sums [2]uint64
		for run := range sums {
			l := &Library{Kind: kind, Config: cfg, clips: clips}
			hash := fnv.New64a()
			paths, names, videos := make(map[string]bool), make(map[string]bool), 0
			if err := l.eachTitle(func(title libraryTitle) error {
				if names[title.Title] {
					return fmt.Errorf("two titles are called %q", title.Title)
				}
				names[title.Title] = true
				for _, f := range title.Files {
					if paths[f.Path] {
						return fmt.Errorf("two files at %s", f.Path)
					}
					paths[f.Path] = true
					if f.Catalog {
						videos++
					}
					_, _ = fmt.Fprintf(hash, "%s %s %x\n", f.Path, f.Clip, f.Data)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if kind == kindSeries && videos != cfg.Episodes {
				t.Errorf("generated %d episode files, want %d", videos, cfg.Episodes)
			}
			sums[run] = hash.Sum64()
		}
		if sums[0] != sums[1] {
			t.Errorf("%s: two runs generated different libraries", kind)
		}
		// A kept library is reused as long as its version is the same.
		if want := map[string]uint64{kindMovies: 5744296706736274519, kindSeries: 14116545690586463635}[kind]; libraryVersion != 3 || sums[0] != want {
			t.Errorf("%s: version %d generates %d, want %d: raise libraryVersion and record both here", kind, libraryVersion, sums[0], want)
		}
	}
}

// Silo matches root folders side by side, so a pass over several needs titles in
// each, and none outside.
func TestLibraryFillsEveryRootFolder(t *testing.T) {
	for _, kind := range []string{kindMovies, kindSeries} {
		l := &Library{Kind: kind, View: "/media", Config: LibraryConfig{Movies: 200, Episodes: 400, Seed: 7, Folders: 4}, clips: &clipSet{}}
		files := make(map[string]int)
		if err := l.eachTitle(func(title libraryTitle) error {
			for _, f := range title.Files {
				if !strings.HasPrefix(f.Path, title.Folder) {
					return fmt.Errorf("%s lies outside its title's folder %s", f.Path, title.Folder)
				}
				root, _, _ := strings.Cut(f.Path, "/")
				files["/media/"+root]++
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, root := range l.Roots() {
			if files[root] == 0 {
				t.Errorf("%s: nothing in %s", kind, root)
			}
			delete(files, root)
		}
		if len(files) > 0 {
			t.Errorf("%s: files outside the root folders: %v", kind, files)
		}
	}
}

// Every run shares the kept library, so one that replaced a file must leave the
// original behind for the next.
func TestLibraryBringsReplacedFilesBack(t *testing.T) {
	l := &Library{Root: filepath.Join(t.TempDir(), kindMovies)}
	old, better := libraryFile{Path: "Film/old.mkv", Data: []byte("old")}, libraryFile{Path: "Film/better.mkv", Data: []byte("better")}
	if err := l.write([]libraryFile{old}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(l.takeAway(old), l.addFiles(libraryTitle{}, []libraryFile{better})); err != nil {
		t.Fatal(err)
	}
	if err := l.removeAdded(); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(filepath.Join(l.Root, "Film"))
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(l.Root, "Film", "old.mkv"))
	if err != nil || string(data) != "old" || len(files) != 1 {
		t.Errorf("the folder holds %v with %q in the old file (%v), want only the old file", files, data, err)
	}
}

package metadata_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
)

// An admin finds each disc and each other video file a scan left out because of
// its type, apart from the skipped roots, until the files are gone. Files a
// scan ignores for another reason aren't listed.
func TestScanListsFilesSkippedForTheirTypeDB(t *testing.T) {
	h := newIngestHarness(t, &stubTMDB{})
	library := h.movieLibrary(t, filepath.Join(t.TempDir(), "Movies"))
	root := library.Paths[0]
	for _, name := range []string{
		"Copper Lantern (1998)/VIDEO_TS/VIDEO_TS.VOB",
		"Copper Lantern (1998)/VIDEO_TS/VTS_01_1.VOB",
		"Copper Lantern (1998)/VIDEO_TS/VTS_01_0.IFO",
		"Glass Harbor (2004)/BDMV/STREAM/00000.m2ts",
		// The movie's own folder is a skipped root too: it has no provider ID.
		"Paper Comet (2011)/Paper Comet (2011).mkv",
		"Paper Comet (2011)/Paper Comet (2011).iso",
		"Paper Comet (2011)/._Paper Comet (2011).iso",
		"Paper Comet (2011)/Paper Comet (2011).srt",
		"Paper Comet (2011)/Paper Comet (2011).strm",
		"Paper Comet (2011)/poster.jpg",
		"Paper Comet (2011)/sample.rmvb",
		// Two titles in one folder: neither may hide behind the other.
		"Salt Meridian (1987).rmvb",
		"Velvet Orbit (2016).rmvb",
		"Hidden Orchard (1990)/.ignore",
		"Hidden Orchard (1990)/Hidden Orchard (1990).iso",
	} {
		path := filepath.Join(root, name)
		content := name
		if filepath.Base(name) == ".ignore" {
			content = ""
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	repo := metadata.NewSkippedRootRepository(h.pool)
	list := func(unsupportedFiles bool) []string {
		t.Helper()
		rows, err := repo.ListPage(t.Context(), root, unsupportedFiles, 50, 0)
		if err != nil {
			t.Fatal(err)
		}
		total, err := repo.Count(t.Context(), root, unsupportedFiles)
		if err != nil || total != len(rows) {
			t.Fatalf("count = %d, %v; the page has %d rows", total, err, len(rows))
		}
		var got []string
		for _, row := range rows {
			rel, _ := filepath.Rel(root, row.RootPath)
			got = append(got, fmt.Sprintf("%s %s %d", rel, row.Reason, row.FileCount))
		}
		return got
	}
	expect := func(step string, want ...string) {
		t.Helper()
		if got := list(true); !slices.Equal(got, want) {
			t.Errorf("%s: files not cataloged = %q, want %q", step, got, want)
		}
		if got, want := list(false), []string{"Paper Comet (2011) missing_folder_ids 1"}; !slices.Equal(got, want) {
			t.Errorf("%s: skipped roots = %q, want %q", step, got, want)
		}
	}

	dvd := "Copper Lantern (1998)/VIDEO_TS/VIDEO_TS.VOB " + models.SkippedFileDVDVOB + " 2"
	bluRay := "Glass Harbor (2004)/BDMV/STREAM/00000.m2ts " + models.SkippedFileDiscStream + " 1"
	image := "Paper Comet (2011)/Paper Comet (2011).iso " + models.SkippedFileDiscImage + " 1"
	first := "Salt Meridian (1987).rmvb " + models.SkippedFileRealMedia + " 1"
	second := "Velvet Orbit (2016).rmvb " + models.SkippedFileRealMedia + " 1"
	h.ingest(t, library)
	expect("library scan", dvd, bluRay, image, first, second)

	for _, name := range []string{"Glass Harbor (2004)", "Salt Meridian (1987).rmvb"} {
		if err := os.RemoveAll(filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.executor.IngestSubtree(t.Context(), library, filepath.Join(root, "Glass Harbor (2004)")); err != nil {
		t.Fatal(err)
	}
	// Rows a subtree scan touches move ahead of the rest; it touched none.
	expect("scan of one removed folder", dvd, image, first, second)
	h.ingest(t, library)
	expect("second library scan", dvd, image, second)
}

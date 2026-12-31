package scanner

import (
	"path/filepath"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// TestSplitByYearOnlyDB: a folder counts as one show when only its file names
// disagree on having the year. An admin's correction with the same title and
// year gives the same group keys, but it separated the files on purpose.
func TestSplitByYearOnlyDB(t *testing.T) {
	root := t.TempDir()
	mixed, corrected := filepath.Join(root, "Lupin"), filepath.Join(root, "Lost in Harbour")
	split := filepath.Join(corrected, "S02", "Lost.in.Harbour.S02E01.mkv")
	for i, path := range []string{
		filepath.Join(mixed, "S01", "lupin.s01e01.mkv"), filepath.Join(mixed, "S03", "Lupin.2021.S03E01.mkv"),
		filepath.Join(corrected, "S01", "Lost.in.Harbour.S01E01.mkv"), split,
	} {
		writeRelinkTestMedia(t, path, byte(i+1))
	}
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "series", root)
	if err := NewMediaIdentityOverrideRepository(pool).Upsert(t.Context(), models.MediaIdentityOverride{
		MediaFolderID: folder.ID, Scope: models.IdentityOverrideScopeFile, FilePath: split, ForcedTitle: "Lost in Harbour", ForcedYear: 2018,
	}); err != nil {
		t.Fatal(err)
	}
	snapshotReconcileScan(t, scan, folder)
	for path, want := range map[string]bool{mixed: true, corrected: false} {
		location, err := NewObservedLocationRepository(pool).Get(t.Context(), folder.ID, path)
		if err != nil {
			t.Fatal(err)
		}
		if location == nil || location.ContentGroupCount != 2 || location.SplitByYearOnly != want {
			t.Errorf("%s = %+v, want two groups and SplitByYearOnly %v", filepath.Base(path), location, want)
		}
	}
}

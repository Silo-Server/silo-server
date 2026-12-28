package handlers

import (
	"os"
	"path/filepath"
	"testing"
)

// The transcode directory is written to and swept, so a save must not aim it
// at folders that hold something else, by either settings write.
func TestTranscodeDirSaveRefusesFoldersThatHoldOtherData(t *testing.T) {
	root := t.TempDir()
	artwork := filepath.Join(root, "silo", "artwork")
	shared := filepath.Join(root, "scratch")
	for _, dir := range []string{artwork, filepath.Join(shared, "other-app")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(root, "silo"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		dir     string
		refused bool
	}{
		"filesystem root":      {"/", true},
		"relative path":        {"transcode", true},
		"holds artwork":        {filepath.Join(root, "silo"), true},
		"new, inside artwork":  {filepath.Join(root, "link", "artwork", "transcode"), true},
		"holds a database":     {"/config", true},
		"beside artwork":       {filepath.Join(root, "silo", "transcode"), false},
		"shared, with content": {shared, false},
		"unchanged":            {filepath.Join(artwork, "old"), false},
	} {
		t.Run(name, func(t *testing.T) {
			handler := func() *AdminHandler {
				return &AdminHandler{SettingsRepo: &fakeServerSettingsStore{values: map[string]string{
					artworkLocalPathKey: artwork,
					transcodeDirKey:     filepath.Join(artwork, "old"),
				}}}
			}
			_, batchErr := handler().UpdateAdminSettings(t.Context(), map[string]string{transcodeDirKey: tc.dir}, nil)
			_, singleErr := handler().UpdateAdminSetting(t.Context(), transcodeDirKey, tc.dir, nil)
			if (batchErr != nil) != tc.refused || (singleErr != nil) != tc.refused {
				t.Fatalf("batch = %v, single = %v, want refused = %t", batchErr, singleErr, tc.refused)
			}
		})
	}
}

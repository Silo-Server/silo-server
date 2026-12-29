package handlers

import (
	"os"
	"path/filepath"
	"testing"
)

// Every server and node runs the saved path, so a typo must not be saved. The
// check must not run the file: at that point it is only text someone typed.
func TestFFmpegPathSaveChecksTheFileWithoutRunningIt(t *testing.T) {
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	write := func(name string, mode os.FileMode) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\ntouch '"+ran+"'\n"), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	stored := filepath.Join(dir, "removed-since")
	for name, tc := range map[string]struct {
		path    string
		refused bool
	}{
		"missing":          {filepath.Join(dir, "missing"), true},
		"not executable":   {write("plain", 0o600), true},
		"executable":       {write("ffmpeg", 0o700), false},
		"blank":            {"", false},
		"unchanged broken": {stored, false},
	} {
		t.Run(name, func(t *testing.T) {
			handler := func() *AdminHandler {
				return &AdminHandler{SettingsRepo: &fakeServerSettingsStore{values: map[string]string{ffmpegPathKey: stored}}}
			}
			_, batchErr := handler().UpdateAdminSettings(t.Context(), map[string]string{ffmpegPathKey: tc.path}, nil)
			_, singleErr := handler().UpdateAdminSetting(t.Context(), ffmpegPathKey, tc.path, nil)
			if (batchErr != nil) != tc.refused || (singleErr != nil) != tc.refused {
				t.Fatalf("batch = %v, single = %v, want refused = %t", batchErr, singleErr, tc.refused)
			}
		})
	}
	if _, err := os.Stat(ran); !os.IsNotExist(err) {
		t.Fatalf("the save ran the file: %v", err)
	}
}

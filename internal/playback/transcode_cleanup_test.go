package playback

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCleanupOrphanedTranscodesDeletesOnlySiloFolders(t *testing.T) {
	const (
		live   = "11111111-1111-4111-8111-111111111111"
		orphan = "22222222-2222-4222-8222-222222222222"
		// A disk mounted under its filesystem UUID, and one that can't be read.
		mounted    = "33333333-3333-4333-8333-333333333333"
		unreadable = "44444444-4444-4444-8444-444444444444"
	)
	root := t.TempDir()
	keep := []string{
		live, live + "-0123456789ab-89abcdef",
		// Prepared downloads: a transcode node's default folder, and the API
		// server's when it is set inside the transcode directory.
		"download-artifacts", "silo-download-artifacts",
		".livetv", "subtitle-cache",
		"photos", "artwork", "session-1", orphan + "0", "backup-" + orphan, orphan + "-photos",
		mounted, unreadable,
	}
	reap := []string{
		orphan, orphan + "-0123456789ab-89abcdef", orphan + "-abs", orphan + "-legacy-" + live, orphan + "-replacement-123456789",
		orphan + ".stale-1234567890", orphan + "-abs.stale-1234567890",
		// Shares the live session's prefix without the separator.
		"11111111-1111-4111-8111-111111111112",
	}
	old := time.Now().Add(-2 * MaxTokenTTL)
	for _, name := range append(append([]string{}, keep...), reap...) {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
	}
	real := directoryDevice
	t.Cleanup(func() { directoryDevice = real })
	directoryDevice = func(dir string) (uint64, error) {
		device, err := real(dir)
		switch filepath.Base(dir) {
		case mounted:
			device++
		case unreadable:
			err = os.ErrPermission
		}
		return device, err
	}
	m := NewTranscodeManager()
	m.transcodes[live] = nil
	m.Config = func() TranscodeRuntimeConfig {
		return TranscodeRuntimeConfig{TranscodeDir: root}
	}
	removed, err := m.CleanupOrphanedTranscodes()
	if err != nil {
		t.Fatal(err)
	}
	if removed != len(reap) {
		t.Errorf("removed = %d, want %d", removed, len(reap))
	}
	for _, name := range keep {
		if _, err := os.Stat(filepath.Join(root, name)); err != nil {
			t.Errorf("%q was removed: %v", name, err)
		}
	}
	for _, name := range reap {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Errorf("orphaned transcode %q still exists: %v", name, err)
		}
	}
}

// The kernel follows a link before "..", so an uncleaned root could list one
// folder and delete the same name from another.
func TestCleanupOrphanedTranscodesListsAndDeletesInOneFolder(t *testing.T) {
	const orphan = "22222222-2222-4222-8222-222222222222"
	base := t.TempDir()
	scratch, disk := filepath.Join(base, "scratch"), filepath.Join(base, "disk")
	fresh, old := filepath.Join(scratch, orphan), filepath.Join(disk, orphan)
	for _, dir := range []string{fresh, old, filepath.Join(disk, "jobs")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(disk, "jobs"), filepath.Join(scratch, "link")); err != nil {
		t.Fatal(err)
	}
	then := time.Now().Add(-2 * MaxTokenTTL)
	if err := os.Chtimes(old, then, then); err != nil {
		t.Fatal(err)
	}
	removed, err := CleanupOrphanedTranscodeDirs(scratch+"/link/..", nil, MaxTokenTTL)
	if err != nil || removed != 0 {
		t.Fatalf("removed = %d, %v; want nothing", removed, err)
	}
	for _, dir := range []string{fresh, old} {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("%q was removed: %v", dir, err)
		}
	}
}

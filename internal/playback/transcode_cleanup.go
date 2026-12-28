package playback

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

var orphanCleanupMu sync.Mutex

const LiveScratchEnv = "SILO_LIVETV_SCRATCH_DIR"

// LiveScratchRoot belongs to the live packager. The leading dot excludes it
// from the transport ID namespace, even on a case insensitive volume.
func LiveScratchRoot(root string) string {
	if dir := os.Getenv(LiveScratchEnv); dir != "" {
		return filepath.Clean(dir)
	}
	return filepath.Join(root, ".livetv")
}

// LiveScratchContainer also protects a custom root nested under transcode storage.
func LiveScratchContainer(root, name string) bool {
	if strings.EqualFold(name, ".livetv") {
		return true
	}
	rel, err := filepath.Rel(root, LiveScratchRoot(root))
	if err != nil {
		return false
	}
	top, _, _ := strings.Cut(rel, string(filepath.Separator))
	return strings.EqualFold(top, name)
}

// transcodeDirName matches every directory name Silo has given a transcode, in
// this and earlier releases: the playback session's UUID, alone or followed by
//
//   - -<plan>-<generation>, a native playback plan
//   - -legacy-<UUID>, native playback before plans
//   - -abs, an Audiobookshelf stream on a node
//
// A node adds -replacement-<number> to the one it starts beside a running
// transcode, and .stale-<time> to the one it replaced. A new form must be added
// here, or its leftovers are never cleaned up.
var transcodeDirName = func() *regexp.Regexp {
	const id = `[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}`
	return regexp.MustCompile(`^` + id + `(-[0-9a-f]{12}-[0-9a-f]{8}|-legacy-` + id + `|-abs)?(-replacement-[0-9]+|\.stale-[0-9]+)?$`)
}()

// directoryDevice returns the device dir is on. Tests replace it, because
// mounting a filesystem needs root.
var directoryDevice = func(dir string) (uint64, error) {
	f, err := os.Open(dir) //nolint:gosec // G304: the transcode directory an administrator set, or a folder in it.
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	_, stamp, ok := fspath.FileRevision(f, info)
	if !ok {
		return 0, errors.ErrUnsupported
	}
	return stamp.Device, nil
}

// CleanupOrphanedTranscodeDirs removes per-session transcode directories that
// are not associated with any currently active session IDs. The root can be a
// disk shared with other software, so only directories named like Silo's own
// transcodes are candidates, and never a mounted filesystem: Linux desktops
// mount disks under a folder named after the filesystem's UUID.
//
// minAge spares a dir whose most recent modification is younger than the given
// age even when it is absent from activeSessionIDs. Under token-carried
// reconstruction there is no durable card index, so an in-memory miss does not
// prove a session is dead — a client holding a still-valid token may yet
// reconstruct it. Sparing dirs younger than the maximum token lifetime closes
// that race; once a dir is older than any surviving token, it is safe to reap.
// Pass 0 to disable age-sparing (e.g. a dedicated node's boot-time full wipe,
// where node restart is an accepted session loss).
func CleanupOrphanedTranscodeDirs(root string, activeSessionIDs map[string]struct{}, minAge time.Duration) (int, error) {
	// Serialize concurrent orphan sweeps of the shared transcode root so two
	// rare startup sweeps cannot race on os.RemoveAll; one global mutex is fine.
	orphanCleanupMu.Lock()
	defer orphanCleanupMu.Unlock()

	if root == "" {
		return 0, nil
	}
	// List and delete under one spelling. The kernel resolves "link/.." through
	// the link and filepath.Join does not, so they could name two folders.
	root = filepath.Clean(root)

	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("read transcode dir %q: %w", root, err)
	}
	rootDevice, err := directoryDevice(root)
	if err != nil {
		return 0, fmt.Errorf("read the device of transcode dir %q: %w", root, err)
	}

	removed := 0
	cutoff := time.Now().Add(-minAge)
	for _, entry := range entries {
		if !entry.IsDir() || !transcodeDirName.MatchString(entry.Name()) {
			continue
		}

		if transcodeDirBelongsToActiveSession(entry.Name(), activeSessionIDs) {
			continue
		}

		// A custom live scratch root manages its own eviction.
		if LiveScratchContainer(root, entry.Name()) {
			continue
		}

		dir := filepath.Join(root, entry.Name())
		if minAge > 0 {
			info, statErr := entry.Info()
			if statErr != nil {
				// Can't verify age: conservatively retain rather than risk
				// reaping a dir a surviving token could still reconstruct.
				continue
			}
			if info.ModTime().After(cutoff) {
				// Recently active: a surviving token could still reconstruct it.
				continue
			}
		}
		if device, err := directoryDevice(dir); err != nil || device != rootDevice {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			return removed, fmt.Errorf("remove orphaned transcode dir %q: %w", dir, err)
		}
		removed++
	}

	return removed, nil
}

// OrphanCleanupInterval is how often the periodic orphan sweep re-runs. A dir is
// only reapable once it is older than MaxTokenTTL (24h), so sweeping much more
// often than hourly buys nothing; hourly bounds how long an untracked orphan (a
// dir whose owning session vanished without its RemoveAll succeeding) lingers on
// a process that is never restarted, without adding meaningful load.
const OrphanCleanupInterval = time.Hour

// runOrphanCleanup executes one sweep, recovering from a panic (a background
// goroutine's unrecovered panic would crash the process) and logging the result.
func runOrphanCleanup(component, dir string, cleanup func() (int, error)) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("transcode cleanup panicked", "component", component, "dir", dir, "panic", r, "stack", string(debug.Stack()))
		}
	}()
	if cleaned, err := cleanup(); err != nil {
		slog.Warn("transcode cleanup failed", "component", component, "dir", dir, "error", err)
	} else if cleaned > 0 {
		slog.Info("transcode cleanup removed orphaned dirs", "component", component, "dir", dir, "count", cleaned)
	}
}

// StartBackgroundOrphanCleanup runs a single orphaned-transcode sweep in its own
// goroutine so a slow network-filesystem delete never blocks server startup.
// The sweep is already safe to run concurrently with request handling: it
// spares live/in-flight sessions and any dir younger than MaxTokenTTL, and
// CleanupOrphanedTranscodeDirs serializes concurrent sweeps of the same root.
func StartBackgroundOrphanCleanup(component, dir string, cleanup func() (int, error)) {
	go runOrphanCleanup(component, dir, cleanup)
}

// StartPeriodicOrphanCleanup runs an immediate background sweep and then repeats
// it every interval until ctx is cancelled. The startup sweep only reclaims dirs
// orphaned by an ungraceful prior shutdown; the periodic re-run additionally
// bounds "untracked orphan" accumulation (a dir whose owning session was dropped
// without its RemoveAll succeeding) on a process that stays up for weeks. When
// ctx is nil or interval is non-positive it degrades to a single boot-time sweep
// so no ticker goroutine outlives a caller with no lifecycle handle (e.g. tests).
func StartPeriodicOrphanCleanup(ctx context.Context, component, dir string, cleanup func() (int, error), interval time.Duration) {
	if ctx == nil || interval <= 0 {
		StartBackgroundOrphanCleanup(component, dir, cleanup)
		return
	}
	go func() {
		runOrphanCleanup(component, dir, cleanup)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				runOrphanCleanup(component, dir, cleanup)
			}
		}
	}()
}

func transcodeDirBelongsToActiveSession(name string, activeSessionIDs map[string]struct{}) bool {
	if _, ok := activeSessionIDs[name]; ok {
		return true
	}
	for sessionID := range activeSessionIDs {
		if sessionID != "" && strings.HasPrefix(name, sessionID+"-") {
			return true
		}
	}
	return false
}

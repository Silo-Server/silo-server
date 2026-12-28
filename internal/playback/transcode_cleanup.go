package playback

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"time"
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

// transcodeDirName matches the directories Silo creates for a transcode: the
// playback session's UUID, alone or followed by a suffix that tells its
// transports apart. Every release has named them this way.
var transcodeDirName = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}(-[A-Za-z0-9_-]+)?$`)

// TranscodeRootContainer returns the top-level directory under root that holds
// dir, or "" when dir is root itself or lies elsewhere.
func TranscodeRootContainer(root, dir string) string {
	if root == "" || dir == "" {
		return ""
	}
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	first, _, _ := strings.Cut(rel, string(filepath.Separator))
	return first
}

// CleanupOrphanedTranscodeDirs removes per-session transcode directories that
// are not associated with any currently active session IDs. The root can be a
// disk shared with other software, so only directories named like Silo's own
// transcodes are candidates.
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

	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("read transcode dir %q: %w", root, err)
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

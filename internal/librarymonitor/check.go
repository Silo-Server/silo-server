package librarymonitor

import (
	"context"
	"errors"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

const (
	// folderCheckTimeout bounds the part of a check that reads the folder,
	// which blocks in the kernel on a hung mount.
	folderCheckTimeout = 10 * time.Second
	// maxFolderChecks bounds the checks running at once. Each holds an inotify
	// instance, and one stuck on a hung mount keeps its slot until it returns.
	maxFolderChecks = 8
)

// ErrFolderCheckBusy reports that too many folder checks are running.
var ErrFolderCheckBusy = errors.New("too many folder checks are running")

// errWatchLost reports that the folder went away while a check waited.
var errWatchLost = errors.New("the folder is no longer watched")

var folderChecks = make(chan struct{}, maxFolderChecks)

// FolderCheck is what this process can say about watching a folder that need
// not belong to a library yet.
type FolderCheck struct {
	// State is what monitoring the folder would report: StateMonitoring when
	// the kernel accepted a watch on it, otherwise why not. The folders below
	// it are not visited, so a watch limit they exceed shows only later.
	State State
	// Filesystem names a filesystem monitoring treats specially.
	Filesystem string
	// OutsideChangesMissed is set for a filesystem that can hide changes made
	// outside this mount (fsMonitoredCaveat).
	OutsideChangesMissed bool
	// Changed is set when an entry of the folder changed while the check waited.
	Changed bool
}

// CheckFolder reports whether path can be watched and, with a positive wait,
// whether a change made directly in it reaches this process within that time.
// Only such a change proves it: some mounts accept a watch and never report.
func CheckFolder(ctx context.Context, path string, wait time.Duration) (FolderCheck, error) {
	select {
	case folderChecks <- struct{}{}:
	default:
		return FolderCheck{}, ErrFolderCheckBusy
	}
	opened := make(chan struct{})
	type result struct {
		check FolderCheck
		err   error
	}
	done := make(chan result, 1)
	go func() {
		defer func() { <-folderChecks }()
		check, watch := openFolderCheck(path)
		close(opened)
		if watch == nil {
			done <- result{check: check}
			return
		}
		defer watch.close()
		var err error
		if wait > 0 {
			check.Changed, err = watch.changed(ctx, wait)
			if errors.Is(err, errWatchLost) {
				check.State, err = StateRootUnavailable, nil
			}
		}
		done <- result{check, err}
	}()
	timer := time.NewTimer(folderCheckTimeout)
	defer timer.Stop()
	select {
	case <-opened:
		got := <-done
		return got.check, got.err
	case <-timer.C:
		return FolderCheck{State: StateRootUnavailable}, nil
	case <-ctx.Done():
		return FolderCheck{}, ctx.Err()
	}
}

func openFolderCheck(path string) (FolderCheck, *folderWatch) {
	if !platformSupported {
		return FolderCheck{State: StateUnsupportedPlatform}, nil
	}
	info, err := fspath.Stat(path)
	if err != nil || !info.IsDir() {
		return FolderCheck{State: StateRootUnavailable}, nil
	}
	class, err := classifyRoot(fspath.Decode(path))
	if err != nil {
		return FolderCheck{State: StateError}, nil
	}
	check := FolderCheck{State: StateMonitoring, Filesystem: class.Name, OutsideChangesMissed: class.Support == fsMonitoredCaveat}
	if class.Support == fsUnsupported {
		check.State = StateUnsupportedFilesystem
		return check, nil
	}
	watch, err := newFolderWatch(path)
	if err != nil {
		check.State = StateError
		if errors.Is(err, errWatchLimit) {
			check.State = StateLimitReached
		}
		return check, nil
	}
	return check, watch
}

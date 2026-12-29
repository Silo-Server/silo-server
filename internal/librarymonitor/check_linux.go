//go:build linux

package librarymonitor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

// errWatchLimit reports that the kernel has no inotify instance or watch left.
var errWatchLimit = errors.New("inotify limit reached")

// folderCheckPoll is how often a waiting check looks at its context.
const folderCheckPoll = 250 * time.Millisecond

// folderWatch watches one directory, not the ones below it.
type folderWatch struct{ fd int }

func newFolderWatch(path string) (*folderWatch, error) {
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		return nil, watchError("inotify_init1", err)
	}
	const mask = unix.IN_CREATE | unix.IN_CLOSE_WRITE | unix.IN_MOVED_FROM | unix.IN_MOVED_TO | unix.IN_DELETE | unix.IN_ONLYDIR
	if _, err := unix.InotifyAddWatch(fd, fspath.Decode(path), mask); err != nil {
		_ = unix.Close(fd)
		return nil, watchError("inotify_add_watch", err)
	}
	return &folderWatch{fd: fd}, nil
}

// watchError marks the errors of a used-up limit: EMFILE for instances and
// ENOSPC for watches.
func watchError(op string, err error) error {
	if errors.Is(err, unix.EMFILE) || errors.Is(err, unix.ENOSPC) {
		return fmt.Errorf("%s: %w: %w", op, errWatchLimit, err)
	}
	return fmt.Errorf("%s: %w", op, err)
}

func (w *folderWatch) close() { _ = unix.Close(w.fd) }

// changed waits for an event. Every event in the mask is a change, so its
// content does not matter.
func (w *folderWatch) changed(ctx context.Context, wait time.Duration) (bool, error) {
	deadline := time.Now().Add(wait)
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		left := time.Until(deadline)
		if left <= 0 {
			return false, nil
		}
		fds := []unix.PollFd{{Fd: int32(w.fd), Events: unix.POLLIN}} //nolint:gosec // A file descriptor fits in int32.
		n, err := unix.Poll(fds, int(min(left, folderCheckPoll).Milliseconds())+1)
		if err != nil && !errors.Is(err, unix.EINTR) {
			return false, fmt.Errorf("poll inotify: %w", err)
		}
		if n > 0 {
			return true, nil
		}
	}
}

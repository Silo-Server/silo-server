//go:build unix

package hls

import (
	"os"

	"golang.org/x/sys/unix"
)

// freeBytes is the space an unprivileged writer has left on the file system
// holding dir.
func freeBytes(dir string) (int64, bool) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, false
	}
	free := st.Bavail * uint64(st.Bsize) //nolint:gosec // G115: block size is positive
	if free > 1<<62 {
		return 1 << 62, true
	}
	return int64(free), true
}

// lockFile takes an exclusive lock on f without waiting; it is held until f
// is closed or the process ends.
func lockFile(f *os.File) error {
	return unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
}

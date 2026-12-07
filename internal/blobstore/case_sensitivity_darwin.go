//go:build darwin

package blobstore

import (
	"os"

	"golang.org/x/sys/unix"
)

// _PC_CASE_SENSITIVE is defined by Darwin's sys/unistd.h but not exposed by
// x/sys/unix.
const pathconfCaseSensitive = 11

func directoryKeysCaseSensitive(dir *os.File) (bool, error) {
	value, err := unix.Fpathconf(int(dir.Fd()), pathconfCaseSensitive)
	if err != nil {
		return false, err
	}
	return value == 1, nil
}

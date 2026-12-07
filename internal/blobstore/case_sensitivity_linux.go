//go:build linux

package blobstore

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// FS_CASEFOLD_FL is defined by linux/fs.h but not exposed by x/sys/unix.
const fsCasefoldFlag = 0x40000000

func directoryKeysCaseSensitive(dir *os.File) (bool, error) {
	flags, err := unix.IoctlGetInt(int(dir.Fd()), unix.FS_IOC_GETFLAGS)
	if errors.Is(err, unix.ENOTTY) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EINVAL) {
		// Unknown directory semantics cannot authorize exact-key deletion.
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return flags&fsCasefoldFlag == 0, nil
}

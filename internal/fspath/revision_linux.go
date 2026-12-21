//go:build linux

package fspath

import (
	"fmt"
	"os"
	"syscall"
)

func fileRevision(_ *os.File, info os.FileInfo) (string, FileStamp, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", FileStamp{}, false
	}
	revision := fmt.Sprintf(
		"linux:%x:%x:%x:%x:%x:%x",
		stat.Dev,
		stat.Ino,
		stat.Ctim.Sec,
		stat.Ctim.Nsec,
		info.ModTime().UnixNano(),
		info.Size(),
	)
	return revision, FileStamp{
		ID: stat.Ino, Device: uint64(stat.Dev), Links: uint64(stat.Nlink), //nolint:unconvert // Dev and Nlink can be 32 or 64 bits on Linux.
		Mode: stat.Mode, UID: stat.Uid, GID: stat.Gid,
	}, true
}

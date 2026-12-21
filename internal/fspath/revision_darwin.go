//go:build darwin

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
		"darwin:%x:%x:%x:%x:%x:%x",
		uint64(stat.Dev),
		stat.Ino,
		stat.Ctimespec.Sec,
		stat.Ctimespec.Nsec,
		info.ModTime().UnixNano(),
		info.Size(),
	)
	return revision, FileStamp{
		ID: stat.Ino, Device: uint64(stat.Dev), Links: uint64(stat.Nlink),
		Mode: uint32(stat.Mode), UID: stat.Uid, GID: stat.Gid,
	}, true
}

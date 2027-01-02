//go:build darwin

package tonemap

import (
	"os"
	"syscall"
)

type fileStatIdentity struct {
	dev   uint64
	ino   uint64
	ctime int64
}

func extractFileStatIdentity(info os.FileInfo) fileStatIdentity {
	if info == nil {
		return fileStatIdentity{}
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat == nil {
		return fileStatIdentity{}
	}
	return fileStatIdentity{
		dev:   uint64(stat.Dev),
		ino:   uint64(stat.Ino),
		ctime: stat.Ctimespec.Nano(),
	}
}

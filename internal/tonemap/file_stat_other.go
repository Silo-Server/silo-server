//go:build !linux && !darwin

package tonemap

import "os"

type fileStatIdentity struct {
	dev   uint64
	ino   uint64
	ctime int64
}

func extractFileStatIdentity(os.FileInfo) fileStatIdentity {
	return fileStatIdentity{}
}

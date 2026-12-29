//go:build !darwin && !linux && !windows && !freebsd

package fspath

import "os"

func fileRevision(*os.File, os.FileInfo) (string, FileStamp, bool) {
	return "", FileStamp{}, false
}

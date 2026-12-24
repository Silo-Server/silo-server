//go:build !linux

package blobstore

import (
	"errors"
	"os"
)

const openToRead, openToStat = 0, 0

// openRegular needs openat2, which only Linux has.
func (f *Filesystem) openRegular(string, uint64) (*os.File, os.FileInfo, error) {
	return nil, nil, errors.ErrUnsupported
}

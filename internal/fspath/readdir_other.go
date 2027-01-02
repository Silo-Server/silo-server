//go:build !linux

package fspath

import "os"

// fileDirReader reads a directory with os.File.ReadDir.
type fileDirReader struct{ dir *os.File }

func newDirReader(dir *os.File, _ ...string) fileDirReader { return fileDirReader{dir} }

func (r fileDirReader) next(n int) ([]os.DirEntry, error) { return r.dir.ReadDir(n) }

func (r fileDirReader) close() {}

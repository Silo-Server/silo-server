//go:build linux

package blobstore

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"
)

const (
	// openToRead never waits: opening a FIFO that replaced an object would
	// otherwise block until something writes to it.
	openToRead = unix.O_RDONLY | unix.O_NONBLOCK | unix.O_NOCTTY
	openToStat = unix.O_PATH
)

// openat2Available is false where the process cannot call openat2: Linux
// before 5.6, and container syscall filters that do not know it.
var openat2Available = sync.OnceValue(func() bool {
	fd, err := openat2(unix.AT_FDCWD, "/", unix.O_PATH, unix.RESOLVE_NO_SYMLINKS)
	if err == nil {
		_ = unix.Close(fd)
	}
	return !errors.Is(err, unix.ENOSYS) && !errors.Is(err, unix.EPERM)
})

// openRegular opens the regular file at key, refusing symlinks and staying
// beneath the root in the same step as the open. Walking the key one component
// at a time costs a network filesystem several round trips per folder.
//
// The object's directory is opened first, and for reading, because that is when
// NFS asks the server whether the directory changed. Opening the whole key at
// once would trust cached names for up to a minute, and miss an object another
// server has just written.
//
// See needsComponentWalk for what the caller does when it fails.
func (f *Filesystem) openRegular(key string, flags uint64) (*os.File, os.FileInfo, error) {
	if !openat2Available() {
		return nil, nil, errors.ErrUnsupported
	}
	// Opened for every read, so a remounted or replaced root is picked up.
	root, err := unix.Open(f.root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, &os.PathError{Op: "open", Path: f.root, Err: err}
	}
	defer func() { _ = unix.Close(root) }()
	const beneath = unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS
	dir, err := openat2(root, path.Dir(key), unix.O_RDONLY|unix.O_DIRECTORY, beneath)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = unix.Close(dir) }()
	fd, err := openat2(dir, path.Base(key), flags, beneath)
	if err != nil {
		return nil, nil, err
	}
	// O_NONBLOCK was only for the open; callers get an ordinary file.
	if flags&unix.O_NONBLOCK != 0 {
		_ = unix.SetNonblock(fd, false)
	}
	file := os.NewFile(uintptr(fd), filepath.Join(f.root, key))
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = ErrNotFound
	}
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	return file, info, nil
}

func openat2(dir int, name string, flags, resolve uint64) (int, error) {
	for {
		fd, err := unix.Openat2(dir, name, &unix.OpenHow{Flags: flags | unix.O_CLOEXEC, Resolve: resolve})
		if err == nil {
			return fd, nil
		}
		if !errors.Is(err, unix.EINTR) {
			return -1, &os.PathError{Op: "openat2", Path: name, Err: err}
		}
	}
}

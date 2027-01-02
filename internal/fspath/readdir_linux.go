//go:build linux

package fspath

import (
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"os"
	"slices"
	"sync"

	"golang.org/x/sys/unix"
)

const (
	// direntReadSize is what Go reads at a time. With a larger one an NFS
	// client also asks for more at once, and more entries come without a type.
	direntReadSize = 8 << 10
	// keepTypesLooks is more than the eight recent lookups in a directory
	// after which Linux's NFS client asks for its entries' types again.
	keepTypesLooks = 10
)

// direntBuffers holds *[direntReadSize]byte, as a walk lists many directories.
var direntBuffers sync.Pool

// direntReader reads a directory like os.File.ReadDir, which looks up every
// entry the file system gives no type for, one after another. Linux's NFS 3
// client gives types with a directory's first read, and with a later one only if
// entries of the directory were looked at since the read before. So once an
// entry came without a type, a few entries of every read are looked at. The
// client got their attributes with the types, so with the usual mount options
// that costs no request.
type direntReader struct {
	dir   string
	buf   *[direntReadSize]byte
	rest  []byte // of the last read, not returned yet
	looks int    // since the last read
	// untyped is set once an entry came without a type.
	untyped    bool
	readDirent func(buf []byte) (int, error)
	// lstatType looks name up in the open directory, not by path: another
	// directory may be mounted there by now.
	lstatType func(name string) (fs.FileMode, error)
	// offline names entries never to look up, as that would block. One without
	// a type is returned as fs.ModeIrregular.
	offline []string
}

func newDirReader(dir *os.File, offline ...string) *direntReader {
	buf, ok := direntBuffers.Get().(*[direntReadSize]byte)
	if !ok {
		buf = new([direntReadSize]byte)
	}
	return &direntReader{
		dir:        dir.Name(),
		buf:        buf,
		readDirent: func(buf []byte) (int, error) { return readDirent(dir, buf) },
		lstatType:  func(name string) (fs.FileMode, error) { return lstatType(dir, name) },
		offline:    offline,
	}
}

func (r *direntReader) close() { direntBuffers.Put(r.buf) }

func readDirent(dir *os.File, buf []byte) (n int, err error) {
	err = withDescriptor(dir, func(fd int) error {
		var err error
		n, err = unix.ReadDirent(fd, buf)
		return err
	})
	return n, err
}

func lstatType(dir *os.File, name string) (fs.FileMode, error) {
	var stat unix.Stat_t
	if err := withDescriptor(dir, func(fd int) error { return unix.Fstatat(fd, name, &stat, unix.AT_SYMLINK_NOFOLLOW) }); err != nil {
		return 0, err
	}
	// The type bits of a mode are those of a directory entry, shifted.
	mode, _ := direntMode(byte(stat.Mode & unix.S_IFMT >> 12))
	return mode, nil
}

// withDescriptor calls call with dir's descriptor, again when a signal
// interrupted it.
func withDescriptor(dir *os.File, call func(fd int) error) error {
	conn, err := dir.SyscallConn()
	if err != nil {
		return err
	}
	if ctlErr := conn.Control(func(fd uintptr) {
		for {
			if err = call(int(fd)); !errors.Is(err, unix.EINTR) {
				return
			}
		}
	}); ctlErr != nil {
		return ctlErr
	}
	return err
}

// next returns the next n entries, or fewer, and io.EOF after the last. An entry
// that is gone by the time its type is looked up is left out.
func (r *direntReader) next(n int) (entries []os.DirEntry, err error) {
	for n > 0 {
		if len(r.rest) == 0 {
			if err := r.read(); err != nil {
				return entries, err
			}
			if len(r.rest) == 0 {
				if len(entries) == 0 {
					return nil, io.EOF
				}
				return entries, nil
			}
		}
		kind, name := r.record()
		if name == "." || name == ".." {
			continue
		}
		n--
		entry := &dirent{dir: r.dir, name: name}
		var typed bool
		if entry.mode, typed = direntMode(kind); slices.Contains(r.offline, name) {
			if !typed {
				entry.mode = fs.ModeIrregular
			}
		} else if !typed {
			r.untyped = true
			r.looks++
			entry.mode, err = r.lstatType(entry.name)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return entries, &os.PathError{Op: "fstatat", Path: entry.path(), Err: err}
			}
		} else if r.untyped && r.looks < keepTypesLooks {
			r.looks++
			if _, err := r.lstatType(entry.name); err != nil {
				r.looks = keepTypesLooks // don't wait for a lost mount again
			}
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// record takes the first record off the last read.
func (r *direntReader) record() (kind byte, name string) {
	// A linux_dirent64: inode, offset, record length, type, name.
	length := int(binary.NativeEndian.Uint16(r.rest[16:]))
	kind, raw := r.rest[18], r.rest[19:length]
	r.rest = r.rest[length:]
	if end := slices.Index(raw, 0); end >= 0 {
		raw = raw[:end]
	}
	return kind, string(raw)
}

func (r *direntReader) read() error {
	n, err := r.readDirent(r.buf[:])
	if err != nil {
		return &os.PathError{Op: "readdirent", Path: r.dir, Err: err}
	}
	r.rest = r.buf[:n]
	r.looks = 0
	return nil
}

func direntMode(kind byte) (mode fs.FileMode, ok bool) {
	switch kind {
	case unix.DT_REG:
		return 0, true
	case unix.DT_DIR:
		return fs.ModeDir, true
	case unix.DT_LNK:
		return fs.ModeSymlink, true
	case unix.DT_FIFO:
		return fs.ModeNamedPipe, true
	case unix.DT_SOCK:
		return fs.ModeSocket, true
	case unix.DT_CHR:
		return fs.ModeDevice | fs.ModeCharDevice, true
	case unix.DT_BLK:
		return fs.ModeDevice, true
	}
	return 0, false
}

type dirent struct {
	dir, name string
	mode      fs.FileMode
}

func (d *dirent) path() string               { return d.dir + "/" + d.name }
func (d *dirent) Name() string               { return d.name }
func (d *dirent) IsDir() bool                { return d.mode.IsDir() }
func (d *dirent) Type() fs.FileMode          { return d.mode }
func (d *dirent) String() string             { return fs.FormatDirEntry(d) }
func (d *dirent) Info() (fs.FileInfo, error) { return os.Lstat(d.path()) }

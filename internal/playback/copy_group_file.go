package playback

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"syscall"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

var errCopyGroupChanged = errors.New("keyframe group changed during assembly")

// Keep the identity of the file whose timestamp placed this group on the
// plan. Assembly can run in a later scan, after the byte cache has gone.
func (g copyGroupFile) check(info os.FileInfo, err error) error {
	if err != nil {
		return err
	}
	before, _, _ := fspath.FileRevision(nil, g.info)
	after, _, _ := fspath.FileRevision(nil, info)
	if before != after || !os.SameFile(g.info, info) || g.info.Size() != info.Size() || !g.info.ModTime().Equal(info.ModTime()) {
		return errCopyGroupChanged
	}
	return nil
}

func (g copyGroupFile) open() (*os.File, error) {
	// A pending group may have been replaced by a pipe since the scan.
	f, err := os.OpenFile(filepath.Clean(g.path), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	if err := g.check(f.Stat()); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// Read only the boxes before a terminal mdat when we can copy that box
// directly. Larger headers and other layouts use the full parser as usual.
func (g copyGroupFile) read(stream bool) ([]byte, error) {
	f, err := g.open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	size := g.info.Size()
	const prefix = 16 << 10
	if stream && size > prefix {
		head := make([]byte, prefix)
		if _, err := f.ReadAt(head, 0); err != nil {
			return nil, err
		}
		if at := fmp4MediaOffset(head, size); at > 0 {
			return head[:at], g.check(f.Stat())
		}
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(f, data); err != nil {
		return nil, err
	}
	return data, g.check(f.Stat())
}

func (g copyGroupFile) copyMedia(w io.Writer, offset int64) error {
	f, err := g.open()
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if _, err = f.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	if _, err = io.CopyN(w, f, g.info.Size()-offset); err != nil {
		return err
	}
	return g.check(f.Stat())
}

func (run *copyGroupRun) streamFMP4() bool {
	_, ok := run.reader.(*fmp4GroupReader)
	return ok && math.Abs(run.shift) <= fmp4ShiftTolerance
}

// A seek can set the run's shift after the first groups were read. In
// that case, reload their media before adjusting the decode times.
func (run *copyGroupRun) joinGroups(w io.Writer, files []copyGroupFile, cached map[string][]byte) error {
	stream := run.streamFMP4()
	var groups [][]byte
	if !stream {
		groups = make([][]byte, len(files))
	}
	for i, g := range files {
		select {
		case <-run.canceled:
			return context.Canceled
		default:
		}
		data, ok := cached[g.path]
		if !ok || (!stream && int64(len(data)) != g.info.Size()) {
			var err error
			data, err = g.read(stream)
			if err != nil {
				return err
			}
		}
		if !stream {
			groups[i] = data
			continue
		}
		if err := writeFMP4Group(w, data, i == 0); err != nil {
			return err
		}
		if int64(len(data)) == g.info.Size() {
			continue
		}
		if err := g.copyMedia(w, int64(len(data))); err != nil {
			return err
		}
	}
	if stream {
		return nil
	}
	return run.reader.join(w, groups, run.shift)
}

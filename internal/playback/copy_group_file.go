package playback

import (
	"context"
	"errors"
	"io"
	"iter"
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

const tsGroupPrefix = 32 * mpegtsPacketSize

// Keep reading in small blocks if the first video PES follows other streams.
// Even a stopped run may need its first groups to anchor the timeline.
func (run *copyGroupRun) readTSStart(g copyGroupFile) (float64, error) {
	if g.info.Size()%mpegtsPacketSize != 0 {
		return 0, errMPEGTS
	}
	var canceled <-chan struct{}
	if run.anchored {
		canceled = run.canceled
	}
	pts, err := mpegtsVideoPTS(func(yield func([]byte, error) bool) {
		g.readPackets(make([]byte, tsGroupPrefix), canceled, yield)
	})
	if err == nil {
		err = g.check(os.Stat(filepath.Clean(g.path)))
	}
	return mpegtsStart(pts, err)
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
	return ok
}

// The run's shift is known only after its first groups have anchored
// the timeline. Apply it here so the cached headers remain unmodified.
func (run *copyGroupRun) joinGroups(w io.Writer, files []copyGroupFile, cached map[string][]byte) error {
	if _, ts := run.reader.(mpegtsGroupReader); ts {
		return joinMPEGTSPackets(w, run.tsPackets(files, cached), run.shift)
	}
	reader, stream := run.reader.(*fmp4GroupReader)
	out := fmp4GroupWriter{reader: reader, shift: run.shift}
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
		if !ok {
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
		if err := out.write(w, data, i == 0); err != nil {
			return err
		}
		if int64(len(data)) == g.info.Size() {
			continue
		}
		if out.dropMedia {
			out.dropMedia = false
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

// Continuity padding needs the packet counts before writing. Reopen one
// group at a time for each pass and reuse the same buffer for both.
func (run *copyGroupRun) tsPackets(files []copyGroupFile, cached map[string][]byte) iter.Seq2[[]byte, error] {
	var buf []byte
	return func(yield func([]byte, error) bool) {
		for _, g := range files {
			select {
			case <-run.canceled:
				yield(nil, context.Canceled)
				return
			default:
			}
			if b, ok := cached[g.path]; ok && int64(len(b)) == g.info.Size() {
				if !yield(b, nil) {
					return
				}
				continue
			}
			if buf == nil {
				buf = make([]byte, 512*mpegtsPacketSize)
			}
			if !g.readPackets(buf, run.canceled, yield) {
				return
			}
		}
	}
}

// Yield only whole packets, checking the file against the version that
// placed the group. Stop if the consumer returns false or a read fails.
func (g copyGroupFile) readPackets(buf []byte, canceled <-chan struct{}, yield func([]byte, error) bool) bool {
	f, err := g.open()
	if err != nil {
		yield(nil, err)
		return false
	}
	defer func() { _ = f.Close() }()
	for left := g.info.Size(); left > 0; {
		select {
		case <-canceled:
			yield(nil, context.Canceled)
			return false
		default:
		}
		block := buf[:min(left, int64(len(buf)))]
		if _, err := io.ReadFull(f, block); err != nil {
			yield(nil, err)
			return false
		}
		if !yield(block, nil) {
			return false
		}
		left -= int64(len(block))
	}
	if err := g.check(f.Stat()); err != nil {
		yield(nil, err)
		return false
	}
	return true
}
